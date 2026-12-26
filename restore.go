package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	restoreHeader = 5
	maxFrame      = 2 << 20
	progressEvery = 5 * time.Second
)

type restoreTotals struct {
	Entries int64 `json:"entries"`
	Files   int64 `json:"files"`
	Size    int64 `json:"size"`
}

type restoreEntry struct {
	metadata
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Target string `json:"target"`
}

// restorer writes the entries the console sends into one new folder.
type restorer struct {
	connect func() (*client, error)
	say     func(string, ...any)
	watch   func(files, bytes int64, totals restoreTotals)
	code    string
	target  string

	root    *os.Root
	totals  restoreTotals
	parents []restoreEntry // folders that get their permissions and time once everything below them is written
	done    int64
	files   int64
	bytes   int64
	shown   time.Time

	current *restoreEntry
	file    *os.File
	digest  hash.Hash
	offset  int64

	missing problems
	plain   problems // written in full, but without their owner, permissions or time
}

func (s *setup) restore(code, target string) error {
	r, err := s.restorer(code, target)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return r.run(ctx)
}

func (s *setup) restorer(code, target string) (*restorer, error) {
	code, found := findCode(code)
	if !found {
		return nil, errors.New("Mã khôi phục chưa đúng dạng. Sao chép lại cả lệnh từ trang duyệt file trên console.")
	}
	target, err := filepath.Abs(target)
	if err != nil {
		return nil, err
	}
	if err := checkEmpty(target); err != nil {
		return nil, err
	}
	if _, err := loadConfig(s.configDir); errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("máy chưa ghi danh. Chạy trước: " + agentCommand)
	} else if err != nil {
		return nil, err
	}
	// The service renews the certificate while a long restore runs, so read it again for each connection.
	return &restorer{say: s.say, code: code, target: target, connect: func() (*client, error) {
		return savedClient(s.configDir, s.stateDir)
	}}, nil
}

func savedClient(configDir, stateDir string) (*client, error) {
	saved, err := loadConfig(configDir)
	if err != nil {
		return nil, err
	}
	id := &identity{}
	if err := readJSON(filepath.Join(stateDir, stateFile), id); err != nil {
		return nil, err
	}
	connection, _, err := id.client(saved.Server)
	return connection, err
}

func checkEmpty(target string) error {
	entries, err := os.ReadDir(target)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Stat(filepath.Dir(target)); err != nil {
			return fmt.Errorf("Chưa có thư mục %s. Tạo thư mục đó hoặc chọn chỗ khác.", filepath.Dir(target))
		}
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("Thư mục %s đang có dữ liệu. Chọn một thư mục chưa có hoặc đang trống.", target)
	}
	return nil
}

func (r *restorer) run(ctx context.Context) error {
	started := time.Now()
	err := r.receiveAll(ctx)
	if r.file != nil {
		r.file.Close()
	}
	if r.root != nil {
		defer r.root.Close()
	}
	if err != nil {
		if ctx.Err() != nil {
			err = errors.New("Đã dừng theo yêu cầu.")
		}
		if r.root != nil {
			err = fmt.Errorf("%w\nMới khôi phục được %d/%d file vào %s. Xoá thư mục này trước khi chạy lại lệnh.", err, r.files, r.totals.Files, r.target)
		}
		return err
	}
	r.say("Xong: %d file, %s trong %s, vào %s", r.files, sizeText(r.bytes), time.Since(started).Round(time.Second), r.target)
	if r.plain.count > 0 {
		r.say("%s", r.plain.text("Nội dung đủ nhưng không đặt lại được quyền, chủ sở hữu hoặc giờ sửa của"))
	}
	if r.missing.count > 0 {
		return errors.New(r.missing.text("Không khôi phục được"))
	}
	return nil
}

