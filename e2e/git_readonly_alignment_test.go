package e2e

// Read-only git interop: adding easy-vcs as a git REMOTE and using normal read
// commands (ls-remote, fetch, branch -r, checkout, log) must align with our
// branches and tags. Writes are forbidden (see git_readonly_test.go).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/revision"
	"github.com/easydev-org/easy-vcs/store"
)

func TestGitRemoteReadOnlyAlignment(t *testing.T) {
	if _, err := lookGit(); err != nil {
		t.Skip("git CLI not available")
	}
	forBackends(t, func(t *testing.T, cs *store.CentralStore) {
		base := startServer(t, cs)
		repo, rev, token := seedCommit(t, cs)
		name := repo.NSRef().Name
		ws := revision.NewWorkspace(repo)

		// Add a second branch "dev" and a tag "v1" on the seeded commit.
		if _, err := ws.SetRef("dev", store.RefBranch, rev.ID); err != nil {
			t.Fatalf("set dev: %v", err)
		}
		if _, err := ws.SetRef("v1", store.RefTag, rev.ID); err != nil {
			t.Fatalf("set tag: %v", err)
		}

		authURL := authInURL(base+"/api/v1/namespaces/"+name+".git", "x", token)

		// A plain working dir with us as `origin`.
		work := t.TempDir() + "/work"
		runGitEnv(t, "init", work)
		gitIn(t, work, "config", "user.email", "t@x")
		gitIn(t, work, "config", "user.name", "t")
		gitIn(t, work, "remote", "add", "origin", authURL)

		// ls-remote: HEAD + main + dev + refs/tags/v1 are advertised.
		out, err := runGitIn(work, "ls-remote", "origin")
		if err != nil {
			t.Fatalf("ls-remote: %v\n%s", err, out)
		}
		s := string(out)
		for _, want := range []string{"HEAD", "refs/heads/main", "refs/heads/dev", "refs/tags/v1"} {
			if !strings.Contains(s, want) {
				t.Fatalf("ls-remote missing %q:\n%s", want, s)
			}
		}

		// fetch: remote-tracking branches appear under origin/.
		if o, e := runGitIn(work, "fetch", "origin"); e != nil {
			t.Fatalf("fetch: %v\n%s", e, o)
		}
		br, _ := runGitIn(work, "branch", "-r")
		for _, want := range []string{"origin/main", "origin/dev"} {
			if !strings.Contains(string(br), want) {
				t.Fatalf("branch -r missing %q:\n%s", want, br)
			}
		}

		// checkout: a real working tree at origin/main has the seeded file + tag.
		gitIn(t, work, "checkout", "-b", "main", "origin/main")
		if _, err := os.Stat(filepath.Join(work, "a.txt")); err != nil {
			t.Fatalf("checkout origin/main missing a.txt: %v", err)
		}
		tags, _ := runGitIn(work, "tag")
		if !strings.Contains(string(tags), "v1") {
			t.Fatalf("tag v1 not fetched:\n%s", tags)
		}

		// log: the history is reachable and non-empty.
		lg, _ := runGitIn(work, "log", "--oneline", "origin/main")
		if strings.TrimSpace(string(lg)) == "" {
			t.Fatal("origin/main has no history")
		}
	})
}

// TestGitCloneDefaultBranch: a plain `git clone` checks out the repo's DEFAULT branch
// (HEAD), which Build sets to RepoMeta.DefaultBranch (falling back to main).
func TestGitCloneDefaultBranch(t *testing.T) {
	if _, err := lookGit(); err != nil {
		t.Skip("git CLI not available")
	}
	forBackends(t, func(t *testing.T, cs *store.CentralStore) {
		base := startServer(t, cs)
		repo, _, token := seedCommit(t, cs)
		authURL := authInURL(base+"/api/v1/namespaces/"+repo.NSRef().Name+".git", "x", token)
		dst := t.TempDir() + "/clone"
		runGitEnv(t, "clone", authURL, dst)
		// After clone, HEAD is on a local branch tracking origin's default (main).
		head, _ := runGitIn(dst, "rev-parse", "--abbrev-ref", "HEAD")
		if strings.TrimSpace(string(head)) != "main" {
			t.Fatalf("clone HEAD = %q, want main", strings.TrimSpace(string(head)))
		}
		if _, err := os.Stat(filepath.Join(dst, "a.txt")); err != nil {
			t.Fatalf("clone missing a.txt: %v", err)
		}
		_ = object.ID{}
	})
}
