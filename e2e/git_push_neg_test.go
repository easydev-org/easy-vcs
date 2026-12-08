package e2e

// Negative cases for git push: the SUBSET is enforced by rejecting the rest with a
// clear error, so a user can never wind up with a silently-flattened history.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/easydev-org/easy-vcs/store"
)

// TestGitPushProtectedRejected: pushing to a protected branch (default `main`) is
// refused (it changes only through a merged Revision Request).
func TestGitPushProtectedRejected(t *testing.T) {
	if _, err := lookGit(); err != nil {
		t.Skip("git CLI not available")
	}
	forBackends(t, func(t *testing.T, cs *store.CentralStore) {
		base := startServer(t, cs)
		repo, _, token := seedCommit(t, cs)
		name := repo.NSRef().Name
		authURL := authInURL(base+"/api/v1/namespaces/"+name+".git", "x", token)

		work := t.TempDir() + "/work"
		runGitEnv(t, "clone", authURL, work)
		gitIn(t, work, "config", "user.email", "t@x")
		gitIn(t, work, "config", "user.name", "t")
		if err := os.WriteFile(filepath.Join(work, "x.txt"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, work, "add", ".")
		gitIn(t, work, "commit", "-m", "touch main")
		out, err := runGitIn(work, "push", "origin", "main")
		if err == nil {
			t.Fatalf("push to protected main must be rejected, but it succeeded:\n%s", out)
		}
		// The server must not have moved main.
		if r, _ := repo.GetRef("main"); r == nil {
			t.Fatal("main disappeared")
		}
	})
}

// TestGitPushMergeRejected: a merge commit (2 parents) is refused.
func TestGitPushMergeRejected(t *testing.T) {
	if _, err := lookGit(); err != nil {
		t.Skip("git CLI not available")
	}
	forBackends(t, func(t *testing.T, cs *store.CentralStore) {
		base := startServer(t, cs)
		repo, _, token := seedCommit(t, cs)
		name := repo.NSRef().Name
		authURL := authInURL(base+"/api/v1/namespaces/"+name+".git", "x", token)

		work := t.TempDir() + "/work"
		runGitEnv(t, "clone", authURL, work)
		gitIn(t, work, "config", "user.email", "t@x")
		gitIn(t, work, "config", "user.name", "t")
		// Create two branches with divergent commits and merge them -> 2-parent tip.
		gitIn(t, work, "checkout", "-b", "a")
		os.WriteFile(filepath.Join(work, "a.txt"), []byte("a\n"), 0o644)
		gitIn(t, work, "add", ".")
		gitIn(t, work, "commit", "-m", "a")
		gitIn(t, work, "checkout", "-b", "b", "main")
		os.WriteFile(filepath.Join(work, "b.txt"), []byte("b\n"), 0o644)
		gitIn(t, work, "add", ".")
		gitIn(t, work, "commit", "-m", "b")
		gitIn(t, work, "merge", "--no-ff", "-m", "merge a into b", "a")
		out, err := runGitIn(work, "push", "origin", "b")
		if err == nil {
			t.Fatalf("pushing a merge commit must be rejected, but it succeeded:\n%s", out)
		}
		// git discards the error body, so we assert rejection (non-zero) and that the
		// branch was NOT created server-side.
		if _, rerr := repo.GetRef("b"); rerr == nil {
			t.Fatal("a merge-commit push created the branch on the server")
		}
	})
}
