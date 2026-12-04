package k8s

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clienttest "k8s.io/client-go/testing"
)

var issueWorkdir = execution.Workdir{Workspace: "workspace", Agent: "agent-id", Issue: "issue-id"}

func TestStartCopiesApprovedTemplate(t *testing.T) {
	f := newFixture(t)
	f.config.StorageClass = "local"
	started, err := f.Start(t.Context(), "attempt", issueWorkdir)
	r := must(t, started, err).(*run)
	obj, err := f.sandboxAPI().Get(t.Context(), r.name, metav1.GetOptions{})
	s := must(t, obj, err)
	spec, _, _ := unstructured.NestedMap(s.Object, "spec")
	wantTime := f.now().Add(f.config.AttemptTimeout + 30*time.Second).Format(time.RFC3339)
	for key, want := range map[string]any{"service": false, "failedPodPolicy": "Retain", "shutdownTime": wantTime, "shutdownPolicy": "Delete"} {
		if spec[key] != want {
			t.Errorf("spec.%s = %v, want %v", key, spec[key], want)
		}
	}
	if len(spec) != 5 {
		t.Fatalf("unexpected Sandbox spec fields: %v", spec)
	}
	verifyPodCopy(t, spec["podTemplate"], r.session.name)
	verifySandboxLabels(t, s.GetLabels(), r)
	p := f.pvc(t.Context(), r.session.name)
	if len(p.OwnerReferences) != 0 || p.Spec.StorageClassName == nil || *p.Spec.StorageClassName != "local" ||
		p.Spec.Resources.Requests.Storage().String() != "2Gi" {
		t.Fatalf("unexpected PVC: %v", p)
	}
}

func verifyPodCopy(t *testing.T, got any, claim string) {
	t.Helper()
	want, _, _ := unstructured.NestedMap(testTemplate().Object, "spec", "podTemplate")
	spec := want["spec"].(map[string]any)
	if claim != "" {
		spec["volumes"].([]any)[1] = map[string]any{"name": "workdir", "persistentVolumeClaim": map[string]any{"claimName": claim}}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("podTemplate = %#v, want %#v", got, want)
	}
}

func verifySandboxLabels(t *testing.T, labels map[string]string, r *run) {
	t.Helper()
	want := map[string]string{ownerLabel: "controller", attemptLabel: r.name, sessionLabel: r.session.key, generationLabel: "1",
		prefix + "template": "multica-agent", prefix + "template-uid": "template-id", prefix + "template-version": "1"}
	if !reflect.DeepEqual(labels, want) {
		t.Fatalf("Sandbox labels = %v, want %v", labels, want)
	}
}

func TestEpisodicAttemptKeepsEmptyDir(t *testing.T) {
	f := newFixture(t)
	started, err := f.Start(t.Context(), "attempt", execution.Workdir{})
	r := must(t, started, err).(*run)
	if id, reused := r.Workdir(); id != "" || reused {
		t.Fatalf("episodic workdir = %q, %v", id, reused)
	}
	s, err := f.sandboxAPI().Get(t.Context(), r.name, metav1.GetOptions{})
	pod, _, _ := unstructured.NestedMap(must(t, s, err).Object, "spec", "podTemplate")
	verifyPodCopy(t, pod, "")
	pvcs, err := f.pvcs().List(t.Context(), metav1.ListOptions{})
	if len(must(t, pvcs, err).Items) != 0 {
		t.Fatal("episodic attempt created a PVC")
	}
}

func TestValidateRejectsIncompatibleTemplate(t *testing.T) {
	for _, field := range []string{"containers", "volumes", "volumeClaimTemplates"} {
		t.Run(field, func(t *testing.T) {
			f := newFixture(t)
			obj := testTemplate()
			if field == "volumeClaimTemplates" {
				checkOK(t, unstructured.SetNestedSlice(obj.Object, []any{map[string]any{}}, "spec", field))
			} else {
				unstructured.RemoveNestedField(obj.Object, "spec", "podTemplate", "spec", field)
			}
			_, err := f.dynamic.Resource(templates).Namespace(f.config.Namespace).Update(t.Context(), obj, metav1.UpdateOptions{})
			checkOK(t, err)
			if err := f.Validate(t.Context()); err == nil {
				t.Fatal("accepted incompatible template")
			}
		})
	}
}

