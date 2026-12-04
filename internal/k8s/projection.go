package k8s

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"

	"github.com/gently-whitesnow/multica-sandbox/internal/projection"
)

// Enter each component separately and reject symlinks, including on an existing
// workdir from an earlier attempt. Operate relative to the checked directory.
const projectedDirectory = `set -eu
cd /
dir=${1#/}
while [ -n "$dir" ]; do
  part=${dir%%/*}
  if [ "$part" = "$dir" ]; then dir=; else dir=${dir#*/}; fi
  test ! -L "$part"
  if [ ! -d "$part" ]; then mkdir -- "$part"; fi
  cd -- "$part"
done
test "$(pwd -P)" = "$1"
`

const atomicFile = projectedDirectory + `test ! -L "$2"
tmp=$(mktemp .projection.XXXXXXXX)
trap 'rm -f -- "$tmp"' EXIT
cat > "$tmp"
mv -fT -- "$tmp" "$2"
`

func (r *run) Write(ctx context.Context, name string, data []byte) error {
	if !projection.FileAllowed(name) || len(data) > ioLimit {
		return fmt.Errorf("invalid projection")
	}
	return r.project(ctx, atomicFile, bytes.NewReader(data), path.Dir(name), path.Base(name))
}

const extractTree = projectedDirectory + `entries=$(ls -A)
test -z "$entries"
umask 022
tar -x -f -
`

func (r *run) WriteTree(ctx context.Context, root string, files map[string][]byte) error {
	if !projection.TreeAllowed(root) {
		return fmt.Errorf("invalid projection tree")
	}
	var archive bytes.Buffer
	if err := projection.WriteTar(&archive, files, 16<<20); err != nil {
		return err
	}
	return r.project(ctx, extractTree, &archive, root)
}

func (r *run) project(ctx context.Context, script string, stdin io.Reader, args ...string) error {
	command := append([]string{"/bin/sh", "-c", script, "projection"}, args...)
	if err := r.call(ctx, command, stdin, nil, nil); err != nil {
		return fmt.Errorf("attempt projection failed")
	}
	return nil
}
