package k8s

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/remotecommand"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/streaming/pkg/httpstream"
)

func TestKubernetesClientConfigs(t *testing.T) {
	config := &rest.Config{Timeout: time.Second, RateLimiter: flowcontrol.NewFakeNeverRateLimiter()}
	for _, tc := range []struct {
		name    string
		client  *rest.Config
		timeout time.Duration
	}{
		{"core and dynamic", apiClientConfig(config, apiRequestTimeout), 30 * time.Second},
		{"lease", apiClientConfig(config, leaseRequestTimeout), 15 * time.Second},
	} {
		if tc.client.Timeout != tc.timeout || tc.client.QPS != 20 || tc.client.Burst != 40 || tc.client.RateLimiter != nil {
			t.Errorf("%s HTTP timeout=%s, QPS=%g, burst=%d, inherited limiter=%t",
				tc.name, tc.client.Timeout, tc.client.QPS, tc.client.Burst, tc.client.RateLimiter != nil)
		}
	}
	stream := streamClientConfig(config)
	if stream.Timeout != 0 || config.Timeout != time.Second || config.RateLimiter == nil {
		t.Fatalf("exec timeout=%s, input timeout=%s, input limiter present=%t",
			stream.Timeout, config.Timeout, config.RateLimiter != nil)
	}
}

func TestPodExecWebSocketWireFormat(t *testing.T) {
	var posted atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posted.Add(1)
			http.Error(w, "unexpected retry", http.StatusBadRequest)
			return
		}
		verifyExecRequest(t, r)
		upgrader := websocket.Upgrader{Subprotocols: []string{remotecommand.StreamProtocolV5Name}}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		checkWebSocketStreams(t, conn)
	}))
	defer server.Close()
	exec := testRemote(t, server.URL)
	args, header, err := execInput([]string{"opencode", "acp"}, map[string]string{"TOKEN": "private-fixture"})
	checkOK(t, err)
	var out, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = exec(ctx, "attempt", args, io.MultiReader(bytes.NewReader(header), strings.NewReader("ACP\x00")), &out, &stderr)
	if err == nil || posted.Load() != 0 || out.String() != "stdout" || stderr.String() != "stderr" {
		t.Fatalf("exec output %q/%q, error=%v, retries=%d", &out, &stderr, err, posted.Load())
	}
}

func testRemote(t *testing.T, url string) execFunc {
	t.Helper()
	config := &rest.Config{Host: url, Timeout: time.Nanosecond}
	backend, err := New(t.Context(), Config{Namespace: "agent-sandboxes"}, config)
	return must(t, backend, err).exec
}

func verifyExecRequest(t *testing.T, r *http.Request) {
	t.Helper()
	q := r.URL.Query()
	want := []string{helper, "exec-env", "--workdir", "/workspace/work", "--", "opencode", "acp"}
	if r.URL.Path != "/api/v1/namespaces/agent-sandboxes/pods/attempt/exec" || q.Get("container") != agentContainer ||
		q.Get("tty") == "true" || q.Has("timeout") || !reflect.DeepEqual(q["command"], want) || strings.Contains(r.URL.String(), "private-fixture") {
		t.Errorf("unexpected exec request: %s", r.URL)
	}
}

func checkWebSocketStreams(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	var input bytes.Buffer
	for {
		_, frame, err := conn.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		if bytes.Equal(frame, []byte{remotecommand.StreamClose, remotecommand.StreamStdIn}) {
			break
		}
		if len(frame) == 0 || frame[0] != remotecommand.StreamStdIn {
			t.Errorf("unexpected stdin frame %v", frame)
			return
		}
		input.Write(frame[1:])
	}
	header, data, ok := bytes.Cut(input.Bytes(), []byte{'\n'})
	if !ok || string(data) != "ACP\x00" || decodeEnv(t, header)["TOKEN"] != "private-fixture" {
		t.Error("incorrect stdin framing or EOF")
	}
	for channel, message := range map[byte]string{remotecommand.StreamStdOut: "stdout", remotecommand.StreamStdErr: "stderr"} {
		if err := conn.WriteMessage(websocket.BinaryMessage, append([]byte{channel}, message...)); err != nil {
			t.Error(err)
			return
		}
	}
	status := `{"status":"Failure","reason":"NonZeroExitCode","details":{"causes":[{"reason":"ExitCode","message":"42"}]}}`
	_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte{remotecommand.StreamErr}, status...))
	_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
}

func TestPodExecFallsBackOnlyOnRejectedUpgrade(t *testing.T) {
	var get, post atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("timeout") {
			t.Errorf("%s exec upgrade URL includes a timeout: %s", r.Method, r.URL)
		}
		switch r.Method {
		case http.MethodGet:
			get.Add(1)
			http.Error(w, "websocket unavailable", http.StatusMethodNotAllowed)
		case http.MethodPost:
			post.Add(1)
			http.Error(w, "fixture stops at SPDY handshake", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	exec := testRemote(t, server.URL)
	_ = exec(t.Context(), "attempt", []string{"true"}, nil, io.Discard, nil)
	if get.Load() != 1 || post.Load() != 1 {
		t.Fatalf("WebSocket requests=%d, SPDY requests=%d", get.Load(), post.Load())
	}
	for _, err := range []error{context.Canceled, io.EOF, fmt.Errorf("command already started"),
		&httpstream.UpgradeFailureError{Cause: fmt.Errorf("protocol selected after upgrade")},
		&httpstream.UpgradeFailureError{Cause: fmt.Errorf("%w (101 Switching Protocols)", websocket.ErrBadHandshake)}} {
		if rejectedUpgrade(err) {
			t.Errorf("would repeat an uncertain exec: %v", err)
		}
	}
	if !rejectedUpgrade(&httpstream.UpgradeFailureError{Cause: apierrors.NewBadRequest("upgrade rejected")}) {
		t.Error("API status during upgrade was not recognized")
	}
}