func (r *restorer) receiveAll(ctx context.Context) error {
	moved, backoff := time.Now(), time.Second
	for {
		done, offset := r.done, r.offset
		err := r.receive(ctx)
		if err == nil {
			return nil
		}
		var final *finalError
		var refusal *statusError
		var verification *tls.CertificateVerificationError
		if ctx.Err() != nil || errors.As(err, &final) || errors.As(err, &verification) {
			return err
		}
		if errors.As(err, &refusal) && refusal.status != http.StatusTooManyRequests && refusal.status != http.StatusServiceUnavailable {
			if refusal.message == "" {
				return err
			}
			return errors.New(refusal.message)
		}
		if done != r.done || offset != r.offset {
			moved, backoff = time.Now(), time.Second
		}
		if time.Since(moved) > retryWindow {
			return err
		}
		r.say("Mất kết nối với console, đang thử lại: %v", err)
		sleep(ctx, backoff, nil)
		backoff = min(2*backoff, maxBackoff)
	}
}

func (r *restorer) receive(ctx context.Context) error {
	connection, err := r.connect()
	if err != nil {
		return &finalError{err.Error()}
	}
	defer connection.http.CloseIdleConnections()
	body, err := connection.open(ctx, "/restore", map[string]any{"code": r.code, "after": r.done, "offset": r.offset})
	if err != nil {
		return err
	}
	defer body.Close()
	in, header, buffer := bufio.NewReaderSize(body, 1<<18), make([]byte, restoreHeader), make([]byte, maxFrame)
	for {
		if _, err := io.ReadFull(in, header); err != nil {
			return err
		}
		length := binary.BigEndian.Uint32(header[1:])
		if length > maxFrame {
			return errFrame
		}
		if _, err := io.ReadFull(in, buffer[:length]); err != nil {
			return err
		}
		if header[0] == 'Z' {
			return r.finish()
		}
		if err := r.frame(header[0], buffer[:length]); err != nil {
			return err
		}
		r.progress()
	}
}

var errFrame = &finalError{"Console gửi dữ liệu khôi phục sai định dạng."}

func (r *restorer) frame(kind byte, payload []byte) error {
	switch kind {
	case 'I':
		if r.root != nil {
			return nil
		}
		if json.Unmarshal(payload, &r.totals) != nil {
			return errFrame
		}
		return r.prepare()
	case 'E':
		e := &restoreEntry{}
		if r.root == nil || json.Unmarshal(payload, e) != nil {
			return errFrame
		}
		return r.entry(e)
	case 'D':
		return r.data(payload)
	case 'X':
		if r.current == nil {
			return errFrame
		}
		r.fail(errors.New(string(payload)))
		return nil
	}
	return errFrame
}

// prepare makes the folder. Only administrators can open it until the restore ends, because folders inside it do not
// have their own permissions yet.
func (r *restorer) prepare() error {
	if err := checkEmpty(r.target); err != nil {
		return &finalError{err.Error()}
	}
	disk := r.target
	if _, err := os.Stat(disk); err != nil {
		disk = filepath.Dir(disk)
	}
	free, err := freeSpace(disk)
	if err == nil && free < uint64(r.totals.Size) {
		return &finalError{fmt.Sprintf("Cần %s nhưng ổ chứa %s chỉ còn trống %s. Chọn thư mục ở ổ khác.",
			sizeText(r.totals.Size), r.target, sizeText(int64(free)))}
	}
	if err := os.Mkdir(r.target, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return &finalError{err.Error()}
	}
	if err := closeToOthers(r.target); err != nil {
		return &finalError{err.Error()}
	}
	if r.root, err = os.OpenRoot(r.target); err != nil {
		return &finalError{err.Error()}
	}
	r.shown = time.Now()
	r.say("Đang khôi phục %d file, %s vào %s", r.totals.Files, sizeText(r.totals.Size), r.target)
	return nil
}

func (r *restorer) progress() {
	if r.watch != nil {
		r.watch(r.files, r.bytes+r.offset, r.totals)
		return
	}
	if time.Since(r.shown) > progressEvery {
		r.shown = time.Now()
		r.say("  %d/%d file, %s/%s", r.files, r.totals.Files, sizeText(r.bytes+r.offset), sizeText(r.totals.Size))
	}
}

