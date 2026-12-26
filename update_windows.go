package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

const noConsoleWindow = 0x08000000

func packageReady() error { return nil }

// updateFolder is below Program Files, where only administrators can write.
func updateFolder() (string, error) {
	folder := filepath.Join(filepath.Dir(programPath()), "update")
	return folder, os.MkdirAll(folder, 0o755)
}

func quietly(name string, args ...string) (string, error) {
	command := exec.Command(name, args...)
	command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: noConsoleWindow}
	output, err := command.Output()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return "", errors.New(strings.TrimSpace(fmt.Sprintf("%s: %v: %s", filepath.Base(name), err, bytes.TrimSpace(exit.Stderr))))
	}
	return strings.TrimSpace(string(output)), err
}

func checkPackage(file string, next *release) error {
	found, err := quietly(file, "version")
	if err != nil {
		return err
	}
	if found != next.Version {
		return fmt.Errorf("File tải về là bản %s, cần bản %s. Agent chưa bị thay đổi.", found, next.Version)
	}
	return nil
}

func keepCurrent(folder string) (string, error) {
	program, err := os.ReadFile(programPath())
	if err != nil {
		return "", err
	}
	kept := filepath.Join(folder, "previous.exe")
	return kept, os.WriteFile(kept, program, 0o644)
}

func installPackage(file string) error {
	_, err := quietly(file, "install", "--only")
	return err
}
