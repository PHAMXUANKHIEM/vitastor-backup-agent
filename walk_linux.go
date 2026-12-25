package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Kernel filesystems hold no user data. The numbers are the statfs f_type magic values.
var kernelFilesystems = map[uint32]bool{
	0x9fa0: true, 0x62656572: true, 0x64626720: true, 0x74726163: true, 0x27e0eb: true, 0x63677270: true,
	0x1cd1: true, 0x73636673: true, 0xcafe4a11: true, 0x6165676c: true, 0x19800202: true, 0x62656570: true,
}

// view is what the walker reads. Linux reads the live filesystem and remembers the device it is on.
type view struct{ device uint64 }

func openView(context.Context, []string, string) *view { return &view{} }

func (v *view) close() {}

func (v *view) failure() string { return "" }

func (v *view) top(root string) (*os.File, []string, error) {
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	dir := os.NewFile(uintptr(fd), "/")
	if root == "/" {
		return dir, nil, nil
	}
	return dir, strings.Split(root[1:], "/"), nil
}

func (v *view) virtual(dir *os.File, info os.FileInfo) (bool, error) {
	device := uint64(info.Sys().(*syscall.Stat_t).Dev)
	if device == v.device {
		return false, nil
	}
	var filesystem syscall.Statfs_t
	if err := syscall.Fstatfs(int(dir.Fd()), &filesystem); err != nil {
		return false, err
	}
	if kernelFilesystems[uint32(filesystem.Type)] {
		return true, nil
	}
	v.device = device
	return false, nil
}

func systemFile(string) bool { return false }

func fold(name string) string { return name }

func childPath(dir *os.File, name string) string {
	return fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), name)
}

func openChild(dir *os.File, name string, flags int) (*os.File, error) {
	for {
		fd, err := syscall.Openat(int(dir.Fd()), name,
			flags|syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_LARGEFILE, 0)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(fd), name), nil
	}
}

func openDirectory(dir *os.File, name string) (*os.File, error) {
	return openChild(dir, name, syscall.O_DIRECTORY)
}

func openFile(dir *os.File, name string) (*os.File, error) {
	return openChild(dir, name, syscall.O_NONBLOCK)
}

func stat(file *os.File) (os.FileInfo, error) { return file.Stat() }

func lstat(dir *os.File, name string) (os.FileInfo, error) { return os.Lstat(childPath(dir, name)) }

func readlink(dir *os.File, name string) (string, error) { return os.Readlink(childPath(dir, name)) }

func describe(info os.FileInfo, name, kind string) metadata {
	stat := info.Sys().(*syscall.Stat_t)
	return metadata{Path: name[1:], Type: kind, Mode: stat.Mode & 0o7777, UID: stat.Uid, GID: stat.Gid,
		Mtime: info.ModTime().UnixNano()}
}

func prefetch(file *os.File, offset int64) {
	if offset == 0 {
		unix.Fadvise(int(file.Fd()), 0, 0, unix.FADV_SEQUENTIAL)
	}
	unix.Fadvise(int(file.Fd()), offset, 2*readAhead, unix.FADV_WILLNEED)
}
