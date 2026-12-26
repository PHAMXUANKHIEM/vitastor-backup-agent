package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

const (
	packageName   = "vitastor-backup-agent"
	controlFormat = `Package: ${Package}\nVersion: ${Version}\nArchitecture: ${Architecture}\nMaintainer: ${Maintainer}\n` +
		`Depends: ${Depends}\nSection: ${Section}\nPriority: ${Priority}\nDescription: ${Description}\n`
)

// tool runs a packaging command in its own process group, so that Ctrl+C in the terminal does not stop it halfway.
func tool(name string, args ...string) (string, error) {
	command := exec.Command(name, args...)
	command.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive", "LC_ALL=C")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	output, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(output)))
	}
	return strings.TrimSpace(string(output)), nil
}

func packageReady() error {
	if state, err := tool("dpkg-query", "-W", "-f", "${db:Status-Status}", packageName); err != nil || state != "installed" {
		return errors.New("Agent trên máy này không cài từ gói .deb. Cập nhật bằng trình quản lý gói của máy.")
	}
	return nil
}

// updateFolder belongs to root alone, so the account of the service cannot change a package between its check and
// its installation.
func updateFolder() (string, error) {
	folder := "/var/cache/" + packageName
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(folder)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 {
		return "", fmt.Errorf("%s không thuộc root", folder)
	}
	return folder, os.Chmod(folder, 0o700)
}

func checkPackage(file string, next *release) error {
	arch, err := tool("dpkg", "--print-architecture")
	if err != nil {
		return err
	}
	for field, wanted := range map[string]string{"Package": packageName, "Version": next.Version, "Architecture": arch} {
		found, err := tool("dpkg-deb", "-f", file, field)
		if err != nil {
			return err
		}
		if found != wanted {
			return fmt.Errorf("Gói tải về có %s là %s, cần %s. Agent chưa bị thay đổi.", field, found, wanted)
		}
	}
	return nil
}

// keepCurrent packs the installed agent again, because dpkg does not keep the package it installed.
func keepCurrent(folder string) (string, error) {
	root, err := os.MkdirTemp(folder, "current-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(root)
	if err := os.Chmod(root, 0o755); err != nil {
		return "", err
	}
	names, err := tool("dpkg-query", "-L", packageName)
	if err != nil {
		return "", err
	}
	for _, name := range strings.Split(names, "\n") {
		if name != "/." {
			if err := copyEntry(name, filepath.Join(root, name)); err != nil {
				return "", err
			}
		}
	}
	control := filepath.Join(root, "DEBIAN")
	if err := os.Mkdir(control, 0o755); err != nil {
		return "", err
	}
	scripts, err := tool("dpkg-query", "--control-list", packageName)
	if err != nil {
		return "", err
	}
	for _, script := range strings.Fields(scripts) {
		if script == "md5sums" {
			continue
		}
		path, err := tool("dpkg-query", "--control-path", packageName, script)
		if err != nil {
			return "", err
		}
		if err := copyEntry(path, filepath.Join(control, script)); err != nil {
			return "", err
		}
	}
	fields, err := tool("dpkg-query", "-W", "-f", controlFormat, packageName)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(control, "control"), []byte(fields+"\n"), 0o644); err != nil {
		return "", err
	}
	kept := filepath.Join(folder, "previous.deb")
	_, err = tool("dpkg-deb", "--root-owner-group", "--build", root, kept)
	return kept, err
}

func copyEntry(from, to string) error {
	info, err := os.Lstat(from)
	if err != nil {
		return err
	}
	switch {
	case info.IsDir():
		return os.MkdirAll(to, 0o755)
	case info.Mode().Type() == fs.ModeSymlink:
		target, err := os.Readlink(from)
		if err != nil {
			return err
		}
		return os.Symlink(target, to)
	}
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	file, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(file, source)
	return errors.Join(err, file.Chmod(info.Mode().Perm()), file.Close())
}

func installPackage(file string) error {
	_, err := tool("dpkg", "-i", file)
	return err
}
