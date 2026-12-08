package e2e

// The git interface is READ-ONLY. Every git WRITE entry point must be forbidden:
//   - the receive-pack ref advertisement (info/refs?service=git-receive-pack)
//   - the receive-pack POST itself (git-receive-pack)
// A `git push` to easy-vcs must fail, and never create/move a ref.

import (
	"net/http"
	"os"
	"testing"

	"github.com/easydev-org/easy-vcs/store"
)

func TestGitPushForbidden(t *testing.T) {
	forBackends(t, func(t *testing.T, cs *store.CentralStore) {
		base := startServer(t, cs)
		repo, _, token := seedCommit(t, cs)
		gitURL := base + "/api/v1/namespaces/" + repo.NSRef().Name + ".git"

		// 1) receive-pack advertisement must be forbidden (not advertise refs).
		req, _ := http.NewRequest("GET", gitURL+"/info/refs?service=git-receive-pack", nil)
		req.SetBasicAuth("x", token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("info/refs receive-pack: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("receive-pack advertisement should be 403, got %d", resp.StatusCode)
		}

		// 2) the receive-pack POST must be forbidden.
		req2, _ := http.NewRequest("POST", gitURL+"/git-receive-pack", nil)
		req2.SetBasicAuth("x", token)
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			t.Fatalf("git-receive-pack POST: %v", err)
		}
		resp2.Body.Close()
		if resp2.StatusCode != http.StatusForbidden {
			t.Fatalf("git-receive-pack POST should be 403, got %d", resp2.StatusCode)
		}

		// 3) a real `git push` must fail (if git is available).
		if _, gerr := lookGit(); gerr == nil {
			work := t.TempDir() + "/w"
			authURL := authInURL(gitURL, "x", token)
			runGitEnv(t, "clone", authURL, work)
			gitIn(t, work, "config", "user.email", "t@x")
			gitIn(t, work, "config", "user.name", "t")
			gitIn(t, work, "checkout", "-b", "feature")
			writeTxt(t, work+"/f.txt", "x\n")
			gitIn(t, work, "add", ".")
			gitIn(t, work, "commit", "-m", "c")
			if out, perr := runGitIn(work, "push", "origin", "feature"); perr == nil {
				t.Fatalf("git push must be forbidden, but it succeeded:\n%s", out)
			}
			if _, rerr := repo.GetRef("feature"); rerr == nil {
				t.Fatal("a forbidden push created a ref")
			}
		}
	})
}

func writeTxt(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
