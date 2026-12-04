package k8s

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gently-whitesnow/multica-sandbox/internal/repo"
)

func TestWriteUsesAllowlistAndStdin(t *testing.T) {
	f := newFixture(t)
	r := episodicRun(t, f)
	var calls int
	const data = "private contents"
	f.exec = func(_ context.Context, _ string, cmd []string, stdin io.Reader, _, _ io.Writer) error {
		calls++
		if strings.Contains(strings.Join(cmd, " "), data) || cmd[2] != atomicFile {
			t.Fatal("projection contents reached command arguments or skipped atomic writer")
		}
		got, err := io.ReadAll(stdin)
		if err != nil || string(got) != data {
			t.Fatalf("stdin = %q, %v", got, err)
		}
		return nil
	}
	for _, name := range []string{"/workspace/opencode.json", "/workspace/AGENTS.md", repo.CAPath, repo.GitConfigPath, repo.WorkDir + "/.multica/project/resources.json"} {
		checkOK(t, r.Write(t.Context(), name, []byte(data)))
	}
	if r.Write(t.Context(), "/workspace/../AGENTS.md", nil) == nil ||
		r.Write(t.Context(), "/workspace/AGENTS.md", make([]byte, ioLimit+1)) == nil || calls != 5 {
		t.Fatal("invalid file projection reached exec")
	}
}

func TestWriteTreeValidatesBeforeStreamingTar(t *testing.T) {
	f := newFixture(t)
	r := episodicRun(t, f)
	const root = "/workspace/config/opencode/skills"
	calls := 0
	f.exec = func(_ context.Context, _ string, cmd []string, stdin io.Reader, _, _ io.Writer) error {
		calls++
		if cmd[2] != extractTree || cmd[len(cmd)-1] != root {
			t.Fatalf("invalid tree projection command %q", cmd)
		}
		got := readTar(t, stdin)
		if !reflect.DeepEqual(got, map[string]string{"demo/": "", "demo/SKILL.md": "skill"}) {
			t.Fatalf("projection tar = %v", got)
		}
		return nil
	}
	checkOK(t, r.WriteTree(t.Context(), root, map[string][]byte{"demo/SKILL.md": []byte("skill")}))
	for _, name := range []string{"", ".", "../escape", "/absolute", "dir/../file", "a\\b", "a\x00b"} {
		if err := r.WriteTree(t.Context(), root, map[string][]byte{name: nil}); err == nil {
			t.Fatalf("accepted tree path %q", name)
		}
	}
	if r.WriteTree(t.Context(), "/workspace", nil) == nil ||
		r.WriteTree(t.Context(), root, map[string][]byte{"file": nil, "file/child": nil}) == nil ||
		r.WriteTree(t.Context(), root, map[string][]byte{"large": make([]byte, (16<<20)+1)}) == nil || calls != 1 {
		t.Fatal("invalid tree projection reached exec")
	}
}

func readTar(t *testing.T, stdin io.Reader) map[string]string {
	t.Helper()
	got := map[string]string{}
	reader := tar.NewReader(stdin)
	for {
		file, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return got
		}
		checkOK(t, err)
		data, err := io.ReadAll(reader)
		got[file.Name] = string(must(t, data, err))
	}
}

func TestProjectionShellRejectsSymlinksAndOccupiedTree(t *testing.T) {
	dir := t.TempDir()
	// Resolve the Darwin temp-directory symlink before testing our fixture.
	actual, err := filepath.EvalSymlinks(dir)
	dir = must(t, actual, err)
	realDir, linkDir := filepath.Join(dir, "real"), filepath.Join(dir, "link")
	checkOK(t, os.Mkdir(realDir, 0700))
	checkOK(t, os.Symlink(realDir, linkDir))
	checkOK(t, os.Symlink(filepath.Join(dir, "outside"), filepath.Join(realDir, "file")))
	if shellProjection(t, atomicFile, linkDir, "file") == nil ||
		shellProjection(t, atomicFile, realDir, "file") == nil ||
		shellProjection(t, extractTree, realDir) == nil {
		t.Fatal("projection followed a symlink or extracted to an occupied root")
	}
	if _, err := os.Stat(filepath.Join(dir, "outside")); !os.IsNotExist(err) {
		t.Fatal("projection wrote outside its root")
	}
}

func shellProjection(t *testing.T, script string, args ...string) error {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/bin/sh", append([]string{"-c", script, "projection"}, args...)...)
	cmd.Stdin = strings.NewReader("fixture contents")
	return cmd.Run()
}

func TestBackendContainsNoRuntimeNames(t *testing.T) {
	forbidden := []string{"sys" + "box", "ka" + "ta"}
	err := filepath.WalkDir(".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		for _, word := range forbidden {
			if strings.Contains(strings.ToLower(string(data)), word) {
				t.Errorf("%s contains a platform runtime name", name)
			}
		}
		return nil
	})
	checkOK(t, err)
}
