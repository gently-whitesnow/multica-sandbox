package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestInstallTools(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	dest := "tools"
	helper, cli := filepath.Join(root, "helper-source"), filepath.Join(root, "cli-source")
	writeBinary(t, helper, "helper v1")
	writeBinary(t, cli, "cli v1")

	if err := installTools(dest, helper, cli); err != nil {
		t.Fatal(err)
	}
	helperTarget := filepath.Join(dest, "helper", "sandbox-helper")
	cliTarget := filepath.Join(dest, "bin", "multica")
	checkInstalledBinary(t, helperTarget, "helper v1")
	checkInstalledBinary(t, cliTarget, "cli v1")

	oldHelper, err := os.Open(helperTarget)
	if err != nil {
		t.Fatal(err)
	}
	defer oldHelper.Close()
	writeBinary(t, helper, "helper v2")
	writeBinary(t, cli, "cli v2")
	for range 2 {
		if err := installTools(filepath.Join(root, dest), helper, cli); err != nil {
			t.Fatal(err)
		}
		checkInstalledBinary(t, helperTarget, "helper v2")
		checkInstalledBinary(t, cliTarget, "cli v2")
	}
	if data, err := io.ReadAll(oldHelper); err != nil || string(data) != "helper v1" {
		t.Fatalf("previous file descriptor read %q, %v", data, err)
	}
}

func TestInstallToolsRequiresBothSources(t *testing.T) {
	root := t.TempDir()
	source, missing := filepath.Join(root, "source"), filepath.Join(root, "missing")
	writeBinary(t, source, "available")
	for _, pair := range [][2]string{{source, missing}, {missing, source}} {
		dest := filepath.Join(root, "tools")
		if err := installTools(dest, pair[0], pair[1]); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing source: %v", err)
		}
		if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination changed with a missing source: %v", err)
		}
	}
}

func TestInstallToolsRejectsInvalidDestination(t *testing.T) {
	for _, dest := range []string{"", "relative/../tools", "bad\x00path"} {
		if err := installTools(dest, "", ""); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Errorf("destination %q was not rejected: %v", dest, err)
		}
	}
}

func TestInstallRejectsSymlinkedDirectories(t *testing.T) {
	for _, name := range []string{"helper", "bin"} {
		t.Run(name, func(t *testing.T) {
			dest, external := t.TempDir(), t.TempDir()
			link := filepath.Join(dest, name)
			if err := os.Symlink(external, link); err != nil {
				t.Fatal(err)
			}
			assertInstallRejectsDirectory(t, dest, name)
			entries, err := os.ReadDir(external)
			if err != nil || len(entries) != 0 {
				t.Fatalf("install changed the external directory: %v, %v", entries, err)
			}
		})
	}
}

func TestInstallRejectsInRootSymlinkAndFile(t *testing.T) {
	dest := t.TempDir()
	if err := os.Mkdir(filepath.Join(dest, "other"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", filepath.Join(dest, "helper")); err != nil {
		t.Fatal(err)
	}
	assertInstallRejectsDirectory(t, dest, "helper")

	if err := os.Remove(filepath.Join(dest, "helper")); err != nil {
		t.Fatal(err)
	}
	writeBinary(t, filepath.Join(dest, "bin"), "not a directory")
	assertInstallRejectsDirectory(t, dest, "bin")
}

func assertInstallRejectsDirectory(t *testing.T, dest, name string) {
	t.Helper()
	source := filepath.Join(t.TempDir(), "source")
	writeBinary(t, source, "payload")
	want := "install requires a real directory at " + name
	if err := installTools(dest, source, source); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("install accepted a non-directory at %s: %v", name, err)
	}
}

func TestInstallBinaryKeepsTargetOnReadFailure(t *testing.T) {
	dest := t.TempDir()
	target := filepath.Join(dest, "bin", "multica")
	if err := os.Mkdir(filepath.Dir(target), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("previous"), 0555); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	readErr := errors.New("source read failed")
	if err := installBinary(root, iotest.ErrReader(readErr), "bin/multica"); !errors.Is(err, readErr) {
		t.Fatalf("install returned %v", err)
	}
	checkInstalledBinary(t, target, "previous")
	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary files after failure: %v, %v", entries, err)
	}
}

func writeBinary(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func checkInstalledBinary(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("%s contains %q, %v", path, data, err)
	}
	for name, mode := range map[string]os.FileMode{path: 0555, filepath.Dir(path): os.ModeDir | 0755} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != mode {
			t.Errorf("%s has mode %v, want %v", name, info.Mode(), mode)
		}
	}
}
