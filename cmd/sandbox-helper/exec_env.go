package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
)

const execEnvLimit = 64 << 10

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func readExecEnv(stdin io.Reader) (map[string]*string, error) {
	var line []byte
	var next [1]byte
	// fd 0 is inherited by the new process. A buffered read could eat its input.
	for {
		if _, err := io.ReadFull(stdin, next[:]); err != nil {
			return nil, fmt.Errorf("exec-env: incomplete header")
		}
		if next[0] == '\n' {
			break
		}
		if len(line) == execEnvLimit {
			return nil, fmt.Errorf("exec-env: header exceeds 64 KiB")
		}
		line = append(line, next[0])
	}

	header := &struct {
		Env map[string]*string `json:"env"`
	}{Env: make(map[string]*string)}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	var extra any
	if dec.Decode(&header) != nil || dec.Decode(&extra) != io.EOF || header == nil || header.Env == nil {
		return nil, fmt.Errorf("exec-env: invalid JSON header")
	}
	for key, value := range header.Env {
		if !envName.MatchString(key) || strings.HasPrefix(key, "DOCKER_") || value == nil || strings.ContainsRune(*value, 0) {
			return nil, fmt.Errorf("exec-env: invalid environment variable")
		}
	}
	return header.Env, nil
}

func execEnv(args []string, stdin *os.File) error {
	var workdir string
	if len(args) >= 2 && args[0] == "--workdir" && args[1] != "" {
		workdir, args = args[1], args[2:]
	}
	if len(args) < 2 || args[0] != "--" || args[1] == "" {
		return fmt.Errorf("usage: sandbox-helper exec-env [--workdir DIR] -- CMD [ARG]...")
	}
	env, err := readExecEnv(stdin)
	if err != nil {
		return err
	}
	if workdir != "" && os.Chdir(workdir) != nil {
		return fmt.Errorf("exec-env: cannot change working directory")
	}
	// Set overrides in this single-purpose process so LookPath sees the same PATH
	// as the child. Existing variables, including trusted DOCKER_* values, stay.
	for key, value := range env {
		if os.Setenv(key, *value) != nil {
			return fmt.Errorf("exec-env: cannot set environment variable")
		}
	}
	args = args[1:]
	path, err := exec.LookPath(args[0])
	if err != nil {
		return fmt.Errorf("exec-env: cannot find command")
	}
	if syscall.Exec(path, args, os.Environ()) != nil {
		return fmt.Errorf("exec-env: cannot execute command")
	}
	return nil
}
