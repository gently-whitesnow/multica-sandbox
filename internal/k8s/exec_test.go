package k8s

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/execution"
)

func episodicRun(t *testing.T, f *fixture) *run {
	t.Helper()
	started, err := f.Start(t.Context(), "attempt", execution.Workdir{})
	return must(t, started, err).(*run)
}

func TestStreamSendsEnvThenACPWithEOFAndSeparateStderr(t *testing.T) {
	f := newFixture(t)
	r := episodicRun(t, f)
	var stderr bytes.Buffer
	secret := "fixture-secret\n\x1b"
	payload := []byte("ACP input\x00\xfe\n")
	f.exec = func(_ context.Context, pod string, command []string, stdin io.Reader, stdout, errout io.Writer) error {
		if command[0] != helper {
			return errors.New("memory unavailable")
		}
		if pod != r.name || !reflect.DeepEqual(command, []string{helper, "exec-env", "--workdir", "/workspace/work", "--", "opencode", "acp"}) {
			t.Errorf("exec target = %s %q", pod, command)
		}
		reader := bufio.NewReader(stdin)
		line, err := reader.ReadBytes('\n')
		if err != nil || decodeEnv(t, line)["TASK_TOKEN"] != secret {
			t.Error("missing stdin environment header")
		}
		got := make([]byte, len(payload))
		_, err = io.ReadFull(reader, got)
		if err != nil || !bytes.Equal(got, payload) {
			t.Errorf("ACP stdin = %q, err=%v", got, err)
		}
		_, _ = io.WriteString(errout, "native stderr")
		_, _ = io.WriteString(stdout, "native stdout")
		if tail, err := io.ReadAll(reader); err != nil || len(tail) != 0 {
			t.Errorf("expected stdin EOF, got %q, %v", tail, err)
		}
		return nil
	}
	// The callback exchanges ACP bytes and returns, which must signal stdin EOF.
	err := r.StreamStderr(t.Context(), []string{"opencode", "acp"}, map[string]string{"TASK_TOKEN": secret}, &stderr,
		func(stdin io.Writer, stdout io.Reader) error {
			if _, err := stdin.Write(payload); err != nil {
				return err
			}
			out := make([]byte, len("native stdout"))
			_, err := io.ReadFull(stdout, out)
			if string(out) != "native stdout" {
				t.Errorf("stdout mixed with stderr: %q", out)
			}
			return err
		})
	checkOK(t, err)
	if stderr.String() != "native stderr" {
		t.Fatalf("stderr mixed with stdout: %q", &stderr)
	}
}

func decodeEnv(t *testing.T, line []byte) map[string]string {
	t.Helper()
	var header struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(line, &header); err != nil {
		t.Errorf("invalid stdin environment header: %v", err)
	}
	return header.Env
}

func TestCaptureCapsStdoutAndRejectsInvalidEnv(t *testing.T) {
	f := newFixture(t)
	r := episodicRun(t, f)
	execs := 0
	f.exec = func(_ context.Context, _ string, _ []string, stdin io.Reader, stdout, stderr io.Writer) error {
		execs++
		if stdin == nil || stderr != nil {
			t.Fatal("capture must send header and discard stderr")
		}
		_, err := io.Copy(stdout, iotest.OneByteReader(strings.NewReader(strings.Repeat("x", ioLimit+7))))
		return err
	}
	output, err := r.Capture(t.Context(), []string{"whoami"}, nil)
	if len(must(t, output, err)) != ioLimit {
		t.Fatalf("captured %d bytes", len(output))
	}
	for name, value := range map[string]string{"DOCKER_HOST": "forbidden", "BAD=KEY": "invalid",
		"WITH_NUL": "\x00", "TOO_LARGE": strings.Repeat("x", ioLimit)} {
		if _, err := r.Capture(t.Context(), []string{"echo"}, map[string]string{name: value}); err == nil {
			t.Fatalf("accepted invalid %s", name)
		}
	}
	if execs != 1 {
		t.Fatalf("invalid input reached exec %d times", execs-1)
	}
}

func TestStreamAllowsProtocolCancelForTenSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t)
		r := episodicRun(t, f)
		task, cancel := context.WithCancel(t.Context())
		defer cancel()
		connected := make(chan struct{})
		canceled := make(chan time.Time, 1)
		f.exec = func(transport context.Context, _ string, cmd []string, stdin io.Reader, _, _ io.Writer) error {
			if cmd[0] != helper {
				return errors.New("memory unavailable")
			}
			close(connected)
			reader := bufio.NewReader(stdin)
			_, _ = reader.ReadBytes('\n')
			body, err := io.ReadAll(reader)
			if err != nil || string(body) != "session/cancel" {
				t.Errorf("protocol cancel = %q, %v", body, err)
			}
			<-transport.Done()
			canceled <- time.Now()
			return transport.Err()
		}
		result := make(chan error, 1)
		go func() {
			result <- r.Stream(task, []string{"opencode", "acp"}, nil, func(stdin io.Writer, _ io.Reader) error {
				<-task.Done()
				_, err := io.WriteString(stdin, "session/cancel")
				return err
			})
		}()
		<-connected
		now := time.Now()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("task cancellation returned %v", err)
		}
		if elapsed := (<-canceled).Sub(now); elapsed != 10*time.Second {
			t.Fatalf("exec canceled after %s", elapsed)
		}
	})
}

func TestLeaderLossStopsActiveAndRejectsNewExec(t *testing.T) {
	for _, streaming := range []bool{true, false} {
		name := "direct"
		if streaming {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { verifyLeaderExecCancellation(t, streaming) })
		})
	}
}

func verifyLeaderExecCancellation(t *testing.T, streaming bool) {
	t.Helper()
	f := newFixture(t)
	leader, loseLease := context.WithCancel(t.Context())
	defer loseLease()
	f.leader = leader
	r := episodicRun(t, f)
	connected, stopped := make(chan struct{}), make(chan time.Time, 1)
	f.exec = func(ctx context.Context, _ string, _ []string, _ io.Reader, _, _ io.Writer) error {
		close(connected)
		<-ctx.Done()
		stopped <- time.Now()
		return ctx.Err()
	}
	result := make(chan error, 1)
	go func() {
		ctx := context.Background()
		if streaming {
			result <- r.Stream(ctx, []string{"opencode", "acp"}, nil, func(_ io.Writer, stdout io.Reader) error {
				_, err := io.Copy(io.Discard, stdout)
				return err
			})
		} else {
			result <- r.call(ctx, []string{"true"}, nil, nil, nil)
		}
	}()
	<-connected
	now := time.Now()
	loseLease()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("Lease cancellation returned %v", err)
	}
	if elapsed := (<-stopped).Sub(now); elapsed != 0 {
		t.Fatalf("Lease cancellation delayed exec shutdown by %s", elapsed)
	}
	f.coreFake.ClearActions()
	if err := r.call(context.Background(), []string{"opencode", "export"}, nil, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("exec after Lease loss returned %v", err)
	}
	if actions := f.coreFake.Actions(); len(actions) != 0 {
		t.Fatalf("exec after Lease loss reached Kubernetes: %v", actions)
	}
}

func TestStreamCallbackErrorIsPreserved(t *testing.T) {
	want := errors.New("ACP failed")
	err, failed := stream(t.Context(), t.Context(), exitGrace, nil, func(io.Writer, io.Reader) error { return want },
		func(_ context.Context, stdin io.Reader, _ io.Writer) error {
			_, err := io.Copy(io.Discard, stdin)
			return err
		})
	if err != want || !failed {
		t.Fatalf("stream returned %v, failed=%v", err, failed)
	}
}
