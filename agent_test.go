package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

var update = flag.Bool("update", false, "rewrite spec/vectors.json")

type chunkVector struct {
	Note     string `json:"note"`
	Repeat   string `json:"plain_repeat_hex"`
	Length   int    `json:"plain_length"`
	Level    int    `json:"level"`
	Nonce    string `json:"nonce"`
	ID       string `json:"id"`
	Envelope string `json:"envelope"`
}

// vectors is shared with the console's tests. Another zstd encoder may produce other bytes, so for
// compressed chunks only decoding is comparable between implementations.
type vectors struct {
	Master    string        `json:"master_key"`
	Store     string        `json:"store"`
	Domain    string        `json:"domain"`
	Chunks    []chunkVector `json:"chunks"`
	Machine   string        `json:"machine"`
	Run       string        `json:"run"`
	Recipe    string        `json:"recipe"`
	RecipeSHA string        `json:"recipe_sha256"`
	Order     []string      `json:"path_order"`
	PolicyKey string        `json:"policy_key"`
	Document  string        `json:"policy_document"`
	Signature string        `json:"policy_signature"`
}

func (c chunkVector) plain() []byte {
	unit, _ := hex.DecodeString(c.Repeat)
	if c.Length == 0 {
		return nil
	}
	return bytes.Repeat(unit, c.Length/len(unit)+1)[:c.Length]
}

func buildVectors(t *testing.T) vectors {
	v := vectors{Master: strings.Repeat("07", 32), Store: strings.Repeat("a5", 32),
		Machine: "6f1c0e52-9a3b-4c1d-a2e4-0123456789ab", Run: strings.Repeat("3c", 16),
		Order: []string{"srv/a", "srv/a/x", "srv/a.txt", "srv/a0", "srv/tài liệu"}}
	v.Domain = "machine-" + v.Machine + "-1"
	v.Chunks = []chunkVector{
		{Note: "one byte, stored as is", Repeat: "41", Length: 1, Nonce: strings.Repeat("01", 12)},
		{Note: "text, level 0 disables compression", Repeat: "6c6f67206c696e650a", Length: 4096, Nonce: strings.Repeat("02", 12)},
		{Note: "a full chunk, compressed", Repeat: "6c6f67206c696e650a", Length: chunkSize, Level: 3, Nonce: strings.Repeat("03", 12)},
	}
	var ids []chunkID
	for i := range v.Chunks {
		c := &v.Chunks[i]
		s := vectorSealer(t, v, c.Level)
		id := s.identify(c.plain())
		ids = append(ids, id)
		c.ID, c.Envelope = id.String(), hex.EncodeToString(s.sealWith(nonceOf(c.Nonce), id, c.plain()))
	}
	var recipe bytes.Buffer
	w, err := newRecipeWriter(&recipe, recipeHeader{Machine: v.Machine, Run: v.Run, Roots: []string{"/srv"}})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(v.Chunks[0].plain())
	target := "../<etc>&"
	for _, e := range []*entry{
		{metadata: metadata{Path: "srv", Type: "dir", Mode: 0o755, Mtime: -1}},
		{metadata: metadata{Path: "srv/a \"b\"\n.txt", Type: "file", Mode: 0o4640, UID: 1000, GID: 4294967294, Mtime: 1734500000000000000},
			fileContent: &fileContent{Size: 1, SHA256: hex.EncodeToString(digest[:]), Chunks: []*chunkRef{{ids[0], 1}}}},
		{metadata: metadata{Path: "srv/link", Type: "symlink", Mode: 0o777}, Target: &target},
		{metadata: metadata{Path: "srv/tài liệu", Type: "file"}, fileContent: &fileContent{
			SHA256: hex.EncodeToString(sha256.New().Sum(nil)), Chunks: []*chunkRef{}}},
	} {
		if err := w.add(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.finish([]string{"srv/tài liệu"}); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(recipe.Bytes())
	v.Recipe, v.RecipeSHA = recipe.String(), hex.EncodeToString(sum[:])
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, 32))
	v.PolicyKey = base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))
	v.Document = fmt.Sprintf(`{"excludes":["*.tmp"],"level":3,"machine":"%s","policy":"p1","revision":5,"roots":["/srv/dữ liệu"]}`, v.Machine)
	v.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, []byte(v.Document)))
	return v
}

