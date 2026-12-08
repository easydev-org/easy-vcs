package revision

// Executable-bit and symlink support: the object model stores a per-entry mode
// (executable bit) and a symlink kind; Materialize must reproduce them on disk.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/store"
)

func TestMaterializeExecAndSymlink(t *testing.T) {
	repo, cs := newTestRepo(t)
	defer func() { _ = cs.Close() }()
	ws := NewWorkspace(repo)

	_, rev, err := ws.CommitFromChanges(object.ID{}, []FileChangeSpec{
		{Path: "run.sh", Content: []byte("#!/bin/sh\necho hi\n"), Mode: object.ModeExec},
		{Path: "plain.txt", Content: []byte("hi\n")},
		{Path: "link", Content: []byte("plain.txt"), Symlink: true},
	}, "modes", storeAuthor(), "")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := ws.GetSnapshot(rev.Hash)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := ws.Materialize(snap.TreeID, dir); err != nil {
		t.Fatal(err)
	}

	// run.sh must be executable.
	fi, err := os.Stat(filepath.Join(dir, "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&0o111 == 0 {
		t.Fatalf("run.sh not executable: %v", fi.Mode())
	}
	// plain.txt must NOT be executable.
	fi, err = os.Stat(filepath.Join(dir, "plain.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&0o111 != 0 {
		t.Fatalf("plain.txt unexpectedly executable: %v", fi.Mode())
	}
	// link must be a symlink to plain.txt.
	li, err := os.Lstat(filepath.Join(dir, "link"))
	if err != nil {
		t.Fatal(err)
	}
	if li.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("link is not a symlink: %v", li.Mode())
	}
	tgt, err := os.Readlink(filepath.Join(dir, "link"))
	if err != nil || tgt != "plain.txt" {
		t.Fatalf("symlink target %q err %v", tgt, err)
	}
}

// TestBuildTreeFromFSModeSymlink proves a checkout of a working tree with an
// executable file and a symlink captures both into the tree (the scan path).
func TestBuildTreeFromFSModeSymlink(t *testing.T) {
	repo, cs := newTestRepo(t)
	defer func() { _ = cs.Close() }()
	ws := NewWorkspace(repo)

	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "data.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("data.txt", filepath.Join(src, "alias")); err != nil {
		t.Fatal(err)
	}

	treeID, err := ws.BuildTreeFromFS(src)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := ws.ReadTree(treeID)
	if err != nil {
		t.Fatal(err)
	}
	if tree.Entries["run.sh"].Mode != object.ModeExec {
		t.Fatalf("run.sh mode not captured: %v", tree.Entries["run.sh"].Mode)
	}
	if tree.Entries["data.txt"].Mode != object.ModeRegular {
		t.Fatalf("data.txt should be regular")
	}
	if tree.Entries["alias"].Kind != object.KindSymlink {
		t.Fatalf("alias not captured as symlink: %v", tree.Entries["alias"].Kind)
	}
}

func storeAuthor() store.Author { return store.Author{Name: "t", Email: "t@x"} }
