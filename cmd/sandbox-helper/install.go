package main

import (
	"crypto/rand"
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
	root, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, dir := range []string{"helper", "bin"} {
		if err = prepareInstallDir(root, dir); err != nil {
			return err
		}
	}
	if err = installBinary(root, helper, "helper/sandbox-helper"); err != nil {
		return err
	}
	return installBinary(root, cli, "bin/multica")
}

func prepareInstallDir(root *os.Root, name string) error {
	mkdirErr := root.Mkdir(name, 0755)
	if mkdirErr != nil && !os.IsExist(mkdirErr) {
		return mkdirErr
	}
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("install requires a real directory at %s", name)
	}
	if mkdirErr != nil {
		return nil
	}
	// Set the exact mode through a descriptor to avoid a path-based chmod race.
	dir, err := root.Open(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	opened, err := dir.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("install directory %s changed while opening", name)
	}
	return dir.Chmod(0755)
}

func installBinary(root *os.Root, source io.Reader, target string) error {
	temp := filepath.Join(filepath.Dir(target), ".install-"+rand.Text())
	file, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(temp)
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
	return root.Rename(temp, target)
}
