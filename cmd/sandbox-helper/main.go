// Command sandbox-helper is the controller-owned static helper image-mounted into
// attempts (ADR 0015) or installed by the tools publisher (ADR 0002).
package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"time"
)

// attemptUser owns workdir volumes; it matches the attempt --user.
const attemptUser = 65532

func main() {
	var err error
	switch {
	case len(os.Args) == 3 && os.Args[1] == "install":
		err = install(os.Args[2])
	case len(os.Args) >= 2 && os.Args[1] == "exec-env":
		err = execEnv(os.Args[2:], os.Stdin)
	case len(os.Args) == 3 && os.Args[1] == "init":
		err = initialize(os.Args[2])
	case len(os.Args) >= 2 && os.Args[1] == "dind":
		err = dind(os.Args[2:])
	case len(os.Args) == 3 && (os.Args[1] == "prune" || os.Args[1] == "du"):
		err = report(os.Stdout, os.Args[2], os.Args[1] == "prune")
	case len(os.Args) == 3 && os.Args[1] == "dind-wait":
		err = dindWait(os.Args[2])
	case len(os.Args) >= 3 && os.Args[1] == "drop":
		err = drop(os.Stdout, os.Args[2], os.Args[3:])
	case len(os.Args) >= 4 && len(os.Args)%2 == 0 && os.Args[1] == "forward":
		errs := make(chan error, len(os.Args))
		for i := 2; i < len(os.Args); i += 2 {
			go func(listen, target string) { errs <- forward(listen, target) }(os.Args[i], os.Args[i+1])
		}
		err = <-errs
	default:
		err = fmt.Errorf("usage: sandbox-helper init DIR | forward LISTEN TARGET [LISTEN TARGET]... | dind [FLAG]... | dind-wait TIMEOUT | prune DIR | du DIR | drop DIR [MIRROR]... | install DEST | exec-env [--workdir DIR] -- CMD [ARG]...")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// initialize hands a fresh volume root to the attempt user. With only CAP_CHOWN the
// mode changes first, while root still owns the directory; an already-initialized root
// returns immediately without chmod (which requires CAP_FOWNER on a non-root inode).
func initialize(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Uid == attemptUser && stat.Gid == attemptUser && info.Mode().Perm() == 0700 {
		return nil
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return err
	}
	return os.Chown(dir, attemptUser, attemptUser)
}

// forward relays loopback TCP connections to the controller endpoint on the attempt network.
func forward(listen, target string) error {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	slots := make(chan struct{}, 16)
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = c.Close()
			continue
		}
		go func() {
			defer func() { <-slots }()
			defer c.Close()
			u, err := net.DialTimeout("tcp", target, 10*time.Second)
			if err != nil {
				return
			}
			defer u.Close()
			done := make(chan struct{})
			go func() {
				_, _ = io.Copy(u, c)
				_ = u.(*net.TCPConn).CloseWrite()
				close(done)
			}()
			_, _ = io.Copy(c, u)
			_ = c.(*net.TCPConn).CloseWrite()
			<-done
		}()
	}
}
