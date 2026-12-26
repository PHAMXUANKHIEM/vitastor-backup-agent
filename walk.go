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
	"unicode/utf8"
)

const (
	rereadLimit  = 64 << 20
	readAttempts = 3
	maxProblems  = 20
	maxPath      = 4096
	readAhead    = 32 << 20
)

// problems lists files the agent could not back up. Any of them fails the run: a backup that silently
// lacks files is worse than none.
type problems struct {
	lines []string
	count int
}

func (p *problems) add(name string, err error) { p.note(native(name), err) }

func (p *problems) note(name string, err error) {
	p.count++
	if len(p.lines) < maxProblems {
		if inner := errors.Unwrap(err); inner != nil {
			err = inner
		}
		p.lines = append(p.lines, fmt.Sprintf("%s: %v", name, err))
	}
}

func (p *problems) Error() string { return p.text("Không đọc được") }

func (p *problems) text(what string) string {
	text := fmt.Sprintf("%s %d mục: %s", what, p.count, strings.Join(p.lines, "; "))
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
	skipped  int
	view     *view
}

func inside(name, root string) bool {
	name, root = fold(name), fold(root)
	return root == "/" || name == root || strings.HasPrefix(name, root+"/")
}

func (w *walker) excluded(name string) bool {
	name = fold(name)
	for _, pattern := range w.excludes {
		pattern = fold(pattern)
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
		return &finalError{w.problems.Error() + w.view.failure()}
	}
	return nil
}

func (w *walker) root(root string) error {
	dir, parts, err := w.view.top(root)
	if err != nil {
		w.problems.add(root, err)
		return nil
	}
	defer func() { dir.Close() }()
	if len(parts) == 0 {
		return w.tree(dir, root)
	}
	for i, part := range parts[:len(parts)-1] {
		next, err := openDirectory(dir, part)
		if err != nil {
			w.problems.add(strings.TrimSuffix(root, "/"+strings.Join(parts[i+1:], "/")), err)
			return nil
		}
		dir.Close()
		dir = next
	}
	info, err := lstat(dir, parts[len(parts)-1])
	if err != nil {
		w.problems.add(root, err)
		return nil
	}
	return w.visit(dir, info, root)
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
		if w.excluded(full) || systemFile(full) {
			continue
		}
		info, err := lstat(dir, child)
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
		target, err := readlink(dir, path.Base(name))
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
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.problems.add(name, err)
	}
	return nil
}

func (w *walker) directory(parent *os.File, name string) error {
	dir, err := openDirectory(parent, path.Base(name))
	if err != nil {
		return w.failed(name, err)
	}
	defer dir.Close()
	return w.tree(dir, name)
}

// tree records an open directory and everything below it.
func (w *walker) tree(dir *os.File, name string) error {
	info, err := stat(dir)
	if err != nil {
		return w.failed(name, err)
	}
	if skip, err := w.view.virtual(dir, info); err != nil || skip {
		return w.failed(name, err)
	}
	if name != "/" {
		if err := w.out.entry(&entry{metadata: describe(info, name, "dir")}); err != nil {
			return err
		}
	}
	return w.children(dir, name)
}

func (w *walker) file(dir *os.File, name string) error {
	for attempt := 1; ; attempt++ {
		file, err := openFile(dir, path.Base(name))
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
	info, err := stat(file)
	if err != nil {
		return nil, false, w.failed(name, err)
	}
	if !info.Mode().IsRegular() {
		w.skipped++
		return nil, false, nil
	}
	e := &entry{metadata: describe(info, name, "file"), fileContent: &fileContent{Chunks: []*chunkRef{}}}
	digest := sha256.New()
	for e.Size < info.Size() {
		if w.ctx.Err() != nil {
			return nil, false, context.Cause(w.ctx)
		}
		data := make([]byte, min(chunkSize, info.Size()-e.Size))
		if info.Size() >= readAhead && e.Size%readAhead == 0 {
			prefetch(file, e.Size)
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
	after, err := stat(file)
	stable := err == nil && e.Size == info.Size() && after.Size() == info.Size() && after.ModTime().Equal(info.ModTime())
	return e, stable, nil
}
