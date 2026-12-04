package k8s

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

const templateVersionLabel = "galaxy.whitesnow.tech/sandbox-template-version"

type blueprint struct {
	pod     map[string]any
	uid     string
	version string
	volume  int
}

func (b *Backend) Validate(ctx context.Context) error {
	_, err := b.template(ctx)
	return err
}

func (b *Backend) template(ctx context.Context) (blueprint, error) {
	t, err := b.crds.Resource(templates).Namespace(b.config.Namespace).Get(ctx, b.config.Template, metav1.GetOptions{})
	if err != nil {
		return blueprint{}, fmt.Errorf("read SandboxTemplate: %w", err)
	}
	claims, _, err := unstructured.NestedSlice(t.Object, "spec", "volumeClaimTemplates")
	if err != nil || len(claims) != 0 {
		return blueprint{}, fmt.Errorf("SandboxTemplate must omit volumeClaimTemplates")
	}
	version := t.GetLabels()[templateVersionLabel]
	if version == "" {
		version = t.GetResourceVersion()
	}
	if t.GetUID() == "" || version == "" || len(validation.IsValidLabelValue(version)) != 0 {
		return blueprint{}, fmt.Errorf("SandboxTemplate identity is invalid")
	}
	pod, _, err := unstructured.NestedMap(t.Object, "spec", "podTemplate")
	if err != nil || namedItem(pod, "containers", agentContainer) < 0 {
		return blueprint{}, fmt.Errorf("SandboxTemplate requires the agent container")
	}
	volume := namedItem(pod, "volumes", "workdir")
	if volume < 0 {
		return blueprint{}, fmt.Errorf("SandboxTemplate requires the workdir volume")
	}
	return blueprint{pod: pod, volume: volume, uid: string(t.GetUID()), version: version}, nil
}

func namedItem(pod map[string]any, key, name string) int {
	items, _, _ := unstructured.NestedSlice(pod, "spec", key)
	index := -1
	for i, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			return -1
		}
		if entry["name"] == name {
			if index >= 0 {
				return -1
			}
			index = i
		}
	}
	return index
}

func (b *Backend) sandbox(name string, t blueprint, s session, shutdown time.Time) (*unstructured.Unstructured, error) {
	labels := map[string]string{ownerLabel: b.config.Owner, attemptLabel: name, prefix + "template": b.config.Template,
		prefix + "template-uid": t.uid, prefix + "template-version": t.version, sessionLabel: s.key, generationLabel: s.generation}
	pod, err := podWithClaim(t, s.name)
	if err != nil {
		return nil, err
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": sandboxAPI, "kind": "Sandbox",
		"spec": map[string]any{"podTemplate": pod, "service": false, "failedPodPolicy": "Retain",
			"shutdownTime": shutdown.UTC().Format(time.RFC3339), "shutdownPolicy": "Delete"},
	}}
	obj.SetNamespace(b.config.Namespace)
	obj.SetName(name)
	obj.SetLabels(labels)
	return obj, nil
}

func podWithClaim(t blueprint, claim string) (map[string]any, error) {
	pod := (&unstructured.Unstructured{Object: t.pod}).DeepCopy().Object
	volumes, _, _ := unstructured.NestedSlice(pod, "spec", "volumes")
	workdir := volumes[t.volume].(map[string]any)
	if claim == "" {
		if _, ok := workdir["emptyDir"].(map[string]any); !ok || len(workdir) != 2 {
			return nil, fmt.Errorf("episodic attempts require an emptyDir workdir in SandboxTemplate")
		}
		return pod, nil
	}
	volumes[t.volume] = map[string]any{"name": "workdir", "persistentVolumeClaim": map[string]any{"claimName": claim}}
	return pod, unstructured.SetNestedSlice(pod, volumes, "spec", "volumes")
}