func nonceOf(text string) (nonce [nonceSize]byte) {
	hex.Decode(nonce[:], []byte(text))
	return nonce
}

func vectorSealer(t *testing.T, v vectors, level int) *sealer {
	master, _ := hex.DecodeString(v.Master)
	s, err := newSealer(v.Domain, v.Store, master, level)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSharedVectors(t *testing.T) {
	built := buildVectors(t)
	name := filepath.Join("spec", "vectors.json")
	if *update {
		var out bytes.Buffer
		encoder := json.NewEncoder(&out)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		encoder.Encode(built)
		if err := os.WriteFile(name, out.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var saved vectors
	if err := readJSON(name, &saved); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(built, saved) {
		t.Fatal("the agent no longer produces the bytes of spec/vectors.json")
	}
	for i, name := range saved.Order[1:] {
		if !before(saved.Order[i], name) {
			t.Errorf("%s must sort before %s", saved.Order[i], name)
		}
	}
}

func TestPolicyIsAcceptedOnlyWhenSignedForThisMachineAndAllowedLocally(t *testing.T) {
	v := buildVectors(t)
	id := &identity{Machine: v.Machine, PolicyKey: v.PolicyKey, Revision: 5}
	if p, err := id.accept(v.Document, v.Signature, []string{"/srv"}); err != nil || p.Level != 3 {
		t.Fatal(p, err)
	}
	for note, check := range map[string]func() error{
		"changed document": func() error {
			_, err := id.accept(strings.Replace(v.Document, "/srv", "/etc", 1), v.Signature, []string{"/"})
			return err
		},
		"other machine": func() error {
			_, err := (&identity{Machine: "x", PolicyKey: v.PolicyKey}).accept(v.Document, v.Signature, []string{"/"})
			return err
		},
		"older revision": func() error {
			_, err := (&identity{Machine: v.Machine, PolicyKey: v.PolicyKey, Revision: 6}).accept(v.Document, v.Signature, []string{"/"})
			return err
		},
		"folder outside the local limit": func() error {
			_, err := id.accept(v.Document, v.Signature, []string{"/srv/d"})
			return err
		},
	} {
		if check() == nil {
			t.Errorf("accepted a policy with %s", note)
		}
	}
}

type recorded struct {
	entries []*entry
	content map[string][]byte
}

func (r *recorded) entry(e *entry) error { r.entries = append(r.entries, e); return nil }
func (r *recorded) chunk(e *entry, data []byte) error {
	r.content[e.Path] = append(r.content[e.Path], data...)
	return nil
}

func write(t *testing.T, name, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func walkTree(root string, excludes ...string) (*recorded, *walker, error) {
	r := &recorded{content: map[string][]byte{}}
	w := &walker{ctx: context.Background(), out: r, excludes: excludes}
	return r, w, w.walk([]string{root})
}

func TestWalkIsSortedAndNeverFollowsLinks(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	write(t, filepath.Join(base, "secret", "key"), "secret")
	for _, name := range []string{"a/x", "a.txt", "a0", "skip/me", "b.tmp", "keep/cache/file"} {
		write(t, filepath.Join(root, name), name)
	}
	os.Symlink("../secret", filepath.Join(root, "link"))
	syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600)
	r, w, err := walkTree(root, "*.tmp", "cache", root+"/skip")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range r.entries {
		names = append(names, strings.TrimPrefix("/"+e.Path, root)+":"+e.Type)
	}
	want := []string{":dir", "/a:dir", "/a/x:file", "/a.txt:file", "/a0:file", "/keep:dir", "/link:symlink"}
	if !reflect.DeepEqual(names, want) || w.skipped != 1 {
		t.Fatalf("got %v, skipped %d", names, w.skipped)
	}
}

func TestALinkedParentOrMissingRootEndsTheRun(t *testing.T) {
	base := t.TempDir()
	write(t, filepath.Join(base, "real", "sub", "f"), "x")
	os.Symlink("real", filepath.Join(base, "alias"))
	for _, root := range []string{base + "/alias/sub", base + "/missing"} {
		r, _, err := walkTree(root)
		if _, final := err.(*finalError); !final || len(r.entries) != 0 {
			t.Errorf("%s: %v, %d entries", root, err, len(r.entries))
		}
	}
}

func TestNamesThatAreNotUTF8AreReported(t *testing.T) {
	root := t.TempDir()
	write(t, root+"/caf\xe9", "x")
	if _, _, err := walkTree(root); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatal(err)
	}
	if _, _, err := walkTree(root, "caf?"); err != nil {
		t.Fatal(err)
	}
}

// growing changes the file under the agent's hands every time a chunk of it is read.
type growing struct {
	recorded
	name string
	left int
}

func (g *growing) chunk(e *entry, data []byte) error {
	if g.left > 0 {
		g.left--
		os.WriteFile(g.name, bytes.Repeat([]byte("y"), 10+g.left), 0o644)
	}
	return g.recorded.chunk(e, data)
}

func TestAFileThatChangesIsReadAgainAndThenFlagged(t *testing.T) {
	for changes, flagged := range map[int]int{1: 0, readAttempts: 1} {
		root := t.TempDir()
		write(t, root+"/log", "first")
		g := &growing{recorded{content: map[string][]byte{}}, root + "/log", changes}
		w := &walker{ctx: context.Background(), out: g}
		if err := w.walk([]string{root}); err != nil || len(w.changed) != flagged || len(g.entries) != 2 {
			t.Errorf("%d changes: %v, flagged %v, %d entries", changes, err, w.changed, len(g.entries))
		}
	}
}

// console is a stand-in for the listener that loses the first answer to every request.
type console struct {
	mutex    sync.Mutex
	chunks   map[string]bool
	failed   map[string]bool
	received int
	recipe   []byte
}

func (c *console) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	digest := sha256.Sum256(body)
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if key := r.URL.Path + string(digest[:]); !c.failed[key] {
		c.failed[key] = true
		panic(http.ErrAbortHandler)
	}
	reply := map[string]any{}
	switch filepath.Base(r.URL.Path) {
	case "missing":
		var request struct{ IDs []string }
		json.Unmarshal(body, &request)
		missing := []string{}
		for _, id := range request.IDs {
			if !c.chunks[id] {
				missing = append(missing, id)
			}
		}
		reply["missing"] = missing
	case "chunks":
		for len(body) > 0 {
			size := binary.BigEndian.Uint32(body[36:])
			c.chunks[hex.EncodeToString(body[:32])] = true
			c.received++
			body = body[frameHeader+size:]
		}
	case "commit":
		c.recipe = body
	}
	json.NewEncoder(w).Encode(reply)
}

func TestARunSurvivesLostAnswersAndSendsEachChunkOnce(t *testing.T) {
	root := t.TempDir()
	write(t, root+"/0first", "waits in an open batch")
	for i := range openEntries + 100 {
		os.Mkdir(fmt.Sprintf("%s/d%05d", root, i), 0o755)
	}
	for i := range 600 {
		write(t, fmt.Sprintf("%s/small/%03d", root, i), fmt.Sprint(i%300))
	}
	write(t, root+"/zero", strings.Repeat("\x00", 9*chunkSize+5))
	fake := &console{chunks: map[string]bool{}, failed: map[string]bool{}}
	server := httptest.NewUnstartedServer(fake)
	server.StartTLS()
	defer server.Close()
	fingerprint := sha256.Sum256(server.Certificate().Raw)
	settings, err := pinnedConfig("example.com", hex.EncodeToString(fingerprint[:]), func(*x509.Certificate) {})
	if err != nil {
		t.Fatal(err)
	}
	c := newClient(server.Listener.Addr().String(), settings)
	v := buildVectors(t)
	master, _ := hex.DecodeString(v.Master)
	claimed := &claim{Domain: v.Domain, Store: v.Store, Key: base64.StdEncoding.EncodeToString(master)}
	committing := false
	_, u, err := backUp(t.Context(), c, &identity{Machine: v.Machine}, v.Run, claimed,
		&policy{Roots: []string{root}, Level: 3}, t.TempDir(), func() { committing = true })
	if err != nil || !committing {
		t.Fatal(err)
	}
	lines := bytes.Count(fake.recipe, []byte("\n"))
	if want := 2 + 1 + 1 + openEntries + 100 + 1 + 600 + 1; lines != want {
		t.Errorf("recipe has %d lines, want %d", lines, want)
	}
	if len(fake.chunks) != 1+300+2 || u.sent.Load() == 0 {
		t.Errorf("%d chunks stored", len(fake.chunks))
	}
}

func TestFirstRunUploadsWithoutQueryingAnEmptyDomain(t *testing.T) {
	root := t.TempDir()
	write(t, root+"/file", "first backup")
	var uploaded atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/missing") {
			http.Error(w, "a new domain has no stored chunks", http.StatusBadRequest)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/chunks") {
			uploaded.Store(true)
		}
		fmt.Fprintln(w, "{}")
	}))
	defer server.Close()
	client := newClient(server.Listener.Addr().String(), server.Client().Transport.(*http.Transport).TLSClientConfig.Clone())
	v := buildVectors(t)
	master, _ := hex.DecodeString(v.Master)
	claimed := &claim{Domain: v.Domain, Store: v.Store, Key: base64.StdEncoding.EncodeToString(master)}
	if err := json.Unmarshal([]byte(`{"empty_domain":true}`), claimed); err != nil {
		t.Fatal(err)
	}
	_, _, err := backUp(t.Context(), client, &identity{Machine: v.Machine}, v.Run, claimed,
		&policy{Roots: []string{root}}, t.TempDir(), func() {})
	if err != nil || !uploaded.Load() {
		t.Fatalf("upload failed: %v", err)
	}
}