func TestBoundDiskStartupTimeoutReplacesGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		old := seedSession(t, f, issueWorkdir, "seed", true)
		f.retainPod = true
		f.beforePod = func(p *v1.Pod) {
			if p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName == old.name {
				p.Status = v1.PodStatus{Phase: v1.PodPending, Conditions: []v1.PodCondition{
					{Type: v1.PodScheduled, Status: v1.ConditionFalse, Reason: v1.PodReasonUnschedulable,
						Message: "0/2 nodes are available: 2 node(s) had volume node affinity conflict."},
				}}
			}
		}
		started, err := f.Start(t.Context(), "attempt", issueWorkdir)
		r := must(t, started, err).(*run)
		id, reused := r.Workdir()
		if id == "" || id == old.workdir || reused || r.session.generation != "2" || r.session.name == old.name {
			t.Fatalf("replacement workdir = %q, reused=%t, session=%+v", id, reused, r.session)
		}
		assertSuperseded(t, f, old)
		pods, err := f.core.Pods(f.config.Namespace).List(t.Context(), metav1.ListOptions{})
		if len(must(t, pods, err).Items) != 2 {
			t.Fatal("fallback fixture must keep the old Pod on its original workdir")
		}
		checkOK(t, r.Remove(t.Context()))
	})
}

func assertSuperseded(t *testing.T, f *fixture, old session) {
	t.Helper()
	p := f.pvc(t.Context(), old.name)
	if p.Annotations[supersededKey] == "" || p.Annotations[activeKey] != "" {
		t.Fatalf("old generation not retired: %v", p.Annotations)
	}
}

func TestK3sFailoverCommitsOnlyAfterReady(t *testing.T) {
	for name, ready := range map[string]bool{"commit": true, "rollback": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t)
				old := seedSession(t, f, issueWorkdir, "seed", true)
				deleted := observeGC(t, f, nil)
				nextName := sessionName(old.key, "2")
				f.beforePod = func(p *v1.Pod) {
					claim := p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName
					if claim == nextName {
						previous := f.pvc(t.Context(), old.name)
						if previous.Annotations[activeKey] != "" || previous.Annotations[supersededKey] != "" ||
							previous.Annotations[replacementKey] != p.Name {
							t.Fatalf("old generation changed before candidate readiness: %v", previous.Annotations)
						}
						if !provisional(f.pvc(t.Context(), nextName)) {
							t.Fatal("candidate became eligible before readiness")
						}
						if ready {
							return
						}
					}
					p.Status = v1.PodStatus{Phase: v1.PodPending, Conditions: []v1.PodCondition{{
						Type: v1.PodScheduled, Status: v1.ConditionFalse, Reason: v1.PodReasonUnschedulable, Message: k3sLostPVNode,
					}}}
				}
				started, err := f.Start(t.Context(), "failover", issueWorkdir)
				if !ready {
					requireTransient(t, err)
					assertWorkdirPreserved(t, f, old)
					if !reflect.DeepEqual(*deleted, []string{nextName}) {
						t.Fatalf("rollback deleted %v, want only %s", *deleted, nextName)
					}
					return
				}
				r := must(t, started, err).(*run)
				id, reused := r.Workdir()
				if id == "" || id == old.workdir || reused || r.session.name != nextName || len(*deleted) != 0 {
					t.Fatalf("committed workdir = %q, reused=%t, session=%+v, deleted=%v", id, reused, r.session, *deleted)
				}
				assertSuperseded(t, f, old)
				if p := f.pvc(t.Context(), nextName); provisional(p) || p.Annotations[lastNodeKey] != "ready-node" {
					t.Fatalf("candidate readiness was not recorded: %v", p.Annotations)
				}
			})
		})
	}
}

