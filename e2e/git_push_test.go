package e2e

// git as a WRITER: a real `git push` over smart-HTTP creates easy-vcs revisions, and
// a subsequent `git clone` returns exactly what was pushed (linear, fast-forward,
// non-protected branch — the supported subset).

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/easydev-org/easy-vcs/store"
)

func TestGitPushLinearRoundTrip(t *testing.T) {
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
		gitIn(t, work, "checkout", "-b", "feature")
		if err := os.WriteFile(filepath.Join(work, "feature.txt"), []byte("from git\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, work, "add", ".")
		gitIn(t, work, "commit", "-m", "add feature.txt via git")
		runGitEnv(t, "-C", work, "push", "origin", "feature")

		// easy-vcs now has the branch as a real ref + the content as a revision.
		if _, err := repo.GetRef("feature"); err != nil {
			t.Fatalf("easy-vcs has no 'feature' ref after push: %v", err)
		}
		// Clone fresh and read the file back — content must match what was pushed.
		dst := t.TempDir() + "/clone2"
		runGitEnv(t, "clone", "--branch", "feature", authURL, dst)
		got, err := os.ReadFile(filepath.Join(dst, "feature.txt"))
		if err != nil {
			t.Fatalf("cloned feature.txt: %v", err)
		}
		if strings.TrimSpace(string(got)) != "from git" {
			t.Fatalf("cloned content = %q, want 'from git'", got)
		}
	})
}

// ---- real git CLI helpers ----

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	out, err := runGitIn(dir, args...)
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func runGitIn(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	return cmd.CombinedOutput()
}

func runGitEnv(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = gitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func gitEnv() []string {
	return append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x",
	)
}

// authInURL embeds user:token into an http URL for git's credential.
func authInURL(url, user, token string) string {
	if !strings.HasPrefix(url, "http") {
		return url
	}
	i := strings.Index(url, "://")
	return url[:i+3] + user + ":" + token + "@" + url[i+3:]
}
