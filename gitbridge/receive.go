package gitbridge

// Receive: apply a git PUSH (git-receive-pack) to an easy-vcs repository.
//
// SUBSET ON PURPOSE. easy-vcs is a change-native, SINGLE-PARENT model with
// first-class conflict objects, so a raw git push maps only the cases that are
// faithful:
//
//   - a linear chain of commits (each 0 or 1 parent) — merge commits are rejected
//   - a FAST-FORWARD of an existing branch, or the creation of a new one — rewinds
//     and force are rejected
//
// Anything else is rejected with a clear error rather than silently flattened, so
// "git as a writer" round-trips honestly (push, then clone, gives back what you
// pushed). The caller (the server) holds the per-repo lock and does ACL/authz; this
// only does the object/revision work.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	gitobject "github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"

	evobject "github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/revision"
	"github.com/easydev-org/easy-vcs/store"
)

// ErrNonFastForward is returned when a push would rewind or rewrite a branch.
var ErrNonFastForward = errors.New("non-fast-forward: only fast-forward pushes are accepted")

// ErrMergeCommit is returned for a git merge commit (2+ parents), which the
// single-parent easy-vcs model does not map on a raw push.
var ErrMergeCommit = errors.New("merge commits are not accepted on git push; rebase and push a linear history")

// ImportPack applies ONE branch update from a received packfile.
//
// packReader is the packfile stream from the git-receive-pack request. branch is
// the short branch name (no refs/heads/). newTip is the pushed git tip;
// parentSnap is the easy-vcs snapshot the branch currently points at (zero for a
// new branch). expectedBase is the git hash that parentSnap exports as (the
// fast-forward base the client started from; empty when unknown/new branch). base
// is a git object store pre-seeded with the repo's current objects — REQUIRED so a
// THIN pack (deltas against objects the server already has, not in the pack) can be
// resolved. It writes the new commits as revisions, moves the ref, and returns the
// new easy-vcs revision id.
func ImportPack(ws *revision.Workspace, repo *store.Repo, branch string,
	packReader io.Reader, newTip plumbing.Hash, parentSnap evobject.ID,
	expectedBase string, base storer.EncodedObjectStorer, author store.Author) (string, error) {

	if base == nil {
		return "", fmt.Errorf("receive: a base object store is required (thin-pack resolution)")
	}
	sc := packfile.NewScanner(packReader)
	p, err := packfile.NewParserWithStorage(sc, base)
	if err != nil {
		return "", fmt.Errorf("pack parser: %w", err)
	}
	if _, err := p.Parse(); err != nil {
		return "", fmt.Errorf("parse pack: %w", err)
	}

	chain, err := linearChain(base, repo, newTip, expectedBase)
	if err != nil {
		return "", err
	}
	if len(chain) == 0 {
		return "", fmt.Errorf("push carries no new commits")
	}

	// FAST-FORWARD: when the branch already exists and we know its exported git
	// hash, the first new commit MUST sit directly on it, else this rewrites history.
	if expectedBase != "" {
		if fp := firstParent(chain[0]); fp != expectedBase {
			return "", ErrNonFastForward
		}
	}

	// Persist each commit as a revision, oldest-first.
	parentHash := parentSnap
	var tipRev string
	for _, c := range chain {
		treeID, terr := treeToEasyVCS(ws, c)
		if terr != nil {
			return "", terr
		}
		_, rev, cerr := ws.Commit(revision.CommitParams{
			Parents:     parentSet(parentHash),
			TreeID:      treeID,
			Description: c.Message,
			Author:      author,
		})
		if cerr != nil {
			return "", cerr
		}
		if err := repo.PutGitLink(rev.ID, c.Hash.String(), "refs/heads/"+branch, "receive"); err != nil {
			return "", err
		}
		parentHash = rev.Hash
		tipRev = rev.ID
	}
	if _, err := ws.SetRef(branch, store.RefBranch, tipRev); err != nil {
		return "", err
	}
	return tipRev, nil
}

// linearChain returns the pushed commits oldest→newest (last is newTip), stopping
// at the known fast-forward base or an already-imported commit. ErrMergeCommit on a
// 2-parent commit.
func linearChain(sto storer.EncodedObjectStorer, repo *store.Repo, newTip plumbing.Hash, base string) ([]*gitobject.Commit, error) {
	var chain []*gitobject.Commit
	seen := map[string]bool{}
	h := newTip
	for {
		if seen[h.String()] {
			return nil, fmt.Errorf("cycle in pushed history at %s", h)
		}
		seen[h.String()] = true
		// Reached the declared fast-forward base? stop (it is the branch tip).
		if base != "" && h.String() == base {
			break
		}
		// Already-imported commit? stop.
		if rev, err := repo.RevisionForGitCommit(h.String()); err == nil && rev != "" {
			break
		}
		c, err := gitobject.GetCommit(sto, h)
		if err != nil {
			// Not in the pack: the client only omits objects it believes the server
			// already has (from the receive info/refs advertisement). Treat it as the
			// fast-forward base and stop. (A lying/foreign push is still bounded: the
			// tree rebuild or the FF check rejects a mismatch.)
			break
		}
		if len(c.ParentHashes) > 1 {
			return nil, ErrMergeCommit
		}
		chain = append([]*gitobject.Commit{c}, chain...)
		if len(c.ParentHashes) == 0 {
			break
		}
		h = c.ParentHashes[0]
	}
	return chain, nil
}

func firstParent(c *gitobject.Commit) string {
	if c == nil || len(c.ParentHashes) == 0 {
		return ""
	}
	return c.ParentHashes[0].String()
}

// treeToEasyVCS materializes a git commit's tree to a temp dir (preserving exec
// bits + symlinks) and rebuilds it as an easy-vcs tree via the workspace.
func treeToEasyVCS(ws *revision.Workspace, c *gitobject.Commit) (evobject.ID, error) {
	tree, err := c.Tree()
	if err != nil {
		return evobject.ID{}, err
	}
	dir, err := os.MkdirTemp("", "easyvcs-recv-*")
	if err != nil {
		return evobject.ID{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := writeGitTree(tree, dir); err != nil {
		return evobject.ID{}, err
	}
	return ws.BuildTreeFromFS(dir)
}

// writeGitTree writes a git tree into dir, preserving exec bits and symlinks.
func writeGitTree(t *gitobject.Tree, dir string) error {
	for _, e := range t.Entries {
		full := filepath.Join(dir, e.Name)
		switch e.Mode {
		case filemode.Dir:
			if err := os.MkdirAll(full, 0o755); err != nil {
				return err
			}
			sub, err := t.Tree(e.Name)
			if err != nil {
				return err
			}
			if err := writeGitTree(sub, full); err != nil {
				return err
			}
		case filemode.Symlink:
			blob, err := t.File(e.Name)
			if err != nil {
				return err
			}
			target, err := blob.Contents()
			if err != nil {
				return err
			}
			_ = os.Remove(full)
			if err := os.Symlink(target, full); err != nil {
				return err
			}
		default:
			blob, err := t.File(e.Name)
			if err != nil {
				return err
			}
			data, err := blob.Contents()
			if err != nil {
				return err
			}
			perm := os.FileMode(0o644)
			if e.Mode == filemode.Executable {
				perm = 0o755
			}
			if err := os.WriteFile(full, []byte(data), perm); err != nil {
				return err
			}
			_ = os.Chmod(full, perm)
		}
	}
	return nil
}
