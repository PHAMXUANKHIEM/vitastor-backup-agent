package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const consoleText = "vitastor-backup://10.0.0.5:18766/" + goodCode + "?ca="

func TestOnlyTheBrowserThatOpenedTheKeyGetsIn(t *testing.T) {
	calls := 0
	page := newWeb(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls++; reply(w, http.StatusOK, nothing{}) }))
	server := httptest.NewServer(page)
	defer server.Close()
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	ask := func(client *http.Client, method, path string, change func(*http.Request)) int {
		request, _ := http.NewRequest(method, server.URL+path, strings.NewReader("{}"))
		if change != nil {
			change(request)
		}
		answer, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, answer.Body)
		answer.Body.Close()
		return answer.StatusCode
	}
	for _, path := range []string{"/", "/app.js", "/api/state", "/open", "/open?key=wrong"} {
		if status := ask(http.DefaultClient, "GET", path, nil); status != http.StatusForbidden {
			t.Errorf("%s answers %d without a session", path, status)
		}
	}
	if status := ask(browser, "GET", "/open?key="+page.key, nil); status != http.StatusOK {
		t.Fatal("the key does not open the page:", status)
	}
	if status := ask(browser, "GET", "/api/state", nil); status != http.StatusOK || calls != 1 {
		t.Fatal("the session does not reach the backend:", status, calls)
	}
	for name, change := range map[string]func(*http.Request){
		"another site":       func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		"another local port": func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") },
		"an old browser":     func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:1") },
		"a name rebound here": func(r *http.Request) {
			r.Header.Set("Cookie", sessionCookie+"="+page.session)
			r.Host = "evil.example:18780"
		},
	} {
		if status := ask(browser, "POST", "/api/backup", change); status < 400 || calls != 1 {
			t.Errorf("%s got %d, %d calls", name, status, calls)
		}
	}
	if status := ask(browser, "POST", "/api/backup", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin") }); status != http.StatusOK || calls != 2 {
		t.Error("the page itself is refused:", status)
	}
}

func TestTheConnectionStringIsReadAndABareCodeNeedsAKnownConsole(t *testing.T) {
	ca := strings.Repeat("aB", 32)
	want := consoleAddress{Server: "10.0.0.5:18766", Fingerprint: strings.ToLower(ca), Page: "https://10.0.0.5:18764"}
	code := strings.ReplaceAll(goodCode, "-", "")
	for _, text := range []string{consoleText + ca + "&console=https://10.0.0.5:18764",
		"\n  Chuỗi: " + consoleText + ca + "&console=https://10.0.0.5:18764 \n"} {
		if found, got, err := invitation(text, consoleAddress{}); err != nil || found != want || got != code {
			t.Errorf("%q gives %v, %q, %v", text, found, got, err)
		}
	}
	if found, got, err := invitation(goodCode, want); err != nil || found != want || got != code {
		t.Error(found, got, err)
	}
	for _, text := range []string{goodCode, "", "hello", consoleText + ca[:20], consoleText + ca} {
		if _, _, err := invitation(text, consoleAddress{}); err == nil {
			t.Errorf("%q is accepted", text)
		}
	}
	if _, _, err := invitation(consoleText+ca[:20], want); err == nil {
		t.Error("a cut string falls back to the saved console")
	}
}

func TestOnlyAHigherVersionIsAnUpdate(t *testing.T) {
	for _, pair := range [][2]string{{"0.10.0", "0.9.0"}, {"1.0", "0.9.9"}, {"0.5.0.1", "0.5.0"}} {
		if !newer(pair[0], pair[1]) || newer(pair[1], pair[0]) {
			t.Error(pair)
		}
	}
	if newer("0.5.0", "0.5.0") || newer("0.5", "0.5.0") || newer("0.6.0", "dev") || newer("x", "0.5.0") {
		t.Error("not a higher version")
	}
}

