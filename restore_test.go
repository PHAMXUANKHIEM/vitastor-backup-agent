package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// source is a stand-in for the listener's restore endpoint. It cuts each answer after a number of frames.
type source struct {
	entries []restoreEntry
	content map[string]string
	broken  map[string]bool
	cut     int
	calls   int
}

func (s *source) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var asked struct{ After, Offset int }
	json.NewDecoder(r.Body).Decode(&asked)
	s.calls++
	sent := 0
	send := func(kind byte, value any) {
		payload, raw := value.([]byte)
		if !raw {
			payload, _ = json.Marshal(value)
		}
		header := binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(payload)))
		if sent++; s.cut > 0 && sent > s.cut {
			w.Write(append(header, payload[:len(payload)/2]...))
			panic(http.ErrAbortHandler)
		}
		w.Write(append(header, payload...))
	}
	totals := restoreTotals{Entries: int64(len(s.entries))}
	for _, e := range s.entries {
		if e.Type == "file" {
			totals.Files++
			totals.Size += e.Size
		}
	}
	send('I', totals)
	for i, e := range s.entries[asked.After:] {
		send('E', e)
		rest := s.content[e.Path]
		if i == 0 {
			rest = rest[asked.Offset:]
		}
		for rest != "" && !s.broken[e.Path] {
			size := min(chunkSize, len(rest))
			send('D', []byte(rest[:size]))
			rest = rest[size:]
		}
		if s.broken[e.Path] {
			send('X', []byte("khối 0 bị thiếu"))
		}
	}
	send('Z', []byte{})
}

func (s *source) add(kind, name, content string, mode uint32) *restoreEntry {
	e := restoreEntry{metadata: metadata{Path: name, Type: kind, Mode: mode, UID: uint32(max(os.Getuid(), 0)),
		GID: uint32(max(os.Getgid(), 0)), Mtime: 1734500000123456700}}
	switch kind {
	case "file":
		sum := sha256.Sum256([]byte(content))
		e.Size, e.SHA256 = int64(len(content)), hex.EncodeToString(sum[:])
		s.content[name] = content
	case "symlink":
		e.Target = content
	}
	s.entries = append(s.entries, e)
	return &s.entries[len(s.entries)-1]
}

func newSource() *source { return &source{content: map[string]string{}, broken: map[string]bool{}} }

func (s *source) restore(t *testing.T, target string) (string, error) {
	t.Helper()
	server := httptest.NewTLSServer(s)
	defer server.Close()
	server.Config.ErrorLog = nil
	var said bytes.Buffer
	r := &restorer{target: target, say: func(format string, values ...any) { fmt.Fprintf(&said, format+"\n", values...) },
		connect: func() (*client, error) {
			settings := server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			return newClient(server.Listener.Addr().String(), settings), nil
		}}
	err := r.run(t.Context())
	return said.String(), err
}

