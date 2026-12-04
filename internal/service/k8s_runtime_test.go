package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "k8s.io/api/coordination/v1"
	"k8s.io/client-go/kubernetes/scheme"
)

const k8sDaemon = "0640d299-4a18-42ef-afde-000000000001"
const k8sPodUID = "5e2fd8b5-a2b5-4199-8383-52ad76fbd67b"
const k8sBlock = `"kubernetes":{"namespace":"agent-sandboxes","template":"multica-agent","cluster_uid":"cluster-test"}`

func writeK8sConfig(t *testing.T, fields string) string {
	t.Helper()
	return writeFixtureFile(t, "controller.json", fmt.Sprintf(`{"daemon":%q,"timeout":"10m",%s}`, k8sDaemon, fields))
}

func writeFixtureFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadConfigKubernetesDefaults(t *testing.T) {
	t.Setenv("POD_UID", k8sPodUID)
	c, err := ReadConfig(writeK8sConfig(t, `"opencode":{},`+k8sBlock))
	if err != nil {
		t.Fatal(err)
	}
	k := c.Kubernetes
	if c.Image != "" || k.Namespace != "agent-sandboxes" || k.Template != "multica-agent" || k.ClusterUID != "cluster-test" ||
		k.LeaseName != "multica-sandbox-"+k8sDaemon || k.leaseHolder != k8sPodUID || k.WorkdirSize != "2Gi" ||
		k.StartupTimeout != "150s" || k.MaxConcurrent != 1 {
		t.Fatalf("default Kubernetes config = %+v", k)
	}
}

func TestReadConfigKubernetesCapAndHolderOverrides(t *testing.T) {
	t.Setenv("POD_UID", k8sPodUID)
	block := strings.TrimSuffix(k8sBlock, "}") + `,"max_concurrent":0,"holder_identity":"manual","storage_class":"local-path","kubeconfig":"fixture"}`
	c, err := ReadConfig(writeK8sConfig(t, `"opencode":{},`+block))
	if err != nil {
		t.Fatal(err)
	}
	k, err := c.normalizedK8s()
	if err != nil || k.MaxConcurrent != 0 || k.leaseHolder != "manual" || k.StorageClass != "local-path" {
		t.Fatalf("Kubernetes overrides = %+v, %v", k, err)
	}
	t.Setenv("POD_UID", "")
	c.Kubernetes.HolderIdentity = ""
	host, _ := os.Hostname()
	k, err = c.normalizedK8s()
	if err != nil || k.leaseHolder != host {
		t.Fatalf("hostname fallback = %q, %v", k.leaseHolder, err)
	}
}

func TestReadConfigRejectsUnsupportedKubernetesSettings(t *testing.T) {
	t.Setenv("POD_UID", k8sPodUID)
	for name, tc := range map[string]struct{ fields, message string }{
		"missing OpenCode": {k8sBlock, "requires opencode"},
		"Git relay":        {`"opencode":{"git_relay":{}},` + k8sBlock, "require a backend with loopback forwarding"},
		"forge relay":      {`"opencode":{"forge_relay":{}},` + k8sBlock, "require a backend with loopback forwarding"},
		"missing scope":    {`"opencode":{},` + strings.ReplaceAll(k8sBlock, "cluster-test", ""), "cluster_uid"},
		"negative cap":     {`"opencode":{},` + strings.TrimSuffix(k8sBlock, "}") + `,"max_concurrent":-1}`, "max_concurrent"},
		"unknown config":   {`"opencode":{},` + strings.TrimSuffix(k8sBlock, "}") + `,"typo":1}`, "invalid controller configuration"},
		"Docker image":     {`"opencode":{}`, "image"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ReadConfig(writeK8sConfig(t, tc.fields))
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("config error = %v, want %q", err, tc.message)
			}
		})
	}
}

func TestInClusterKubernetesRejectsUnsafeLeaseConfig(t *testing.T) {
	for name, tc := range map[string]struct{ uid, options, message string }{
		"missing UID":   {"", "", "requires POD_UID"},
		"malformed UID": {"host-name", "", "valid Pod UUID"},
		"manual holder": {k8sPodUID, `,"holder_identity":"manual"`, "holder_identity requires an explicit kubeconfig"},
		"empty holder":  {k8sPodUID, `,"holder_identity":""`, "holder_identity requires an explicit kubeconfig"},
		"wrong Lease":   {k8sPodUID, `,"lease_name":"multica-sandbox-another-daemon"`, "lease_name must match"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("POD_UID", tc.uid)
			block := strings.TrimSuffix(k8sBlock, "}") + tc.options + "}"
			_, err := ReadConfig(writeK8sConfig(t, `"opencode":{},`+block))
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("lease config error = %v, want %q", err, tc.message)
			}
		})
	}
}