func connected(t *testing.T, answer http.HandlerFunc) *backend {
	f := newFixture(t, "", runStatus{})
	f.console.Page = "https://console"
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/enroll") {
			var body struct{ Request string }
			json.NewDecoder(r.Body).Decode(&body)
			reply(w, http.StatusOK, identity{Machine: "m1", Name: "web-1", Certificate: certify(t, body.Request)})
			return
		}
		answer(w, r)
	}))
	server.StartTLS()
	t.Cleanup(server.Close)
	b := &backend{configDir: f.configDir, stateDir: f.stateDir, activate: f.activate, nudge: func() error { return nil },
		serviceState: func() string { return serviceRunning }}
	text := "vitastor-backup://" + server.Listener.Addr().String() + "/" + goodCode + "?ca=" + digestOf(server.Certificate().Raw) + "&console=https://console"
	if _, err := b.enroll(t.Context(), struct{ Text string }{text}); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAMachineIsConnectedAndGetsItsFoldersWithoutATerminal(t *testing.T) {
	b := connected(t, http.NotFound)
	state, err := b.state()
	if err != nil || !state.Enrolled || state.Machine != "web-1" || state.Console != "https://console" || len(state.Roots) != 0 {
		t.Fatal(state, err)
	}
	root := t.TempDir()
	if _, err := b.folders(t.Context(), struct{ Roots []string }{[]string{root}}); err != nil {
		t.Fatal(err)
	}
	if state, err = b.state(); err != nil || !reflect.DeepEqual(state.Roots, natives(resolved(t, root))) {
		t.Fatal(state, err)
	}
	if _, err := b.folders(t.Context(), struct{ Roots []string }{[]string{filepath.Join(root, "missing")}}); err == nil {
		t.Error("a missing folder is accepted")
	}
}

func TestBrowseListsFoldersOnly(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"b", "A"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, "file"), "x")
	b := &backend{}
	found, err := b.browse(t.Context(), struct{ Path string }{root})
	if err != nil {
		t.Fatal(err)
	}
	list := found.(*listing)
	if list.Parent != filepath.Dir(root) || !reflect.DeepEqual(list.Folders, []folder{{"A", filepath.Join(root, "A")}, {"b", filepath.Join(root, "b")}}) {
		t.Error(list)
	}
	for _, path := range []string{"relative", filepath.Join(root, "missing"), filepath.Join(root, "file")} {
		if _, err := b.browse(t.Context(), struct{ Path string }{path}); err == nil {
			t.Error(path, "is listed")
		}
	}
}

