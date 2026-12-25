package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestPathsConvertBetweenWindowsAndTheProtocol(t *testing.T) {
	for local, sent := range map[string]string{`C:\Users\an`: "/C:/Users/an", `D:\`: "/D:"} {
		if wire(local) != sent || native(sent) != local {
			t.Error(local, wire(local), native(sent))
		}
	}
	if !inside("/C:/users/AN/x", "/C:/Users/an") || inside("/C:/Users2", "/C:/Users") {
		t.Error("folders must compare without regard to case")
	}
	for _, name := range []string{`\\server\share\x`, "srv", "/srv"} {
		if checkLocal(name) == nil {
			t.Error(name, "was accepted")
		}
	}
	if got := splitNames(` C:\Program Files ; "D:\Dữ liệu";`); !reflect.DeepEqual(got, []string{`C:\Program Files`, `D:\Dữ liệu`}) {
		t.Error(got)
	}
}

func TestWalkNeverFollowsLinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o600)
	os.Mkdir(filepath.Join(root, "Cache"), 0o755)
	os.WriteFile(filepath.Join(root, "Cache", "x"), nil, 0o600)
	os.WriteFile(filepath.Join(root, "báo cáo.txt"), []byte("ok"), 0o400)
	if err := os.Symlink(outside, filepath.Join(root, "symlink")); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(root, "junction"), outside).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	r, w, err := walkTree(root, "cache")
	if err != nil {
		t.Fatal(err, w.problems.lines)
	}
	kinds := map[string]string{}
	for _, e := range r.entries {
		kinds[strings.TrimPrefix("/"+e.Path, wire(root))] = e.Type
		if e.Type == "symlink" && *e.Target != outside {
			t.Error(e.Path, *e.Target)
		}
		if e.Type == "file" && e.Mode != 0o444 {
			t.Errorf("%s has mode %o", e.Path, e.Mode)
		}
	}
	if !reflect.DeepEqual(kinds, map[string]string{"": "dir", "/báo cáo.txt": "file", "/symlink": "symlink", "/junction": "symlink"}) {
		t.Error(kinds)
	}
	if _, _, err := walkTree(filepath.Join(root, "junction", "secret")); err == nil {
		t.Error("a root below a junction was followed")
	}
}

func TestSnapshotReadsAFileThatIsLocked(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("VSS needs an administrator")
	}
	root, state := t.TempDir(), t.TempDir()
	name := filepath.Join(root, "locked.db")
	os.WriteFile(name, []byte("locked content"), 0o600)
	text, _ := windows.UTF16PtrFromString(name)
	lock, err := windows.CreateFile(text, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(lock)
	if _, _, err := walkTree(root); err == nil {
		t.Fatal("the lock does not work")
	}
	r := &recorded{content: map[string][]byte{}}
	w := &walker{ctx: context.Background(), out: r, view: openView(context.Background(), []string{wire(root)}, state)}
	if err := w.walk([]string{wire(root)}); err != nil {
		t.Fatal(err)
	}
	if len(r.entries) != 2 || r.entries[1].Size != 14 {
		t.Error(r.entries)
	}
	shadow := w.view.shadows[0]
	w.view.close()
	if _, err := os.Stat(filepath.Join(state, shadowFile)); !os.IsNotExist(err) {
		t.Error("the snapshot list is still there", err)
	}
	if out, _ := exec.Command("vssadmin", "list", "shadows").CombinedOutput(); strings.Contains(strings.ToLower(string(out)), strings.ToLower(shadow)) {
		t.Error("the snapshot was not deleted")
	}
	if err := writeJSON(filepath.Join(state, shadowFile), []string{shadow}, 0o600); err != nil {
		t.Fatal(err)
	}
	dropShadows(state)
	if _, err := os.Stat(filepath.Join(state, shadowFile)); !os.IsNotExist(err) {
		t.Error("a snapshot that is already gone blocks the list", err)
	}
}

func TestDataFolderOfSomeoneElseIsRefused(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("setting the owner needs an administrator")
	}
	ours, theirs := filepath.Join(t.TempDir(), "ours"), filepath.Join(t.TempDir(), "theirs")
	for range 2 {
		if err := createDataFolder(ours); err != nil {
			t.Fatal(err)
		}
	}
	os.Mkdir(theirs, 0o755)
	if createDataFolder(theirs) == nil {
		t.Error("a folder with other permissions was accepted")
	}
}