func TestRunKubernetesTakesLeaseBeforeReconcileAndScopesState(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // No Docker or external commands are available.
	t.Setenv("POD_UID", k8sPodUID)
	api := &startupAPI{t: t}
	server := httptest.NewServer(http.HandlerFunc(api.serve))
	defer server.Close()
	c, err := ReadConfig(writeK8sConfig(t, `"opencode":{},`+k8sBlock))
	if err != nil {
		t.Fatal(err)
	}
	c.Server, c.AllowHTTP = server.URL, true
	c.Kubernetes.Kubeconfig = writeFixtureFile(t, "kubeconfig", fmt.Sprintf(`{
		"apiVersion":"v1","kind":"Config",
		"clusters":[{"name":"fixture","cluster":{"server":%q}}],
		"contexts":[{"name":"fixture","context":{"cluster":"fixture"}}],
		"current-context":"fixture"
	}`, server.URL))
	stateDir := t.TempDir()
	token := writeFixtureFile(t, "token", "fixture")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = Run(ctx, c, stateDir, token, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "requires the agent container") {
		t.Fatalf("Kubernetes startup reached unexpected result: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(stateDir, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var scoped identity
	if err := json.Unmarshal(data, &scoped); err != nil || scoped.Engine != "cluster-test" || scoped.Daemon != k8sDaemon {
		t.Fatalf("state identity = %+v, %v", scoped, err)
	}
	api.verify(t)
}

type startupAPI struct {
	t     *testing.T
	mu    sync.Mutex
	steps []string
	lease *v1.Lease
}

func (a *startupAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	const ns = "/namespaces/agent-sandboxes/"
	switch r.URL.Path {
	case "/apis/coordination.k8s.io/v1" + ns + "leases/multica-sandbox-" + k8sDaemon:
		if a.lease == nil {
			w.WriteHeader(http.StatusNotFound)
			a.reply(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
		} else {
			_ = json.NewEncoder(w).Encode(a.lease)
		}
	case "/apis/coordination.k8s.io/v1" + ns + "leases":
		a.acquire(w, r)
	case "/apis/agents.x-k8s.io/v1beta1" + ns + "sandboxes":
		a.steps = append(a.steps, "reconcile sandboxes")
		a.reply(w, `{"apiVersion":"agents.x-k8s.io/v1beta1","kind":"SandboxList","items":[]}`)
	case "/api/v1" + ns + "persistentvolumeclaims":
		a.steps = append(a.steps, "reconcile PVCs")
		a.reply(w, `{"apiVersion":"v1","kind":"PersistentVolumeClaimList","items":[]}`)
	case "/apis/extensions.agents.x-k8s.io/v1beta1" + ns + "sandboxtemplates/multica-agent":
		a.steps = append(a.steps, "preflight")
		a.reply(w, `{"apiVersion":"extensions.agents.x-k8s.io/v1beta1","kind":"SandboxTemplate","metadata":{"name":"multica-agent","uid":"template","resourceVersion":"1"},"spec":{}}`)
	default:
		a.t.Errorf("unexpected API request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (a *startupAPI) acquire(w http.ResponseWriter, r *http.Request) {
	a.steps = append(a.steps, "acquire lease")
	data, err := io.ReadAll(r.Body)
	if err != nil {
		a.t.Error(err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(data, nil, nil)
	lease, ok := obj.(*v1.Lease)
	if err != nil || !ok || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != k8sPodUID || r.Method != http.MethodPost {
		a.t.Errorf("invalid Lease create: %v, %v", lease, err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	lease.APIVersion, lease.Kind, lease.ResourceVersion = "coordination.k8s.io/v1", "Lease", "1"
	a.lease = lease
	_ = json.NewEncoder(w).Encode(a.lease)
}

func (a *startupAPI) reply(w http.ResponseWriter, data string) {
	_, _ = io.WriteString(w, data)
}

func (a *startupAPI) verify(t *testing.T) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if want := []string{"acquire lease", "reconcile sandboxes", "reconcile PVCs", "preflight"}; !reflect.DeepEqual(a.steps, want) {
		t.Fatalf("startup sequence = %v, want %v", a.steps, want)
	}
}

func TestKubernetesAdmissionCap(t *testing.T) {
	w := &k8sWorkloads{config: Config{Kubernetes: &K8sConfig{MaxConcurrent: 1}}}
	policy, err := w.claimPolicy()
	if err != nil {
		t.Fatal(err)
	}
	f := &fleet{claimAdmission: policy, active: map[string]running{}}
	if !f.admitted() {
		t.Fatal("cap refused the first attempt")
	}
	f.active["attempt"] = running{}
	if f.admitted() {
		t.Fatal("cap admitted another attempt")
	}
	delete(f.active, "attempt")
	if !f.admitted() {
		t.Fatal("cap did not reopen after completion")
	}
}
