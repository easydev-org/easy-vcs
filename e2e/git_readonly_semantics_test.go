package e2e

// Read-only git SEMANTICS: branch, tag, HEAD/default-branch, multi-branch, and the
// common read commands must all behave as a git user expects against easy-vcs.
// (Writes are forbidden — see git_readonly_test.go.)

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/revision"
	"github.com/easydev-org/easy-vcs/store"
)

// buildRepoWithRefs seeds a repo with a two-commit history on main, a diverged
// branch `dev` at the first commit, and two tags (v1 on the first commit, v2 on the
// tip). Returns the repo + the two commit revision ids.
func buildRepoWithRefs(t *testing.T, cs *store.CentralStore) (*store.Repo, string, string) {
	t.Helper()
	u, err := cs.CreateUser("u"+uniqueName(""), "U")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := cs.Create(store.NSRef{Owner: u.ID, Name: "lib" + uniqueName("")})
	if err != nil {
		t.Fatal(err)
	}
	ws := revision.NewWorkspace(repo)
	// commit 1 on main
	_, r1, err := ws.CommitFromChanges(object.ID{},
		[]revision.FileChangeSpec{{Path: "a.txt", Content: []byte("one\n")}}, "c1",
		store.Author{Name: "t", Email: "t@x"}, "")
	if err != nil {
		t.Fatal(err)
	}
	ws.SetRef("main", store.RefBranch, r1.ID)
	ws.SetRef("v1", store.RefTag, r1.ID)
	// commit 2 on main
	s1, _ := ws.GetSnapshot(r1.Hash)
	_, r2, err := ws.CommitFromChanges(s1.RevisionHash,
		[]revision.FileChangeSpec{{Path: "a.txt", Content: []byte("two\n")}}, "c2",
		store.Author{Name: "t", Email: "t@x"}, "")
	if err != nil {
		t.Fatal(err)
	}
	ws.SetRef("main", store.RefBranch, r2.ID)
	ws.SetRef("v2", store.RefTag, r2.ID)
	// dev branches off commit 1 (diverged from main's tip)
	ws.SetRef("dev", store.RefBranch, r1.ID)
	if err := repo.UpdateRepoMeta(store.RepoMeta{Visibility: "public", DefaultBranch: "dev"}); err != nil {
		t.Fatal(err)
	}
	return repo, r1.ID, r2.ID
}

func TestGitReadOnlyBranchTagSemantics(t *testing.T) {
	if _, err := lookGit(); err != nil {
		t.Skip("git CLI not available")
	}
	forBackends(t, func(t *testing.T, cs *store.CentralStore) {
		base := startServer(t, cs)
		repo, _, _ := buildRepoWithRefs(t, cs)
		// The token from a fresh user owns nothing here; repo is owned by its creator.
		// seedCommit-style: create a token for the owner. Re-create token for owner:
		tok := ownerToken(t, cs, repo)
		authURL := authInURL(base+"/api/v1/namespaces/"+repo.NSRef().Name+".git", "x", tok)

		work := t.TempDir() + "/w"
		runGitEnv(t, "clone", authURL, work)

		// --- default branch = dev (NOT main) ---
		head, _ := runGitIn(work, "rev-parse", "--abbrev-ref", "HEAD")
		if strings.TrimSpace(string(head)) != "dev" {
			t.Fatalf("clone HEAD = %q, want dev (the repo's default branch)", strings.TrimSpace(string(head)))
		}
		// dev is at commit 1 => a.txt == "one"
		if b, _ := os.ReadFile(filepath.Join(work, "a.txt")); strings.TrimSpace(string(b)) != "one" {
			t.Fatalf("dev checkout a.txt = %q, want 'one'", b)
		}

		// --- show-ref lists the local default branch + all remote branches + tags ---
		sr, _ := runGitIn(work, "show-ref")
		s := string(sr)
		for _, want := range []string{
			"refs/heads/dev",            // clone checks out ONLY the default branch locally
			"refs/remotes/origin/main",  // others are remote-tracking (standard git behaviour)
			"refs/remotes/origin/dev",
			"refs/tags/v1", "refs/tags/v2",
		} {
			if !strings.Contains(s, want) {
				t.Fatalf("show-ref missing %q:\n%s", want, s)
			}
		}

		// --- tags are DIFFERENT: v1 on commit1, v2 on commit2 ---
		v1, _ := runGitIn(work, "rev-parse", "v1^{commit}")
		v2, _ := runGitIn(work, "rev-parse", "v2^{commit}")
		if strings.TrimSpace(string(v1)) == strings.TrimSpace(string(v2)) {
			t.Fatalf("v1 and v2 resolve to the same commit; tags not distinguished")
		}
		// v1 content is commit1, v2 content is commit2.
		gitIn(t, work, "checkout", "v1")
		if b, _ := os.ReadFile(filepath.Join(work, "a.txt")); strings.TrimSpace(string(b)) != "one" {
			t.Fatalf("checkout v1 a.txt = %q, want 'one'", b)
		}
		gitIn(t, work, "checkout", "v2")
		if b, _ := os.ReadFile(filepath.Join(work, "a.txt")); strings.TrimSpace(string(b)) != "two" {
			t.Fatalf("checkout v2 a.txt = %q, want 'two'", b)
		}

		// --- main tip is commit2, dev is commit1: branches diverged correctly ---
		gitIn(t, work, "checkout", "main")
		if b, _ := os.ReadFile(filepath.Join(work, "a.txt")); strings.TrimSpace(string(b)) != "two" {
			t.Fatalf("main a.txt = %q, want 'two'", b)
		}
		// `git log` per branch shows the right number of commits (dev=1, main=2).
		logDev, _ := runGitIn(work, "log", "--oneline", "origin/dev")
		logMain, _ := runGitIn(work, "log", "--oneline", "origin/main")
		if n := countLines(logDev); n != 1 {
			t.Fatalf("origin/dev has %d commits, want 1", n)
		}
		if n := countLines(logMain); n != 2 {
			t.Fatalf("origin/main has %d commits, want 2", n)
		}

		// --- git tag -l lists both; git describe works off a tag ---
		tags, _ := runGitIn(work, "tag", "-l")
		if !strings.Contains(string(tags), "v1") || !strings.Contains(string(tags), "v2") {
			t.Fatalf("git tag -l missing v1/v2:\n%s", tags)
		}
		desc, derr := runGitIn(work, "describe", "--tags", "v2")
		if derr != nil || strings.TrimSpace(string(desc)) != "v2" {
			t.Fatalf("git describe v2 = %q err %v", desc, derr)
		}
	})
}

func countLines(b []byte) int {
	n := 0
	for _, ln := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(ln) != "" {
			n++
		}
	}
	return n
}

// ownerToken creates (or creates a fresh) write token owned by the repo's owner so
// the read ACL passes for a public repo.
func ownerToken(t *testing.T, cs *store.CentralStore, repo *store.Repo) string {
	t.Helper()
	tok := "tok" + uniqueName("")
	if _, err := cs.CreateToken(tok, repo.Owner(), "write"); err != nil {
		// fall back: any token works for a public repo read; create one under id 0 is
		// invalid, so log and proceed with a read-level token for user 1 if present.
		t.Fatalf("create token: %v", err)
	}
	return tok
}
