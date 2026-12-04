package k8s

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
)

type startupFailure struct {
	err       error
	storage   bool
	checkNode bool
}

const podUnschedulable = "Pod Unschedulable"

func (e *startupFailure) Error() string { return e.err.Error() }
func (e *startupFailure) Unwrap() error { return e.err }

func (r *run) waitWorkdir(ctx context.Context) error {
	b := r.backend
	err := wait.PollUntilContextCancel(ctx, b.poll, true, func(ctx context.Context) (bool, error) {
		live, err := b.liveClaims(ctx)
		if err != nil {
			return false, err
		}
		refs, referenced := live[r.session.name]
		if refs.nodeLostPod && !refs.otherPod {
			return false, &startupFailure{err: fmt.Errorf("previous Pod lost its node while holding the workdir"), storage: true}
		}
		return !referenced, nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("waiting for the previous attempt to release its workdir: %w", err)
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
	state := "waiting for Sandbox Pod"
	var storage bool
	err := wait.PollUntilContextCancel(ctx, r.backend.poll, true, func(ctx context.Context) (bool, error) {
		p, err := r.ownedPod(ctx)
		if apierrors.IsNotFound(err) {
			state, storage = "waiting for Sandbox Pod", false
			return false, nil
		}
		if err != nil {
			storage = false
			return false, err
		}
		if p.DeletionTimestamp != nil || p.Status.Phase == v1.PodFailed || p.Status.Phase == v1.PodSucceeded {
			state, storage := pendingReason(p)
			return false, &startupFailure{err: podFailure(p, state), storage: storage, checkNode: state == podUnschedulable}
		}
		if readyAgent(p) {
			r.podID, r.nodeName = p.UID, p.Spec.NodeName
			return true, nil
		}
		state, storage = pendingReason(p)
		return false, nil
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return &startupFailure{err: fmt.Errorf("Sandbox startup timed out: %s: %w", state, err), storage: storage, checkNode: state == podUnschedulable}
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
	switch p.Status.Reason {
	case "NodeLost":
		return "Pod node unavailable", true
	case "FailedMount", "FailedAttachVolume":
		return "Pod volume mount failed", true
	}
	for _, c := range p.Status.Conditions {
		if c.Type == v1.PodScheduled && c.Reason == v1.PodReasonUnschedulable {
			return podUnschedulable, schedulingStorageFailure(c.Message)
		}
	}
	const notReady = "container not ready"
	state := notReady
	for _, s := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
		if s.State.Waiting == nil {
			continue
		}
		switch s.State.Waiting.Reason {
		case "ImagePullBackOff", "ErrImagePull", "ErrImageNeverPull", "InvalidImageName":
			state = "container image pull failed"
		case "FailedMount", "FailedAttachVolume":
			return "Pod volume mount failed", true
		case "ContainerCreating":
			if state == notReady {
				state = "container setup in progress"
			}
		}
	}
	return state, false
}

func schedulingStorageFailure(message string) bool {
	msg, ok := strings.CutPrefix(strings.ToLower(message), "0/")
	if !ok {
		return false
	}
	nodes, reasons, ok := strings.Cut(msg, " nodes are available: ")
	remaining, err := strconv.Atoi(nodes)
	if !ok || err != nil || remaining < 1 {
		return false
	}
	total, tainted := remaining, 0
	// Preemption diagnostics describe a separate scheduling phase.
	reasons, _, _ = strings.Cut(reasons, ". preemption:")
	for entry := range strings.SplitSeq(strings.TrimSuffix(reasons, "."), ",") {
		count, reason, _ := strings.Cut(strings.TrimSpace(entry), " ")
		rejected, err := strconv.Atoi(count)
		if err != nil || rejected < 1 || rejected > remaining {
			return false
		}
		switch reason {
		case "node(s) didn't match persistentvolume's node affinity", "node(s) had volume node affinity conflict":
		default:
			if rejected != 1 || tainted != 0 || !storageSchedulingTaint(reason) {
				return false
			}
			tainted++
		}
		remaining -= rejected
	}
	return remaining == 0 && tainted < total
}

func storageSchedulingTaint(reason string) bool {
	if reason == "node(s) had untolerated taint(s)" {
		return true
	}
	taint, ok := strings.CutPrefix(reason, "node(s) had untolerated taint {")
	if !ok {
		return false
	}
	taint, ok = strings.CutSuffix(taint, "}")
	key, value, hasValue := strings.Cut(taint, ":")
	return ok && hasValue && (key == "node.kubernetes.io/unreachable" || key == "node.kubernetes.io/not-ready") &&
		len(validation.IsValidLabelValue(strings.TrimSpace(value))) == 0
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
			state, _ := pendingReason(p)
			return false, podFailure(p, state)
		}
		return false, nil
	})
}

func podFailure(p *v1.Pod, state string) error {
	if podOOM(p) {
		return &execution.OOMError{Peak: -1, Limit: -1}
	}
	return &execution.HostFailure{Message: "Sandbox Pod stopped: " + state}
}
