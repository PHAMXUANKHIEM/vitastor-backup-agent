package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	rereadLimit  = 64 << 20
	readAttempts = 3
	maxProblems  = 20
	maxPath      = 4096
	readAhead    = 32 << 20
)

// Kernel filesystems hold no user data. The numbers are the statfs f_type magic values.
var kernelFilesystems = map[int64]bool{
	0x9fa0: true, 0x62656572: true, 0x64626720: true, 0x74726163: true, 0x27e0eb: true, 0x63677270: true,
	0x1cd1: true, 0x73636673: true, 0xcafe4a11: true, 0x6165676c: true, 0x19800202: true, 0x62656570: true,
}

// problems lists files the agent could not back up. Any of them fails the run: a backup that silently
// lacks files is worse than none.
type problems struct {
	lines []string
	count int
}

func (p *problems) add(name string, err error) {
	p.count++
	if len(p.lines) < maxProblems {
		if inner := errors.Unwrap(err); inner != nil {
			err = inner
		}
		p.lines = append(p.lines, fmt.Sprintf("%s: %v", name, err))
	}
}

func (p *problems) Error() string {
	text := fmt.Sprintf("Không đọc được %d mục: %s", p.count, strings.Join(p.lines, "; "))
	if p.count > len(p.lines) {
		text += "; ..."
	}
	return text
}

// sink receives entries in recipe order and the chunks of each file in file order.
type sink interface {
	entry(*entry) error
	chunk(e *entry, data []byte) error
}

type walker struct {
	ctx      context.Context
	excludes []string
	out      sink
	problems problems
	changed  []string
	device   uint64
	skipped  int
}

func inside(name, root string) bool {
	return root == "/" || name == root || strings.HasPrefix(name, root+"/")
}

func (w *walker) excluded(name string) bool {
	for _, pattern := range w.excludes {
		if !strings.Contains(pattern, "/") {
			if ok, _ := path.Match(pattern, path.Base(name)); ok {
				return true
			}
		} else if ok, _ := path.Match(strings.TrimSuffix(pattern, "/"), name); ok {
			return true
		}
	}
	return false
}

func checkPatterns(patterns []string) error {
	for _, pattern := range patterns {
		if _, err := path.Match(pattern, "x"); err != nil {
			return fmt.Errorf("Mẫu loại trừ sai cú pháp: %s", pattern)
		}
	}
	return nil
}

// walk reads every root. Each directory is opened below its parent's descriptor without following
// links, so a local user cannot swap a directory for a link and lead the agent out of its roots.
func (w *walker) walk(roots []string) error {
	sort.Slice(roots, func(i, j int) bool { return before(roots[i][1:], roots[j][1:]) })
	for _, root := range roots {
		if err := w.root(root); err != nil {
			return err
		}
	}
	if w.problems.count > 0 {
		return &finalError{w.problems.Error()}
	}
	return nil
}

func (w *walker) root(root string) error {
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), "/")
	defer func() { dir.Close() }()
	if root == "/" {
		return w.children(dir, "/")
	}
	parts := strings.Split(root[1:], "/")
	for i, part := range parts[:len(parts)-1] {
		next, err := openDirectory(dir, part)
		if err != nil {
			w.problems.add("/"+strings.Join(parts[:i+1], "/"), err)
			return nil
		}
		dir.Close()
		dir = next
	}
	info, err := os.Lstat(childPath(dir, parts[len(parts)-1]))
	if err != nil {
		w.problems.add(root, err)
		return nil
	}
	return w.visit(dir, info, root)
}

func childPath(dir *os.File, name string) string {
	return fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), name)
}