func TestRestoreWritesContentAndMetadataBelowANewFolder(t *testing.T) {
	s, target := newSource(), filepath.Join(t.TempDir(), "mới")
	s.add("dir", "", "", 0o750)
	s.add("dir", "tài liệu", "", 0o500)
	s.add("file", "tài liệu/báo cáo.txt", "xin chào", 0o640)
	s.add("file", "tài liệu/rỗng", "", 0o400)
	s.add("file", "zero", strings.Repeat("\x00", chunkSize+7), 0o600)
	if runtime.GOOS != "windows" {
		s.add("file", "suid", "x", 0o4755)
		s.add("symlink", "link", "tài liệu/báo cáo.txt", 0o777)
	}
	if said, err := s.restore(t, target); err != nil || !strings.Contains(said, "Xong: ") || strings.Contains(said, "không đặt lại") {
		t.Fatal(err, said)
	}
	for name, want := range s.content {
		if got, err := os.ReadFile(filepath.Join(target, name)); err != nil || string(got) != want {
			t.Errorf("%s: %v", name, err)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	for _, e := range s.entries {
		info, err := os.Lstat(filepath.Join(target, e.Path))
		if err != nil {
			t.Fatal(err)
		}
		const bits = fs.ModePerm | fs.ModeSetuid
		if !info.ModTime().Equal(time.Unix(0, e.Mtime)) || e.Type != "symlink" && info.Mode()&bits != fileMode(e.Mode) {
			t.Errorf("%q: %v %v", e.Path, info.Mode(), info.ModTime())
		}
	}
	if got, _ := os.Readlink(filepath.Join(target, "link")); got != "tài liệu/báo cáo.txt" {
		t.Error(got)
	}
}

func TestRestoreGoesOnAfterEveryLostConnection(t *testing.T) {
	s, target := newSource(), filepath.Join(t.TempDir(), "new")
	s.add("dir", "home/an", "", 0o755)
	s.add("file", "home/an/a", "a", 0o644)
	s.add("file", "home/an/big", strings.Repeat("0123456", chunkSize/2), 0o644)
	s.cut = 5
	if said, err := s.restore(t, target); err != nil {
		t.Fatal(err, said)
	}
	for name, want := range s.content {
		if got, _ := os.ReadFile(filepath.Join(target, name)); string(got) != want {
			t.Errorf("%s has %d bytes, want %d", name, len(got), len(want))
		}
	}
	if s.calls < 2 {
		t.Error("the answer was never cut")
	}
}

func TestRestoreLeavesOutDamagedFilesAndSaysSo(t *testing.T) {
	s, target := newSource(), filepath.Join(t.TempDir(), "new")
	s.add("file", "damaged", "damaged", 0o644)
	s.add("file", "forged", "forged", 0o644).SHA256 = strings.Repeat("0", 64)
	s.add("file", "whole", "whole", 0o644)
	s.broken["damaged"] = true
	_, err := s.restore(t, target)
	if err == nil || !strings.Contains(err.Error(), "2 mục") || !strings.Contains(err.Error(), "damaged: khối 0 bị thiếu") {
		t.Fatal(err)
	}
	names, _ := os.ReadDir(target)
	if len(names) != 1 || names[0].Name() != "whole" {
		t.Error(names)
	}
}

func TestRestoreNeverTouchesWhatIsThere(t *testing.T) {
	target, outside := t.TempDir(), t.TempDir()
	write(t, filepath.Join(target, "mine"), "mine")
	s := newSource()
	s.add("file", "mine", "theirs", 0o644)
	if _, err := s.restore(t, target); err == nil || !strings.Contains(err.Error(), "đang có dữ liệu") {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(target, "mine")); string(got) != "mine" {
		t.Error("an existing file was overwritten")
	}

	s = newSource()
	s.add("file", "../escaped", "x", 0o644)
	if err := os.Symlink(outside, filepath.Join(t.TempDir(), "probe")); err == nil {
		s.add("symlink", "way-out", outside, 0o777)
		s.add("file", "way-out/escaped", "x", 0o644)
	}
	s.add("file", "whole", "whole", 0o644)
	target = filepath.Join(t.TempDir(), "new")
	if _, err := s.restore(t, target); err == nil || strings.Contains(err.Error(), "whole") {
		t.Error(err)
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Error("a file was written outside the folder")
	}
	if left, _ := os.ReadDir(filepath.Dir(target)); len(left) != 1 {
		t.Error(left)
	}
}

func TestRestoreRefusesAFolderThatDoesNotFit(t *testing.T) {
	s, target := newSource(), filepath.Join(t.TempDir(), "new")
	s.add("file", "huge", "", 0o644).Size = 1 << 60
	if _, err := s.restore(t, target); err == nil || !strings.Contains(err.Error(), "ổ khác") {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); err == nil {
		t.Error("the folder was made anyway")
	}
}

func TestARefusedCodeEndsTheRestore(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusGone)
		fmt.Fprint(w, `{"error":"Mã khôi phục đã hết hạn."}`)
	}))
	defer server.Close()
	r := &restorer{target: filepath.Join(t.TempDir(), "new"), connect: func() (*client, error) {
		return newClient(server.Listener.Addr().String(), server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()), nil
	}}
	if err := r.run(context.Background()); err == nil || err.Error() != "Mã khôi phục đã hết hạn." {
		t.Fatal(err)
	}
}