func TestUnconfirmedStartupTimeoutPreservesBoundDisk(t *testing.T) {
	for reason, message := range map[string]string{
		"ContainerCreating": "container setup in progress",
		"ImagePullBackOff":  "container image pull failed",
	} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t)
				s := seedSession(t, f, issueWorkdir, "seed", true)
				f.beforePod = func(p *v1.Pod) {
					p.Spec.NodeName = "available-node"
					p.Status = v1.PodStatus{Phase: v1.PodPending, ContainerStatuses: []v1.ContainerStatus{{
						Name: agentContainer, State: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: reason}},
					}}}
				}
				_, err := f.Start(t.Context(), "attempt", issueWorkdir)
				requireTransient(t, err)
				if !strings.Contains(err.Error(), message) {
					t.Fatalf("startup result = %v, want %q", err, message)
				}
				assertWorkdirPreserved(t, f, s)
			})
		})
	}
}

const (
	k3sLostPVNode            = "0/3 nodes are available: 1 node(s) had untolerated taint(s), 2 node(s) didn't match PersistentVolume's node affinity."
	k3sAllTainted            = "0/3 nodes are available: 3 node(s) had untolerated taint(s)."
	cordonedNodes            = "0/3 nodes are available: 3 node(s) were unschedulable."
	cordonWithAffinity       = "0/3 nodes are available: 1 node(s) were unschedulable, 2 node(s) didn't match PersistentVolume's node affinity."
	insufficientWithAffinity = "0/3 nodes are available: 1 Insufficient memory, 2 node(s) didn't match PersistentVolume's node affinity."
	notReadyWithInsufficient = "0/3 nodes are available: 1 node(s) had untolerated taint {node.kubernetes.io/not-ready: }, 1 Insufficient memory, 1 node(s) didn't match PersistentVolume's node affinity."
)

func TestSchedulingStorageFailure(t *testing.T) {
	for message, want := range map[string]bool{
		k3sLostPVNode: true,
		k3sAllTainted: false,
		"0/3 nodes are available: 2 node(s) had untolerated taint(s), 1 node(s) didn't match PersistentVolume's node affinity.":                                 false,
		"0/1 nodes are available: 1 node(s) had untolerated taint(s).":                                                                                          false,
		"0/3 nodes are available: 1 node(s) had untolerated taint {node.kubernetes.io/unreachable: }, 2 node(s) didn't match PersistentVolume's node affinity.": true,
		"0/3 nodes are available: 3 node(s) didn't match PersistentVolume's node affinity.":                                                                     true,
		cordonedNodes:            false,
		cordonWithAffinity:       false,
		insufficientWithAffinity: false,
		notReadyWithInsufficient: false,
		"0/2 nodes are available: 2 node(s) didn't match PersistentVolume's node affinity. preemption: 0/2 nodes are available.":                          true,
		"0/3 nodes are available: 3 node(s) had untolerated taint {node.kubernetes.io/not-ready: }.":                                                      false,
		"0/3 nodes are available: 1 node(s) had untolerated taint {node.kubernetes.io/not-ready: }, 2 node(s) had volume node affinity conflict.":         true,
		"0/3 nodes are available: 2 node(s) didn't match PersistentVolume's node affinity":                                                                false,
		"0/3 nodes are available: 4 node(s) had volume node affinity conflict.":                                                                           false,
		"0/3 nodes are available: 1 Too many pods, 2 node(s) had volume node affinity conflict.":                                                          false,
		"0/3 nodes are available: 1 node(s) had untolerated taint {custom: node.kubernetes.io/unreachable}, 2 node(s) had volume node affinity conflict.": false,
		"0/3 nodes are available: 3 node(s) didn't match Pod's node affinity/selector.":                                                                   false,
	} {
		if got := schedulingStorageFailure(message); got != want {
			t.Errorf("storage evidence for %q = %t, want %t", message, got, want)
		}
	}
}

