package main

import (
	"encoding/pem"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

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
