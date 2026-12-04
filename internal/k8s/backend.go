package k8s

import (
	"context"
	"io"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Config contains trusted deployment settings for one controller identity.
type Config struct {
	Namespace, Template, Owner string
	StorageClass               string
	WorkdirSize                resource.Quantity
	StartupTimeout             time.Duration
	AttemptTimeout             time.Duration
}

type Backend struct {
	config Config
	core   core.CoreV1Interface
	crds   dynamic.Interface
	exec   execFunc
	leader context.Context
	now    func() time.Time
	poll   time.Duration
}

type execFunc func(ctx context.Context, pod string, command []string, stdin io.Reader, stdout, stderr io.Writer) error

var templates = schema.GroupVersionResource{Group: "extensions.agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxtemplates"}
var sandboxes = schema.GroupVersionResource{Group: "agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxes"}

const apiRequestTimeout = 30 * time.Second

const sandboxAPI = "agents.x-k8s.io/v1beta1"
const prefix = "multica-sandbox.whitesnow.tech/"
const ownerLabel = prefix + "owner"
const attemptLabel = prefix + "attempt"
const sessionLabel = prefix + "session"
const generationLabel = prefix + "generation"
const agentContainer = "agent"

func RESTConfig(kubeconfig string) (*rest.Config, error) {
	if kubeconfig != "" {
		rules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: kubeconfig}
		cfg, err := rules.Load()
		if err != nil {
			return nil, err
		}
		return clientcmd.NewNonInteractiveClientConfig(*cfg, cfg.CurrentContext, &clientcmd.ConfigOverrides{}, rules).ClientConfig()
	}
	return rest.InClusterConfig()
}

func New(ctx context.Context, cfg Config, config *rest.Config) (*Backend, error) {
	apiConfig := apiClientConfig(config, apiRequestTimeout)
	client, err := core.NewForConfig(apiConfig)
	if err != nil {
		return nil, err
	}
	crds, err := dynamic.NewForConfig(apiConfig)
	if err != nil {
		return nil, err
	}
	return &Backend{config: cfg, core: client, crds: crds, exec: remoteExec(streamClientConfig(config), client, cfg.Namespace),
		leader: ctx, now: time.Now, poll: time.Second}, nil
}

func apiClientConfig(config *rest.Config, timeout time.Duration) *rest.Config {
	client := rest.CopyConfig(config)
	client.Timeout = timeout
	client.QPS, client.Burst = 20, 40
	// Let each API client build its own limiter from QPS and Burst.
	client.RateLimiter = nil
	return client
}

func streamClientConfig(config *rest.Config) *rest.Config {
	stream := rest.CopyConfig(config)
	stream.Timeout = 0
	return stream
}

func (b *Backend) sandboxAPI() dynamic.ResourceInterface {
	return b.crds.Resource(sandboxes).Namespace(b.config.Namespace)
}
