package k8s

import (
	"errors"
	"testing"
	"testing/synctest"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttest "k8s.io/client-go/testing"
)

func TestSchedulingFailoverConfirmsBoundNode(t *testing.T) {
	for name, tc := range map[string]struct {
		ready   v1.ConditionStatus
		taint   string
		replace bool
		missing bool
	}{
		"maintenance":           {ready: v1.ConditionTrue, taint: "maintenance"},
		"cordon taint":          {ready: v1.ConditionTrue, taint: v1.TaintNodeUnschedulable},
		"readiness unpublished": {},
		"node not ready":        {ready: v1.ConditionFalse, replace: true},
		"readiness unknown":     {ready: v1.ConditionUnknown, replace: true},
		"unreachable taint":     {ready: v1.ConditionTrue, taint: v1.TaintNodeUnreachable, replace: true},
		"out of service taint":  {ready: v1.ConditionTrue, taint: v1.TaintNodeOutOfService, replace: true},
		"node deleted":          {missing: true, replace: true},
		"node lookup forbidden": {missing: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t)
				old := seedSession(t, f, issueWorkdir, "seed", true)
				nodeName := f.pvc(t.Context(), old.name).Annotations[selectedNodeKey]
				if !tc.missing {
					nodeName = addNodeEvidence(t, f, old, tc.ready, tc.taint)
				}
				if name == "node lookup forbidden" {
					f.coreFake.PrependReactor("get", "nodes", func(clienttest.Action) (bool, runtime.Object, error) {
						return true, nil, apierrors.NewForbidden(v1.Resource("nodes"), nodeName, errors.New("no get permission"))
					})
				}
				f.beforePod = func(p *v1.Pod) {
					if p.Spec.Volumes[0].PersistentVolumeClaim.ClaimName == old.name {
						setSchedulingFailure(p)
					}
				}
				started, err := f.Start(t.Context(), "attempt", issueWorkdir)
				assertNodeLookup(t, f, nodeName)
				if !tc.replace {
					requireTransient(t, err)
					assertWorkdirPreserved(t, f, old)
					return
				}
				if id, reused := must(t, started, err).Workdir(); id == old.workdir || reused {
					t.Fatalf("confirmed failure reused old workdir %q", id)
				}
				assertSuperseded(t, f, old)
			})
		})
	}
}

func addNodeEvidence(t *testing.T, f *fixture, old session, ready v1.ConditionStatus, taint string) string {
	t.Helper()
	p := f.pvc(t.Context(), old.name)
	// The last successful Pod's node takes precedence over the original
	// provisioning hint. There is deliberately no Node for the hint.
	p.Annotations[lastNodeKey] = "last-successful-node"
	_, err := f.pvcs().Update(t.Context(), p, metav1.UpdateOptions{})
	checkOK(t, err)
	n := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: p.Annotations[lastNodeKey]}}
	if ready != "" {
		n.Status.Conditions = []v1.NodeCondition{{Type: v1.NodeReady, Status: ready}}
	}
	if taint != "" {
		n.Spec.Taints = []v1.Taint{{Key: taint, Value: "true", Effect: v1.TaintEffectNoSchedule}}
	}
	_, err = f.core.Nodes().Create(t.Context(), n, metav1.CreateOptions{})
	checkOK(t, err)
	return n.Name
}

func assertNodeLookup(t *testing.T, f *fixture, name string) {
	t.Helper()
	gets := 0
	for _, a := range f.coreFake.Actions() {
		if a.GetResource().Resource != "nodes" || a.GetVerb() == "create" {
			continue
		}
		get, ok := a.(clienttest.GetAction)
		if !ok || get.GetName() != name {
			t.Fatalf("unexpected Node request: %v", a)
		}
		gets++
	}
	if gets != 1 {
		t.Fatalf("Node GET count = %d, want 1", gets)
	}
}

func setSchedulingFailure(p *v1.Pod) {
	p.Status = v1.PodStatus{Phase: v1.PodPending, Conditions: []v1.PodCondition{{
		Type: v1.PodScheduled, Status: v1.ConditionFalse, Reason: v1.PodReasonUnschedulable, Message: k3sLostPVNode,
	}}}
}
