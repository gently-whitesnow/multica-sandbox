// Package projection defines the adapter-owned file and tree contract.
package projection

import (
	"archive/tar"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/gently-whitesnow/multica-sandbox/internal/repo"
)

var projectionPaths = map[string]bool{"/workspace/opencode.json": true, "/workspace/AGENTS.md": true, repo.CAPath: true, repo.GitConfigPath: true,
	repo.WorkDir + "/.multica/project/resources.json": true}

func FileAllowed(path string) bool { return projectionPaths[path] }

func TreeAllowed(root string) bool { return root == "/workspace/config/opencode/skills" }

func WriteTar(w io.Writer, files map[string][]byte, limit int) error {
	names := slices.Sorted(maps.Keys(files))
	tw, dirs, total, now := tar.NewWriter(w), map[string]bool{}, 0, time.Now()
	for _, name := range names {
		if name == "" || name == "." || path.Clean(name) != name || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") || strings.ContainsAny(name, "\\\x00") {
			return fmt.Errorf("invalid projection tree path")
		}
		if total += len(files[name]); total > limit {
			return fmt.Errorf("projection tree exceeds limit")
		}
		var parents []string
		for dir := path.Dir(name); dir != "." && !dirs[dir]; dir = path.Dir(dir) {
			if _, file := files[dir]; file {
				return fmt.Errorf("projection tree file is also a directory")
			}
			parents = append(parents, dir)
		}
		for i := len(parents) - 1; i >= 0; i-- {
			dirs[parents[i]] = true
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: parents[i] + "/", Mode: 0755, ModTime: now}); err != nil {
				return err
			}
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0644, Size: int64(len(files[name])), ModTime: now}); err != nil {
			return err
		}
		if _, err := tw.Write(files[name]); err != nil {
			return err
		}
	}
	return tw.Close()
}
