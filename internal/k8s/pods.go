package k8s

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
)

type startupDeadline struct {
	state   string
	storage bool
}

func (e *startupDeadline) Error() string { return "Sandbox startup timed out: " + e.state }

func (r *run) waitWorkdir(ctx context.Context) error {
	b := r.backend
	err := wait.PollUntilContextCancel(ctx, b.poll, true, func(ctx context.Context) (bool, error) {
		live, err := b.liveClaims(ctx)
		return !live[r.session.name], err
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return &startupDeadline{"workdir still referenced by the previous attempt", true}
	}
	return err
}

func (r *run) ownedPod(ctx context.Context) (*v1.Pod, error) {
	b := r.backend
	p, err := b.core.Pods(b.config.Namespace).Get(ctx, r.name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	// Direct Sandboxes use their own name for the Pod. Never exec into a Pod
	// from another Sandbox, even if it has the expected name or labels.
	ref := metav1.GetControllerOf(p)
	if ref == nil || ref.UID != r.uid || ref.APIVersion != sandboxAPI || ref.Kind != "Sandbox" || ref.Name != r.name ||
		(r.podID != "" && p.UID != r.podID) {
		return nil, fmt.Errorf("Sandbox Pod ownership changed")
	}
	return p, nil
}

func (r *run) waitReady(ctx context.Context) error {
	state := &startupDeadline{state: "waiting for Sandbox Pod"}
	err := wait.PollUntilContextCancel(ctx, r.backend.poll, true, func(ctx context.Context) (bool, error) {
		p, err := r.ownedPod(ctx)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if p.DeletionTimestamp != nil || p.Status.Phase == v1.PodFailed || p.Status.Phase == v1.PodSucceeded {
			return false, r.podFailure(p)
		}
		if readyAgent(p) {
			r.podID = p.UID
			return true, nil
		}
		state.state, state.storage = pendingReason(p)
		return false, nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return state
	}
	return err
}

func readyAgent(p *v1.Pod) bool {
	return p.Status.Phase == v1.PodRunning &&
		slices.ContainsFunc(p.Status.Conditions, func(c v1.PodCondition) bool { return c.Type == v1.PodReady && c.Status == v1.ConditionTrue }) &&
		slices.ContainsFunc(p.Status.ContainerStatuses, func(s v1.ContainerStatus) bool {
			return s.Name == agentContainer && s.Ready && s.State.Running != nil
		})
}

func pendingReason(p *v1.Pod) (string, bool) {
	for _, c := range p.Status.Conditions {
		if c.Type == v1.PodScheduled && c.Reason == v1.PodReasonUnschedulable {
			msg := strings.ToLower(c.Message)
			return "Pod Unschedulable", strings.Contains(msg, "volume") || strings.Contains(msg, "node affinity") ||
				strings.Contains(msg, "node.kubernetes.io/unreachable") || strings.Contains(msg, "node.kubernetes.io/not-ready")
		}
	}
	if p.Status.Reason == "NodeLost" || p.Status.Phase == v1.PodUnknown {
		return "Pod node unavailable", true
	}
	for _, s := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
		if s.State.Waiting == nil {
			continue
		}
		switch s.State.Waiting.Reason {
		case "ImagePullBackOff", "ErrImagePull", "ErrImageNeverPull", "InvalidImageName":
			return "container image pull failed", false
		case "FailedMount", "FailedAttachVolume":
			return "Pod volume mount failed", true
		case "ContainerCreating":
			// Kubelet normally exposes FailedMount through Events. Without Events
			// RBAC, an assigned Pod stuck before setup is the mount signal.
			return "waiting for Pod volume mounts or container setup", p.Spec.NodeName != ""
		}
	}
	return "container not ready", false
}

func (r *run) waitPodExit(ctx context.Context) error {
	return wait.PollUntilContextCancel(ctx, r.backend.poll, true, func(ctx context.Context) (bool, error) {
		p, err := r.ownedPod(ctx)
		if err != nil {
			return false, err
		}
		switch p.Status.Phase {
		case v1.PodSucceeded:
			return true, nil
		case v1.PodFailed:
			return false, r.podFailure(p)
		}
		return false, nil
	})
}

func (r *run) podFailure(p *v1.Pod) error {
	if oom := podOOM(p); oom {
		return &execution.OOMError{Peak: -1, Limit: -1}
	}
	state, _ := pendingReason(p)
	return &execution.HostFailure{Message: "Sandbox Pod stopped: " + state}
}