func TestUploadBatchesFitTheProtocolLimit(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.ContentLength > 8<<20 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		io.Copy(io.Discard, r.Body)
		fmt.Fprintln(w, "{}")
	}))
	defer server.Close()
	client := newClient(server.Listener.Addr().String(), server.Client().Transport.(*http.Transport).TLSClientConfig.Clone())
	sealer := vectorSealer(t, buildVectors(t), 0)
	u := &upload{ctx: t.Context(), client: client, sealer: sealer, emptyDomain: true, seen: map[chunkID]struct{}{}}
	file := &entry{}
	batch := make([]block, 12)
	for i := range batch {
		data := make([]byte, chunkSize)
		data[0] = byte(i)
		batch[i] = block{ref: &chunkRef{}, entry: file, data: data}
		file.pending.Add(1)
	}
	if err := u.send(batch); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("sent %d requests, want 2", requests.Load())
	}
}

func TestAServerOutsideThePinnedAuthorityIsRefused(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	wrong, _ := pinnedConfig("127.0.0.1", strings.Repeat("0", 64), func(*x509.Certificate) {})
	if _, err := newClient(server.Listener.Addr().String(), wrong).once(t.Context(), "POST", "/enroll", "",
		jsonBody(struct{}{}), &struct{}{}); err == nil || !strings.Contains(err.Error(), "CA") {
		t.Fatal(err)
	}
}

func TestIdentityFilesArePrivateAndRequestsArePEM(t *testing.T) {
	name := filepath.Join(t.TempDir(), stateFile)
	if err := writeJSON(name, identity{Machine: "m"}, 0o600); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(name)
	_, request, err := newRequest()
	if block, _ := pem.Decode([]byte(request)); err != nil || block == nil || info.Mode().Perm() != 0o600 {
		t.Fatal(err, info.Mode())
	}
}