func openChild(dir *os.File, name string, flags int) (*os.File, error) {
	for {
		fd, err := syscall.Openat(int(dir.Fd()), name, flags|syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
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

func (w *walker) children(dir *os.File, name string) error {
	names, err := dir.Readdirnames(-1)
	if err != nil {
		w.problems.add(name, err)
		return nil
	}
	sort.Strings(names)
	for _, child := range names {
		if err := w.ctx.Err(); err != nil {
			return context.Cause(w.ctx)
		}
		full := path.Join(name, child)
		if w.excluded(full) {
			continue
		}
		info, err := os.Lstat(childPath(dir, child))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			err = w.visit(dir, info, full)
			if err != nil {
				return err
			}
			continue
		}
		w.problems.add(full, err)
	}
	return nil
}

func (w *walker) visit(dir *os.File, info os.FileInfo, name string) error {
	if !utf8.ValidString(name) || len(name) > maxPath {
		w.problems.add(strings.ToValidUTF8(name, "?"), errors.New("tên không phải UTF-8 hoặc quá dài, cần đổi tên hoặc loại trừ"))
		return nil
	}
	kind := info.Mode().Type()
	switch {
	case kind == 0:
		return w.file(dir, name)
	case kind == fs.ModeSymlink:
		target, err := os.Readlink(childPath(dir, path.Base(name)))
		if err != nil {
			return w.failed(name, err)
		}
		if !utf8.ValidString(target) {
			w.problems.add(name, errors.New("đích liên kết không phải UTF-8"))
			return nil
		}
		return w.out.entry(&entry{metadata: describe(info, name, "symlink"), Target: &target})
	case kind == fs.ModeDir:
		return w.directory(dir, name)
	}
	w.skipped++
	return nil
}

// failed records a file that cannot be read. One that disappeared since it was listed is not a problem.
func (w *walker) failed(name string, err error) error {
	if !errors.Is(err, fs.ErrNotExist) {
		w.problems.add(name, err)
	}
	return nil
}

func describe(info os.FileInfo, name, kind string) metadata {
	stat := info.Sys().(*syscall.Stat_t)
	return metadata{Path: name[1:], Type: kind, Mode: stat.Mode & 0o7777, UID: stat.Uid, GID: stat.Gid,
		Mtime: info.ModTime().UnixNano()}
}

func (w *walker) directory(parent *os.File, name string) error {
	dir, err := openDirectory(parent, path.Base(name))
	if err != nil {
		return w.failed(name, err)
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return w.failed(name, err)
	}
	if device := uint64(info.Sys().(*syscall.Stat_t).Dev); device != w.device {
		var stat syscall.Statfs_t
		if err := syscall.Fstatfs(int(dir.Fd()), &stat); err != nil {
			return w.failed(name, err)
		}
		if kernelFilesystems[int64(stat.Type)] {
			return nil
		}
		w.device = device
	}
	if err := w.out.entry(&entry{metadata: describe(info, name, "dir")}); err != nil {
		return err
	}
	return w.children(dir, name)
}

func (w *walker) file(dir *os.File, name string) error {
	for attempt := 1; ; attempt++ {
		file, err := openChild(dir, path.Base(name), syscall.O_NONBLOCK)
		if err != nil {
			return w.failed(name, err)
		}
		e, stable, err := w.read(file, name)
		file.Close()
		if e == nil {
			return err
		}
		if !stable && attempt < readAttempts && e.Size <= rereadLimit {
			continue
		}
		if !stable {
			w.changed = append(w.changed, e.Path)
		}
		return w.out.entry(e)
	}
}

// read cuts one file into chunks, up to the size it had when it was opened. It returns no entry when
// the file could not be read, and whether the file stayed the same meanwhile.
func (w *walker) read(file *os.File, name string) (*entry, bool, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, false, w.failed(name, err)
	}
	if !info.Mode().IsRegular() {
		w.skipped++
		return nil, false, nil
	}
	e := &entry{metadata: describe(info, name, "file"), fileContent: &fileContent{Chunks: []*chunkRef{}}}
	digest := sha256.New()
	if info.Size() >= readAhead {
		unix.Fadvise(int(file.Fd()), 0, 0, unix.FADV_SEQUENTIAL)
	}
	for e.Size < info.Size() {
		if w.ctx.Err() != nil {
			return nil, false, context.Cause(w.ctx)
		}
		data := make([]byte, min(chunkSize, info.Size()-e.Size))
		if info.Size() >= readAhead && e.Size%readAhead == 0 {
			unix.Fadvise(int(file.Fd()), e.Size, 2*readAhead, unix.FADV_WILLNEED)
		}
		count, err := io.ReadFull(file, data)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return nil, false, w.failed(name, err)
		}
		if count > 0 {
			digest.Write(data[:count])
			e.Size += int64(count)
			if err := w.out.chunk(e, data[:count]); err != nil {
				return nil, false, err
			}
		}
		if err != nil {
			break
		}
	}
	e.SHA256 = hex.EncodeToString(digest.Sum(nil))
	after, err := file.Stat()
	stable := err == nil && e.Size == info.Size() && after.Size() == info.Size() && after.ModTime().Equal(info.ModTime())
	return e, stable, nil
}
