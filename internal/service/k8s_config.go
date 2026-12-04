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

	explicitCap    bool
	explicitHolder bool
	leaseHolder    string
}

// An explicit zero delegates concurrency to Multica. Omission uses the local cap.
func (c *K8sConfig) UnmarshalJSON(data []byte) error {
	type fields K8sConfig
	input := struct {
		*fields
		MaxConcurrent  *int            `json:"max_concurrent"`
		HolderIdentity json.RawMessage `json:"holder_identity"`
	}{fields: (*fields)(c)}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		return err
	}
	if input.MaxConcurrent != nil {
		c.MaxConcurrent, c.explicitCap = *input.MaxConcurrent, true
	}
	if input.HolderIdentity != nil {
		c.explicitHolder = true
		return json.Unmarshal(input.HolderIdentity, &c.HolderIdentity)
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
	if k.LeaseName != daemonLeaseName(c.Daemon) {
		return k, fmt.Errorf("kubernetes lease_name must match multica-sandbox-<daemon>")
	}
	if err := k.resolveHolder(); err != nil {
		return k, err
	}
	if len(validation.IsDNS1123Label(k.Namespace)) != 0 || len(validation.IsDNS1123Label(k.Template)) != 0 ||
		len(validation.IsDNS1123Subdomain(k.LeaseName)) != 0 || strings.TrimSpace(k.ClusterUID) == "" {
		return k, fmt.Errorf("kubernetes requires valid namespace, template, cluster_uid and lease_name")
	}
	quantity, err := resource.ParseQuantity(k.WorkdirSize)
	_, durationErr := optionalDuration(k.StartupTimeout, 150*time.Second)
	if err != nil || quantity.Sign() <= 0 || durationErr != nil || k.MaxConcurrent < 0 ||
		(k.StorageClass != "" && len(validation.IsDNS1123Subdomain(k.StorageClass)) != 0) {
		return k, fmt.Errorf("invalid kubernetes workdir_size, startup_timeout, max_concurrent or storage_class")
	}
	return k, nil
}

func (k *K8sConfig) defaults(daemon string) {
	if k.LeaseName == "" {
		k.LeaseName = daemonLeaseName(daemon)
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

func daemonLeaseName(daemon string) string { return "multica-sandbox-" + daemon }

func (k *K8sConfig) resolveHolder() error {
	podUID := os.Getenv("POD_UID")
	if k.Kubeconfig == "" {
		if k.explicitHolder || k.HolderIdentity != "" {
			return fmt.Errorf("kubernetes holder_identity requires an explicit kubeconfig")
		}
		if !uuid.MatchString(podUID) {
			return fmt.Errorf("in-cluster kubernetes requires POD_UID with a valid Pod UUID")
		}
		k.leaseHolder = podUID
		return nil
	}
	k.leaseHolder = k.HolderIdentity
	if k.leaseHolder == "" {
		k.leaseHolder = podUID
	}
	if k.leaseHolder == "" {
		k.leaseHolder, _ = os.Hostname()
	}
	if strings.TrimSpace(k.leaseHolder) == "" {
		return fmt.Errorf("kubernetes requires a nonempty Lease holder identity")
	}
	return nil
}
