package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const goodCode = "II6TO4IV-FVQJVR6P-ZARAE5JJ-FNOVDHX2"

func TestTheCodeIsFoundInWhateverTheTerminalDelivers(t *testing.T) {
	want := strings.ReplaceAll(goodCode, "-", "")
	for _, text := range []string{
		goodCode, " " + strings.ToLower(goodCode) + "\r", want, goodCode + goodCode, goodCode + " " + goodCode,
		"\x1b[200~" + goodCode + "\x1b[201~", "Mã ghi danh: " + goodCode, strings.ReplaceAll(goodCode, "-", " "),
	} {
		if code, found := findCode(text); !found || code != want {
			t.Errorf("%q gives %q, %v", text, code, found)
		}
	}
	for _, text := range []string{"", "AAAA-BBBB", goodCode[:34], goodCode + " AAAAAAAA-AAAAAAAA-AAAAAAAA-AAAAAAAA"} {
		if code, found := findCode(text); found {
			t.Errorf("%q gives %q", text, code)
		}
	}
}

type fixture struct {
	*setup
	screen    *bytes.Buffer
	codes     []string
	activated int
}

// newFixture answers enrollment like the console: only goodCode works.
func newFixture(t *testing.T, input string, after runStatus) *fixture {
	f := &fixture{screen: &bytes.Buffer{}}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Code string }
		json.NewDecoder(r.Body).Decode(&body)
		f.codes = append(f.codes, body.Code)
		if body.Code != strings.ReplaceAll(goodCode, "-", "") {
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]string{"error": "Mã ghi danh đã hết hạn."})
			return
		}
		json.NewEncoder(w).Encode(identity{Machine: "m1", Name: "web-1"})
	}))
	server.StartTLS()
	t.Cleanup(server.Close)
	fingerprint := sha256.Sum256(server.Certificate().Raw)
	f.setup = &setup{configDir: t.TempDir(), stateDir: t.TempDir(), in: bufio.NewReader(strings.NewReader(input)), out: f.screen,
		console:  consoleAddress{server.Listener.Addr().String(), hex.EncodeToString(fingerprint[:]), "https://console"},
		estimate: func([]string) string { return "khoảng 1 B" }}
	f.activate = func() error {
		f.activated++
		return writeJSON(filepath.Join(f.stateDir, statusFile), after, 0o600)
	}
	return f
}

func resolved(t *testing.T, name string) []string {
	roots, err := resolve([]string{name})
	if err != nil {
		t.Fatal(err)
	}
	return roots
}

func TestSetupAsksAgainAfterABadCodeAndShowsTheFirstBackup(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "missing")
	expired := strings.Repeat("A", 32)
	f := newFixture(t, "hello\n"+expired+"\n"+goodCode+goodCode+"\n"+missing+"\nsrv\n"+root+"\n\n",
		runStatus{State: stateComplete, Files: 3, Size: 2048})
	if err := f.run(t.Context(), false); err != nil {
		t.Fatal(err, f.screen)
	}
	for _, line := range []string{"Mã chưa đúng dạng", "Mã ghi danh đã hết hạn.", "Đã ghi danh máy web-1.", "Không có thư mục " + missing,
		"srv phải ", "Xong: 3 file, 2,0 KiB.", "https://console/machine-history?machine=m1"} {
		if !strings.Contains(f.screen.String(), line) {
			t.Errorf("the screen lacks %q:\n%s", line, f.screen)
		}
	}
	if strings.Contains(f.screen.String(), "console trả lời") || len(f.codes) != 2 || f.activated != 1 {
		t.Errorf("%d codes sent, service started %d times:\n%s", len(f.codes), f.activated, f.screen)
	}
	if c, err := loadConfig(f.configDir); err != nil || !reflect.DeepEqual(c.Roots, resolved(t, root)) {
		t.Fatal(c, err)
	}
}

func TestAnInterruptedSetupContinuesWithTheFolders(t *testing.T) {
	f := newFixture(t, goodCode+"\n", runStatus{State: stateComplete})
	if err := f.run(t.Context(), false); err == nil {
		t.Fatal("setup ended without folders")
	}
	f.in, f.roots = bufio.NewReader(strings.NewReader("")), []string{t.TempDir()}
	if err := f.run(t.Context(), false); err != nil || len(f.codes) != 1 || f.activated != 1 {
		t.Fatal(err, f.codes, f.activated)
	}
	if err := f.run(t.Context(), false); err != nil || f.activated != 1 || !strings.Contains(f.screen.String(), "đã ghi danh với") {
		t.Fatal(err, f.screen)
	}
}

func TestARevokedMachineAsksForANewCode(t *testing.T) {
	f := newFixture(t, goodCode+"\n\n", runStatus{State: stateComplete})
	f.roots = []string{t.TempDir()}
	if err := f.run(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	f.roots, f.in = nil, bufio.NewReader(strings.NewReader(goodCode+"\n\n"))
	writeJSON(filepath.Join(f.stateDir, statusFile), runStatus{State: stateRefused, Error: "Máy đã bị thu hồi."}, 0o600)
	if err := f.run(t.Context(), false); err != nil || len(f.codes) != 2 {
		t.Fatal(err, f.codes, f.screen)
	}
}

func TestAFailedFirstBackupIsAnError(t *testing.T) {
	f := newFixture(t, goodCode+"\n", runStatus{State: stateFailed, Error: "hết chỗ"})
	f.roots = []string{t.TempDir()}
	if err := f.run(t.Context(), false); err == nil || !strings.Contains(err.Error(), "hết chỗ") {
		t.Fatal(err)
	}
}

func TestFoldersReplacesTheListAndRestartsTheService(t *testing.T) {
	base := t.TempDir()
	os.MkdirAll(base+"/a/b", 0o755)
	os.Symlink("a", base+"/link")
	f := newFixture(t, "", runStatus{})
	if err := f.folders(); err == nil {
		t.Fatal("a machine that is not enrolled has no folders")
	}
	writeJSON(filepath.Join(f.configDir, configFile), config{Server: "10.0.0.1:1", Roots: []string{"/etc"}}, 0o640)
	f.roots = []string{filepath.Join(base, "a", "b"), filepath.Join(base, "link")}
	if err := f.folders(); err != nil || f.activated != 1 {
		t.Fatal(err, f.activated)
	}
	if c, _ := loadConfig(f.configDir); !reflect.DeepEqual(c.Roots, resolved(t, filepath.Join(base, "a"))) || c.Server != "10.0.0.1:1" {
		t.Fatal(c)
	}
}

func TestAPolicyWithoutFoldersMeansTheLocalOnes(t *testing.T) {
	v := buildVectors(t)
	document := strings.Replace(v.Document, `["/srv/dữ liệu"]`, "[]", 1)
	id := &identity{Machine: v.Machine, PolicyKey: v.PolicyKey}
	p, err := id.accept(document, signVector(document), []string{"/srv/a", "/etc", "/srv"})
	if err != nil || !reflect.DeepEqual(p.Roots, []string{"/etc", "/srv"}) {
		t.Fatal(p, err)
	}
}
