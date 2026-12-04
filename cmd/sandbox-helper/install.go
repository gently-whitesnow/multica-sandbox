package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func install(dest string) error {
	helper, err := os.Executable()
	if err != nil {
		return err
	}
	return installTools(dest, helper, "/bin/multica")
}

func installTools(dest, helperPath, cliPath string) error {
	if dest == "" || strings.ContainsRune(dest, 0) || (!filepath.IsAbs(dest) && filepath.Clean(dest) != dest) {
		return fmt.Errorf("install requires an absolute or clean relative destination")
	}
	helper, err := os.Open(helperPath)
	if err != nil {
		return err
	}
	defer helper.Close()
	cli, err := os.Open(cliPath)
	if err != nil {
		return err
	}
	defer cli.Close()
	if err = os.MkdirAll(dest, 0755); err != nil {
		return err
	}
	if err = installBinary(helper, filepath.Join(dest, "helper", "sandbox-helper")); err != nil {
		return err
	}
	return installBinary(cli, filepath.Join(dest, "bin", "multica"))
}

func installBinary(source io.Reader, target string) error {
	dir := filepath.Dir(target)
	if err := os.Mkdir(dir, 0755); err == nil {
		if err = os.Chmod(dir, 0755); err != nil {
			return err
		}
	} else if !os.IsExist(err) {
		return err
	}
	file, err := os.CreateTemp(dir, ".install-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err = io.Copy(file, source); err != nil {
		return err
	}
	if err = file.Chmod(0555); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), target)
}