func TestAmbiguousSchedulingFailurePreservesBoundDisk(t *testing.T) {
	for name, message := range map[string]string{
		"all nodes tainted":           k3sAllTainted,
		"cordon":                      cordonedNodes,
		"cordon with volume affinity": cordonWithAffinity,
		"insufficient memory with volume affinity": insufficientWithAffinity,
		"not ready with insufficient memory":       notReadyWithInsufficient,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t)
				old := seedSession(t, f, issueWorkdir, "seed", true)
				f.beforePod = func(p *v1.Pod) {
					p.Status = v1.PodStatus{Phase: v1.PodPending, Conditions: []v1.PodCondition{{
						Type: v1.PodScheduled, Status: v1.ConditionFalse, Reason: v1.PodReasonUnschedulable, Message: message,
					}}}
				}
				_, err := f.Start(t.Context(), "attempt", issueWorkdir)
				requireTransient(t, err)
				assertWorkdirPreserved(t, f, old)
			})
		})
	}
}

func TestWorkdirListDeadlinePreservesBoundDisk(t *testing.T) {
	f := newFixture(t)
	s := seedSession(t, f, issueWorkdir, "seed", true)
	f.dynamic.PrependReactor("list", "sandboxes", func(clienttest.Action) (bool, runtime.Object, error) {
		return true, nil, context.DeadlineExceeded
	})
	_, err := f.Start(t.Context(), "attempt", issueWorkdir)
	requireTransient(t, err)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("workdir List error = %v", err)
	}
	assertWorkdirPreserved(t, f, s)
}

func assertWorkdirPreserved(t *testing.T, f *fixture, old session) {
	t.Helper()
	p := f.pvc(t.Context(), old.name)
	if p.Annotations[activeKey] != "" || p.Annotations[supersededKey] != "" || p.Annotations[replacementKey] != "" ||
		p.Annotations[workdirKey] != old.workdir || p.Labels[generationLabel] != old.generation {
		t.Fatalf("startup failure changed the retained generation: %v", p.Annotations)
	}
	claims, err := f.pvcs().List(t.Context(), metav1.ListOptions{})
	if len(must(t, claims, err).Items) != 1 {
		t.Fatal("startup failure created another generation")
	}
	pods, err := f.core.Pods(f.config.Namespace).List(t.Context(), metav1.ListOptions{})
	if len(must(t, pods, err).Items) != 0 {
		t.Fatal("startup failure left a Pod behind")
	}
}

func TestTerminalNodeLostReplacesBoundDisk(t *testing.T) {
	f := newFixture(t)
	old := seedSession(t, f, issueWorkdir, "seed", true)
	f.beforePod = func(p *v1.Pod) {
		if p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName == old.name {
			p.Status = v1.PodStatus{Phase: v1.PodFailed, Reason: "NodeLost"}
		}
	}
	started, err := f.Start(t.Context(), "attempt", issueWorkdir)
	r := must(t, started, err).(*run)
	id, reused := r.Workdir()
	if id == "" || reused || id == old.workdir || r.session.generation != "2" {
		t.Fatalf("NodeLost workdir = %q, reused=%t, generation=%s", id, reused, r.session.generation)
	}
	assertSuperseded(t, f, old)
}

func requireTransient(t *testing.T, err error) {
	t.Helper()
	var rejected *execution.RejectedError
	if !errors.As(err, &rejected) || !rejected.Transient() {
		t.Fatalf("expected transient rejection, got %v", err)
	}
}

func TestSandboxRemovalUsesUIDAndToleratesRace(t *testing.T) {
	f := newFixture(t)
	started, err := f.Start(t.Context(), "attempt", execution.Workdir{})
	r := must(t, started, err).(*run)
	f.dynamic.PrependReactor("delete", "sandboxes", func(a clienttest.Action) (bool, runtime.Object, error) {
		del := a.(clienttest.DeleteAction)
		opts := del.GetDeleteOptions().Preconditions
		if del.GetName() != r.name || opts == nil || opts.UID == nil || *opts.UID != r.uid {
			t.Fatalf("unexpected Sandbox delete: %v", del)
		}
		return true, nil, apierrors.NewConflict(sandboxes.GroupResource(), r.name, errors.New("replacement UID"))
	})
	checkOK(t, r.Remove(t.Context()))
}
