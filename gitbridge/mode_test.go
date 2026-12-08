package gitbridge

// Round-trip the executable bit and symlinks through git: export an easy-vcs repo
// that has an executable file and a symlink to a bare git repo, then import THAT
// back into a fresh repo and confirm the modes/symlink survived.

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/revision"
	"github.com/easydev-org/easy-vcs/store"
)

func TestExportImportModeSymlink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("EASY_VCS_HOME", home)
	cs, err := store.OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()

	repoA, _ := cs.Create(store.NSRef{Name: "a" + "/" + "modes"})
	wsA := revision.NewWorkspace(repoA)
	_, rev, err := wsA.CommitFromChanges(object.ID{}, []revision.FileChangeSpec{
		{Path: "run.sh", Content: []byte("#!/bin/sh\n"), Mode: object.ModeExec},
		{Path: "data.txt", Content: []byte("x\n")},
		{Path: "alias", Content: []byte("data.txt"), Symlink: true},
	}, "modes", store.Author{Name: "t", Email: "t@x"}, "")
	if err != nil {
		t.Fatal(err)
	}

	dest := t.TempDir() + "/dest.git"
	if err := exportBare(dest); err != nil {
		t.Fatal(err)
	}
	if _, err := ExportRevisions(wsA, repoA, PushOptions{
		Dest: dest, Branch: "main", Revisions: []string{rev.ID},
		Author: store.Author{Name: "t", Email: "t@x"},
	}); err != nil {
		t.Fatalf("export: %v", err)
	}

	// The git tree must carry the mode 100755 and the 120000 symlink. Inspect with
	// the real git CLI (go-git round-trips it too, but the CLI is the ground truth).
	if _, err := exec.LookPath("git"); err == nil {
		out, _ := exec.Command("git", "-C", dest, "ls-tree", "-r", "main").CombinedOutput()
		got := string(out)
		if !contains(got, "100755") || !contains(got, "120000") {
			t.Fatalf("exported git tree missing exec/symlink modes:\n%s", got)
		}
	}

	// Import into a FRESH repo and verify the modes/symlink are preserved.
	repoB, _ := cs.Create(store.NSRef{Name: "b" + "/" + "modes"})
	wsB := revision.NewWorkspace(repoB)
	revs, err := ImportBranch(wsB, repoB, ImportOptions{Source: dest, Branch: "main"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if len(revs) == 0 {
		t.Fatal("imported no revisions")
	}
	revB, err := wsB.GetRevision(revs[0])
	if err != nil {
		t.Fatal(err)
	}
	snap, err := wsB.GetSnapshot(revB.Hash)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := wsB.ReadTree(snap.TreeID)
	if err != nil {
		t.Fatal(err)
	}
	if tree.Entries["run.sh"].Mode != object.ModeExec {
		t.Fatalf("exec bit lost through git round-trip: %v", tree.Entries["run.sh"].Mode)
	}
	if tree.Entries["alias"].Kind != object.KindSymlink {
		t.Fatalf("symlink lost through git round-trip: %v", tree.Entries["alias"].Kind)
	}

	// And materialize it: the file on disk must be executable and the link real.
	dir := t.TempDir()
	if err := wsB.Materialize(snap.TreeID, dir); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, "run.sh"))
	if err != nil || fi.Mode()&0o111 == 0 {
		t.Fatalf("materialized run.sh not executable: %v err %v", fi.Mode(), err)
	}
	if li, err := os.Lstat(filepath.Join(dir, "alias")); err != nil || li.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("materialized alias not a symlink")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}
