package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/gently-whitesnow/multica-sandbox/internal/repo"
	"github.com/gorilla/websocket"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes/scheme"
	core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/streaming/pkg/httpstream"
)

const ioLimit = 64 << 10
const helper = "/opt/multica-sandbox/tools/helper/sandbox-helper"

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func remoteExec(config *rest.Config, client core.CoreV1Interface, namespace string) execFunc {
	return func(ctx context.Context, pod string, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
		req := client.RESTClient().Get().Namespace(namespace).Resource("pods").Name(pod).SubResource("exec")
		req.VersionedParams(&v1.PodExecOptions{Container: agentContainer, Command: command,
			Stdin: stdin != nil, Stdout: stdout != nil, Stderr: stderr != nil, TTY: false}, scheme.ParameterCodec)
		url := req.Timeout(0).URL()
		ws, err := remotecommand.NewWebSocketExecutor(config, http.MethodGet, url.String())
		if err != nil {
			return err
		}
		options := remotecommand.StreamOptions{Stdin: stdin, Stdout: stdout, Stderr: stderr, Tty: false}
		err = ws.StreamWithContext(ctx, options)
		if !rejectedUpgrade(err) || ctx.Err() != nil {
			return err
		}
		transport, upgrader, err := spdy.RoundTripperFor(config)
		if err != nil {
			return err
		}
		fallback, err := remotecommand.NewSPDYExecutorRejectRedirects(transport, upgrader, http.MethodPost, url)
		if err != nil {
			return err
		}
		return fallback.StreamWithContext(ctx, options)
	}
}

func rejectedUpgrade(err error) bool {
	var upgrade *httpstream.UpgradeFailureError
	if !errors.As(err, &upgrade) {
		return false
	}
	// A malformed 101 or an unexpected negotiated subprotocol may already
	// have started the command. Require a definite HTTP upgrade rejection.
	var status *apierrors.StatusError
	var code int
	if errors.As(upgrade.Cause, &status) {
		code = int(status.ErrStatus.Code)
	} else if errors.Is(upgrade.Cause, websocket.ErrBadHandshake) {
		text, _ := strings.CutPrefix(upgrade.Cause.Error(), websocket.ErrBadHandshake.Error()+" (")
		if len(text) >= 4 && text[3] == ' ' {
			code, _ = strconv.Atoi(text[:3])
		}
	}
	switch code {
	case http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusUpgradeRequired, http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

func execInput(args []string, env map[string]string) ([]string, []byte, error) {
	if len(args) == 0 || args[0] == "" {
		return nil, nil, fmt.Errorf("attempt command required")
	}
	for name, value := range env {
		if !envName.MatchString(name) || strings.HasPrefix(name, "DOCKER_") || strings.ContainsRune(value, 0) {
			return nil, nil, fmt.Errorf("invalid agent environment")
		}
	}
	// Match the adapter's global config and use writable paths from the Pod
	// template. The adapter explicitly sets its retained session database.
	vars := map[string]string{
		"XDG_CONFIG_HOME": "/workspace/config", "XDG_CACHE_HOME": "/workspace/.cache",
		"XDG_DATA_HOME": "/workspace/data", "XDG_STATE_HOME": "/workspace/state",
		"OPENCODE_DISABLE_AUTOUPDATE": "true", "OPENCODE_DISABLE_MODELS_FETCH": "true",
		"OPENCODE_DISABLE_DEFAULT_PLUGINS": "true", "OPENCODE_DISABLE_LSP_DOWNLOAD": "true",
	}
	for name, value := range env {
		vars[name] = value
	}
	line, err := json.Marshal(map[string]map[string]string{"env": vars})
	if err != nil || len(line)+1 > ioLimit {
		return nil, nil, fmt.Errorf("agent environment exceeds 64 KiB")
	}
	return append([]string{helper, "exec-env", "--workdir", repo.WorkDir, "--"}, args...), append(line, '\n'), nil
}

func (r *run) call(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	leader := r.backend.leader
	if err := leader.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(leader, cancel)
	defer stop()
	pod, err := r.ownedPod(ctx)
	if err != nil {
		return err
	}
	if pod.DeletionTimestamp != nil {
		return fmt.Errorf("Sandbox Pod is terminating")
	}
	if err := leader.Err(); err != nil {
		return err
	}
	return r.backend.exec(ctx, pod.Name, args, stdin, stdout, stderr)
}

func (r *run) Execute(ctx context.Context, args []string) error {
	_, err := r.Capture(ctx, args, nil)
	return err
}

func (r *run) Capture(ctx context.Context, args []string, env map[string]string) ([]byte, error) {
	command, header, err := execInput(args, env)
	if err != nil {
		return nil, err
	}
	var out cappedOutput
	err = r.call(ctx, command, bytes.NewReader(header), &out, nil)
	if err != nil {
		err = r.execFailure(ctx, fmt.Errorf("attempt command failed"), true)
	}
	return out.bytes(), err
}

type cappedOutput struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (w *cappedOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if room := ioLimit - w.buffer.Len(); room > 0 {
		w.buffer.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (w *cappedOutput) bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Clone(w.buffer.Bytes())
}
