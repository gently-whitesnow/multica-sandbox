//go:build linux || darwin

package instance

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

var ErrInUse = errors.New("controller identity already in use")

// Lock requires all processes for one daemon identity to share a trusted lock path.
func Lock(path string) (func(), error) {
	return lock(path, syscall.LOCK_EX)
}

// LockShared acquires a non-blocking shared flock, allowing concurrent readers while
// excluding Lock holders.
func LockShared(path string) (func(), error) {
	return lock(path, syscall.LOCK_SH)
}

func lock(path string, how int) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open controller lock: %w", err)
	}
	if err = syscall.Flock(int(file.Fd()), how|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrInUse
		}
		return nil, fmt.Errorf("lock controller identity: %w", err)
	}
	return func() { file.Close() }, nil
}