func (r *restorer) entry(e *restoreEntry) error {
	if r.current != nil {
		if e.Path != r.current.Path || e.SHA256 != r.current.SHA256 {
			return errFrame
		}
		return nil
	}
	r.leave(e.Path)
	name, err := r.place(e)
	switch {
	case err != nil:
	case e.Type == "dir":
		if name != "." {
			err = r.root.Mkdir(name, 0o700)
		}
		if err == nil {
			r.parents = append(r.parents, *e)
		}
	case e.Type == "symlink":
		if err = r.root.Symlink(e.Target, name); err == nil {
			r.describe(name, e)
		}
	case e.Type == "file":
		r.file, err = r.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	default:
		return errFrame
	}
	if e.Type == "file" {
		r.current, r.digest = e, sha256.New()
		if err != nil {
			r.missing.note(e.Path, err)
		}
		return r.complete()
	}
	if err != nil {
		r.missing.note(e.Path, err)
	}
	r.done++
	return nil
}

// place is the name of an entry on this system. The roots of a whole backup come without the folders above them.
func (r *restorer) place(e *restoreEntry) (string, error) {
	if e.Path == "" && e.Type == "dir" {
		return ".", nil
	}
	name := filepath.FromSlash(e.Path)
	if !filepath.IsLocal(name) {
		return "", errors.New("tên này không dùng được trên máy này")
	}
	if parent := filepath.Dir(name); len(r.parents) == 0 && parent != "." {
		return name, r.root.MkdirAll(parent, 0o755)
	}
	return name, nil
}

func (r *restorer) data(block []byte) error {
	if r.current == nil || r.offset+int64(len(block)) > r.current.Size || len(block) == 0 {
		return errFrame
	}
	if r.file != nil {
		if _, err := r.file.Write(block); err != nil {
			return &finalError{err.Error()}
		}
	}
	r.digest.Write(block)
	r.offset += int64(len(block))
	return r.complete()
}

func (r *restorer) complete() error {
	e := r.current
	if r.offset < e.Size {
		return nil
	}
	if r.file == nil {
		r.offset = 0
		r.next()
		return nil
	}
	if hex.EncodeToString(r.digest.Sum(nil)) != e.SHA256 {
		r.fail(errors.New("SHA-256 không khớp với bản backup"))
		return nil
	}
	err := r.file.Close()
	r.file = nil
	if err != nil {
		return &finalError{err.Error()}
	}
	r.describe(filepath.FromSlash(e.Path), e)
	r.files++
	r.next()
	return nil
}

func (r *restorer) next() {
	r.bytes += r.offset
	r.done, r.offset, r.current = r.done+1, 0, nil
}

func (r *restorer) fail(err error) {
	if r.file != nil {
		r.missing.note(r.current.Path, err)
		r.file.Close()
		r.root.Remove(filepath.FromSlash(r.current.Path))
		r.file = nil
	}
	r.offset = 0
	r.next()
}

func (r *restorer) leave(next string) {
	for len(r.parents) > 0 {
		last := &r.parents[len(r.parents)-1]
		if last.Path == "" || strings.HasPrefix(next, last.Path+"/") {
			return
		}
		r.closeParent()
	}
}

func (r *restorer) closeParent() {
	last := r.parents[len(r.parents)-1]
	r.parents = r.parents[:len(r.parents)-1]
	r.describe(filepath.FromSlash(path.Clean(last.Path)), &last)
}

func (r *restorer) describe(name string, e *restoreEntry) {
	modified := time.Unix(0, e.Mtime)
	err := setOwner(r.root, name, e.metadata)
	if e.Type == "symlink" {
		err = errors.Join(err, setLinkTime(r.root, name, modified))
	} else {
		// A change of owner clears the setuid bit, so the mode comes last.
		err = errors.Join(err, r.root.Chtimes(name, modified, modified), r.root.Chmod(name, fileMode(e.Mode)))
	}
	if err != nil {
		r.plain.note(e.Path, err)
	}
}

func fileMode(mode uint32) fs.FileMode {
	found := fs.FileMode(mode & 0o777)
	for bit, flag := range map[uint32]fs.FileMode{0o4000: fs.ModeSetuid, 0o2000: fs.ModeSetgid, 0o1000: fs.ModeSticky} {
		if mode&bit != 0 {
			found |= flag
		}
	}
	return found
}

func (r *restorer) finish() error {
	if r.root == nil || r.current != nil || r.done != r.totals.Entries {
		return errFrame
	}
	for len(r.parents) > 0 {
		r.closeParent()
	}
	return nil
}
