package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExecEnvReadsOneByteAtATime(t *testing.T) {
	for _, header := range []string{"{}", `{"env":{}}`, "{}" + strings.Repeat(" ", execEnvLimit-2)} {
		r := strings.NewReader(header + "\n\x00first ACP bytes")
		stdin := oneByteInput{t, r}
		env, err := readExecEnv(stdin)
		if err != nil || len(env) != 0 {
			t.Fatalf("empty header: %v, %v", env, err)
		}
		if data, err := io.ReadAll(r); err != nil || string(data) != "\x00first ACP bytes" {
			t.Fatalf("remaining stdin %q, %v", data, err)
		}
	}
}

type oneByteInput struct {
	t *testing.T
	r io.Reader
}

func (r oneByteInput) Read(p []byte) (int, error) {
	r.t.Helper()
	if len(p) != 1 {
		r.t.Fatalf("requested %d bytes from stdin", len(p))
	}
	return r.r.Read(p)
}

func TestExecEnvReplacesProcessAndPreservesStreams(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink("/bin/sh", filepath.Join(dir, "agent")); err != nil {
		t.Fatal(err)
	}
	header, err := json.Marshal(map[string]any{"env": map[string]string{"PATH": dir, "TOKEN": "new\nvalue", "_EXTRA_1": "added"}})
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{0, 255, '\n', 1, 42}, 16000)
	input := io.MultiReader(bytes.NewReader(header), strings.NewReader("\n"), bytes.NewReader(payload))
	command := helperProcess(t, input, "--workdir", dir, "--", "agent", "-c",
		`printf '%s\n' "$$" "$(pwd -P)" "$TOKEN" "$_EXTRA_1" "$PATH" "$HOME" "$DOCKER_HOST"; printf 'stderr only\n' >&2; /bin/cat; printf 'EOF\n'`)
	command.Env = append(command.Env, "PATH=/usr/bin:/bin", "HOME=/container-home", "TOKEN=previous", "DOCKER_HOST=unix:///run/docker/docker.sock")
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("exec-env: %v, stderr %q", err, stderr.Bytes())
	}
	prefix := fmt.Sprintf("%d\n%s\nnew\nvalue\nadded\n%s\n/container-home\nunix:///run/docker/docker.sock\n", command.Process.Pid, dir, dir)
	want := append(append([]byte(prefix), payload...), "EOF\n"...)
	if !bytes.Equal(stdout.Bytes(), want) {
		t.Fatalf("stdout has %d bytes, want %d, first difference at byte %d", stdout.Len(), len(want), firstDifference(stdout.Bytes(), want))
	}
	if stderr.String() != "stderr only\n" {
		t.Errorf("stderr %q", stderr.String())
	}
}

func firstDifference(got, want []byte) int {
	for i := range min(len(got), len(want)) {
		if got[i] != want[i] {
			return i
		}
	}
	return min(len(got), len(want))
}

func TestExecEnvRejectsUnsafeHeadersWithoutLeaking(t *testing.T) {
	const secret = "sensitive-test-value"
	cases := map[string]struct{ input, message string }{
		"DOCKER_HOST":       {`{"env":{"DOCKER_HOST":"` + secret + `"}}` + "\n", "invalid environment variable"},
		"DOCKER_TLS_VERIFY": {`{"env":{"DOCKER_TLS_VERIFY":"` + secret + `"}}` + "\n", "invalid environment variable"},
		"NUL value":         {`{"env":{"KEY":"` + secret + `\u0000"}}` + "\n", "invalid environment variable"},
		"invalid name":      {`{"env":{"9-KEY":"` + secret + `"}}` + "\n", "invalid environment variable"},
		"null value":        {`{"env":{"KEY":null,"TOKEN":"` + secret + `"}}` + "\n", "invalid environment variable"},
		"non-string value":  {`{"env":{"KEY":["` + secret + `"]}}` + "\n", "invalid JSON header"},
		"oversized":         {`{"env":{"KEY":"` + secret + strings.Repeat("x", execEnvLimit) + `"}}` + "\n", "header exceeds 64 KiB"},
		"unterminated":      {`{"env":{"KEY":"` + secret + `"}}`, "incomplete header"},
		"unknown field":     {`{"` + secret + `":true}` + "\n", "invalid JSON header"},
		"trailing data":     {`{} "` + secret + `"` + "\n", "invalid JSON header"},
		"null header":       {"null\n", "invalid JSON header"},
		"null env":          {`{"env":null}` + "\n", "invalid JSON header"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assertExecEnvFailure(t, tc.input, tc.message, "--", "/bin/echo", "unexpected execution")
		})
	}
}

func TestExecEnvRejectsInvalidWorkdirAndCommand(t *testing.T) {
	assertExecEnvFailure(t, "{}\n", "cannot change working directory", "--workdir", filepath.Join(t.TempDir(), "missing"), "--", "/bin/echo")
	assertExecEnvFailure(t, "{}\n", "cannot find command", "--", filepath.Join(t.TempDir(), "missing"))
}

func assertExecEnvFailure(t *testing.T, input, message string, args ...string) {
	t.Helper()
	cmd := helperProcess(t, strings.NewReader(input), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 1 || len(out) != 0 || stderr.String() != "exec-env: "+message+"\n" {
		t.Fatalf("got error %v, stdout length %d, stderr length %d; want only the safe %q diagnostic", err, len(out), stderr.Len(), message)
	}
}

func helperProcess(t *testing.T, stdin io.Reader, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestSandboxHelperProcess$", "--", "exec-env"}, args...)...)
	cmd.Env = append(os.Environ(), "SANDBOX_HELPER_TEST_PROCESS=1")
	cmd.Stdin = stdin
	return cmd
}

func TestSandboxHelperProcess(t *testing.T) {
	if os.Getenv("SANDBOX_HELPER_TEST_PROCESS") == "1" {
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
	}
}
