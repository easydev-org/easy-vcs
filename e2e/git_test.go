package e2e

import (
	"os"
	"os/exec"
)

// lookGit reports whether the git CLI is on PATH (the git-clone e2e needs it).
func lookGit() (string, error) { return exec.LookPath("git") }

// runGit runs a git subcommand and returns combined output.
func runGit(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x",
	)
	return cmd.CombinedOutput()
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