func TestADownloadIsKeptOnlyWithItsSizeAndDigest(t *testing.T) {
	served := "package"
	b := connected(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, served) })
	if _, err := b.folders(t.Context(), struct{ Roots []string }{[]string{t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	next := &release{Name: "vitastor-backup-agent_9.0.0_amd64.deb", Version: "9.0.0", SHA256: digestOf([]byte("package")), Size: 7}
	name := filepath.Join(t.TempDir(), next.Name)
	if err := b.download(t.Context(), &job{}, next, name); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(name); err != nil || string(data) != "package" {
		t.Fatal(string(data), err)
	}
	for _, wrong := range []string{"PACKAGE", "pack", "package and more"} {
		served = wrong
		if err := b.download(t.Context(), &job{}, next, name); err == nil {
			t.Errorf("%q is accepted", wrong)
		}
	}
}

func TestTheConsoleCannotOfferAnythingButAPackage(t *testing.T) {
	offer := release{}
	b := connected(t, func(w http.ResponseWriter, r *http.Request) { reply(w, http.StatusOK, offer) })
	if _, err := b.folders(t.Context(), struct{ Roots []string }{[]string{t.TempDir()}}); err != nil {
		t.Fatal(err)
	}
	good := release{Name: "vitastor-backup-agent_9.0.0_amd64.deb", Version: "9.0.0", SHA256: digestOf(nil), Size: 7}
	for _, change := range []func(*release){
		func(r *release) { r.Name = "../../etc/cron.d/x_9.0.0_amd64.deb" }, func(r *release) { r.Name = "/x/" + r.Name },
		func(r *release) { r.Version = "9.0.1" }, func(r *release) { r.SHA256 = "" }, func(r *release) { r.Size = maxPackage + 1 },
	} {
		offer = good
		change(&offer)
		if _, err := b.offered(t.Context()); err == nil {
			t.Error("accepted", offer)
		}
	}
	if offer = good; true {
		if _, err := b.offered(t.Context()); err != nil {
			t.Error(err)
		}
	}
	if _, err := b.startUpdate(t.Context(), struct{ Version string }{"8.0.0"}); err == nil {
		t.Error("an update starts for a version nobody confirmed")
	}
}

func TestOneLongJobAtATime(t *testing.T) {
	b := &backend{}
	hold := make(chan struct{})
	if err := b.begin(jobStatus{Kind: "restore"}, func(context.Context, *job) error { <-hold; return os.ErrPermission }); err != nil {
		t.Fatal(err)
	}
	if err := b.begin(jobStatus{Kind: "update"}, nil); err == nil || !b.working() {
		t.Error("a second job starts")
	}
	close(hold)
	b.busy.Wait()
	if now := b.job.snapshot(); now.State != jobFailed || now.Error == "" || b.working() {
		t.Error(now)
	}
}

func TestTheServicePublishesItsConnectionWithoutPrivateDetails(t *testing.T) {
	s := newService(t.TempDir(), t.TempDir())
	s.connected(nil)
	first := &linkStatus{}
	if err := readJSON(filepath.Join(s.stateDir, linkFile), first); err != nil || !first.Connected {
		t.Fatal(first, err)
	}
	time.Sleep(10 * time.Millisecond)
	s.connected(nil)
	again := &linkStatus{}
	if err := readJSON(filepath.Join(s.stateDir, linkFile), again); err != nil || !again.Since.Equal(first.Since) {
		t.Error("the start of the connection moved", again, err)
	}
	s.connected(os.ErrDeadlineExceeded)
	lost := map[string]any{}
	if err := readJSON(filepath.Join(s.stateDir, linkFile), &lost); err != nil || lost["connected"] != false {
		t.Error(lost, err)
	}
	for _, private := range []string{"roots", "server", "console"} {
		if _, found := lost[private]; found {
			t.Error("everyone can read", private)
		}
	}
}

func TestTheScreensAskOnlyForWhatTheBackendHas(t *testing.T) {
	script, err := screens.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	routes := (&backend{configDir: t.TempDir(), stateDir: t.TempDir(), serviceState: func() string { return serviceMissing }}).routes()
	for _, path := range []string{"browse", "estimate", "enroll", "folders", "backup", "service", "restore", "restore/stop", "release", "update"} {
		if !strings.Contains(string(script), `call("`+path+`"`) {
			t.Error("no screen calls", path)
		}
		if path == "service" || path == "restore/stop" {
			continue
		}
		answer := httptest.NewRecorder()
		routes.ServeHTTP(answer, httptest.NewRequest("POST", "/api/"+path, strings.NewReader("[]")))
		body := map[string]string{}
		if err := json.Unmarshal(answer.Body.Bytes(), &body); err != nil || answer.Code != http.StatusBadRequest || body["error"] == "" {
			t.Error(path, answer.Code, answer.Body)
		}
	}
}

func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func certify(t *testing.T, text string) string {
	block, _ := pem.Decode([]byte(text))
	request, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		t.Error(err)
		return ""
	}
	_, signer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Error(err)
		return ""
	}
	terms := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	made, err := x509.CreateCertificate(rand.Reader, terms, terms, request.PublicKey, signer)
	if err != nil {
		t.Error(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: made}))
}
