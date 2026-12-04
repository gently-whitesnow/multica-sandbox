package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

type K8sConfig struct {
	Namespace      string `json:"namespace"`
	Template       string `json:"template"`
	ClusterUID     string `json:"cluster_uid"`
	LeaseName      string `json:"lease_name,omitempty"`
	HolderIdentity string `json:"holder_identity,omitempty"`
	StorageClass   string `json:"storage_class,omitempty"`
	WorkdirSize    string `json:"workdir_size,omitempty"`
	StartupTimeout string `json:"startup_timeout,omitempty"`
	MaxConcurrent  int    `json:"max_concurrent,omitempty"`
	Kubeconfig     string `json:"kubeconfig,omitempty"`

	explicitCap bool
}

// An explicit zero delegates concurrency to Multica. Omission uses the local cap.
func (c *K8sConfig) UnmarshalJSON(data []byte) error {
	type fields K8sConfig
	input := struct {
		*fields
		MaxConcurrent *int `json:"max_concurrent"`
	}{fields: (*fields)(c)}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		return err
	}
	if input.MaxConcurrent != nil {
		c.MaxConcurrent, c.explicitCap = *input.MaxConcurrent, true
	}
	return nil
}

func (c Config) normalizedK8s() (K8sConfig, error) {
	k := *c.Kubernetes
	if c.OpenCode == nil {
		return k, fmt.Errorf("kubernetes requires opencode")
	}
	if err := validateLoopbackRelays(c.OpenCode, k8sRuntime{}); err != nil {
		return k, err
	}
	k.defaults(c.Daemon)
	if len(validation.IsDNS1123Label(k.Namespace)) != 0 || len(validation.IsDNS1123Label(k.Template)) != 0 ||
		len(validation.IsDNS1123Subdomain(k.LeaseName)) != 0 || strings.TrimSpace(k.ClusterUID) == "" {
		return k, fmt.Errorf("kubernetes requires valid namespace, template, cluster_uid and lease_name")
	}
	quantity, err := resource.ParseQuantity(k.WorkdirSize)
	_, durationErr := optionalDuration(k.StartupTimeout, 150*time.Second)
	if err != nil || quantity.Sign() <= 0 || durationErr != nil || k.MaxConcurrent < 0 || k.HolderIdentity == "" ||
		(k.StorageClass != "" && len(validation.IsDNS1123Subdomain(k.StorageClass)) != 0) {
		return k, fmt.Errorf("invalid kubernetes workdir_size, startup_timeout, max_concurrent, holder_identity or storage_class")
	}
	return k, nil
}

func (k *K8sConfig) defaults(daemon string) {
	if k.LeaseName == "" {
		k.LeaseName = "multica-sandbox-" + daemon
	}
	if k.HolderIdentity == "" {
		k.HolderIdentity = os.Getenv("POD_UID")
	}
	if k.HolderIdentity == "" {
		k.HolderIdentity, _ = os.Hostname()
	}
	if k.WorkdirSize == "" {
		k.WorkdirSize = "2Gi"
	}
	if k.StartupTimeout == "" {
		k.StartupTimeout = "150s"
	}
	if !k.explicitCap && k.MaxConcurrent == 0 {
		k.MaxConcurrent = 1
	}
}
