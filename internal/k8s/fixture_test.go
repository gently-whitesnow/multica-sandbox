package k8s

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/scheme"
	corefake "k8s.io/client-go/kubernetes/typed/core/v1/fake"
	clienttest "k8s.io/client-go/testing"
)

type fixture struct {
	*Backend
	t         *testing.T
	dynamic   *dynamicfake.FakeDynamicClient
	coreFake  *clienttest.Fake
	objects   clienttest.ObjectTracker
	version   int
	beforePod func(*v1.Pod)
	retainPod bool
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	tracker := clienttest.NewObjectTracker(scheme.Scheme, scheme.Codecs.UniversalDecoder())
	core := &clienttest.Fake{}
	core.AddReactor("*", "*", clienttest.ObjectReaction(tracker))
	f := &fixture{t: t, coreFake: core, objects: tracker}
	f.dynamic = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{sandboxes: "SandboxList"}, testTemplate())
	f.Backend = &Backend{
		config: Config{Namespace: "agent-sandboxes", Template: "multica-agent", Owner: "controller",
			WorkdirSize: resource.MustParse("2Gi"), StartupTimeout: 25 * time.Millisecond, AttemptTimeout: 5 * time.Minute},
		core: &corefake.FakeCoreV1{Fake: core}, crds: f.dynamic, leader: t.Context(),
		now:  func() time.Time { return time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) },
		poll: 5 * time.Millisecond,
	}
	core.PrependReactor("create", "persistentvolumeclaims", f.createPVC)
	core.PrependReactor("update", "persistentvolumeclaims", f.updatePVC)
	f.dynamic.PrependReactor("create", "sandboxes", f.createSandbox)
	f.dynamic.PrependReactor("delete", "sandboxes", f.deleteSandboxForTest)
	return f
}

func testTemplate() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "extensions.agents.x-k8s.io/v1beta1", "kind": "SandboxTemplate",
		"metadata": map[string]any{"namespace": "agent-sandboxes", "name": "multica-agent",
			"uid": "template-id", "resourceVersion": "101", "labels": map[string]any{templateVersionLabel: "1"}},
		"spec": map[string]any{"podTemplate": map[string]any{
			"metadata": map[string]any{"labels": map[string]any{"execution": "yes"}},
			"spec": map[string]any{
				"runtimeClassName": "platform-selected", "hostUsers": false,
				"containers": []any{map[string]any{"name": "agent", "image": "example.com/agent:fixed"}},
				"volumes": []any{
					map[string]any{"name": "workspace", "emptyDir": map[string]any{}},
					map[string]any{"name": "workdir", "emptyDir": map[string]any{"sizeLimit": "1Gi"}},
				},
			},
		}},
	}}
}

func (f *fixture) nextVersion() string {
	f.version++
	return strconv.Itoa(f.version)
}

func (f *fixture) createPVC(a clienttest.Action) (bool, runtime.Object, error) {
	p := a.(clienttest.CreateAction).GetObject().(*v1.PersistentVolumeClaim)
	p.ResourceVersion = f.nextVersion()
	p.UID = types.UID("pvc-" + p.ResourceVersion)
	return false, nil, nil
}

func (f *fixture) updatePVC(a clienttest.Action) (bool, runtime.Object, error) {
	p := a.(clienttest.UpdateAction).GetObject().(*v1.PersistentVolumeClaim)
	old, err := f.objects.Get(a.GetResource(), a.GetNamespace(), p.Name)
	if err != nil {
		return true, nil, err
	}
	previous := old.(*v1.PersistentVolumeClaim)
	if p.UID != previous.UID || p.ResourceVersion != previous.ResourceVersion {
		return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), p.Name, fmt.Errorf("stale PVC"))
	}
	p.ResourceVersion = f.nextVersion()
	return false, nil, nil
}

func (f *fixture) createSandbox(a clienttest.Action) (bool, runtime.Object, error) {
	s := a.(clienttest.CreateAction).GetObject().(*unstructured.Unstructured)
	s.SetUID(types.UID("sandbox-" + s.GetName()))
	p := readyPod(s.GetNamespace(), s.GetName(), s.GetUID())
	volumes, _, _ := unstructured.NestedSlice(s.Object, "spec", "podTemplate", "spec", "volumes")
	for _, item := range volumes {
		claim, _, _ := unstructured.NestedString(item.(map[string]any), "persistentVolumeClaim", "claimName")
		if claim != "" {
			p.Spec.Volumes = append(p.Spec.Volumes, v1.Volume{Name: "workdir", VolumeSource: v1.VolumeSource{
				PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			}})
		}
	}
	if f.beforePod != nil {
		f.beforePod(p)
	}
	_, err := f.core.Pods(p.Namespace).Create(f.t.Context(), p, metav1.CreateOptions{})
	return err != nil, nil, err
}

func (f *fixture) deleteSandboxForTest(a clienttest.Action) (bool, runtime.Object, error) {
	del := a.(clienttest.DeleteAction)
	if !f.retainPod {
		err := f.core.Pods(a.GetNamespace()).Delete(f.t.Context(), del.GetName(), metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return true, nil, err
		}
	}
	return false, nil, nil
}

func readyPod(namespace, name string, uid types.UID) *v1.Pod {
	controller := true
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID("pod-" + name),
			OwnerReferences: []metav1.OwnerReference{{APIVersion: sandboxAPI, Kind: "Sandbox", Name: name, UID: uid, Controller: &controller}}},
		Spec: v1.PodSpec{NodeName: "ready-node"},
		Status: v1.PodStatus{Phase: v1.PodRunning,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			ContainerStatuses: []v1.ContainerStatus{{Name: agentContainer, Ready: true,
				State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}}}},
	}
}

func must[T any](t *testing.T, value T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func checkOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) pvc(ctx context.Context, name string) *v1.PersistentVolumeClaim {
	f.t.Helper()
	p, err := f.pvcs().Get(ctx, name, metav1.GetOptions{})
	return must(f.t, p, err)
}
