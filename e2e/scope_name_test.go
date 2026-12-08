package e2e

// Scope NAME-UNIQUENESS rule: a branch/tag NAME must be unique along the
// ancestor-descendant chain (root <-> ... <-> leaf), so a scope's projected view
// never contains two refs of one name. Crucially this is SYMMETRIC: a child
// taking a name blocks the parent too. Unrelated sibling scopes stay independent.

import (
	"strings"
	"testing"

	"github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/revision"
	"github.com/easydev-org/easy-vcs/store"
)

func TestScopeNameUniquenessOnChain(t *testing.T) {
	cs := openStore(t)
	defer cs.Close()
	repo, err := cs.Create(store.NSRef{Name: "mono" + uniqueName("")})
	if err != nil {
		t.Fatal(err)
	}
	ws := revision.NewWorkspace(repo)
	_, rev, err := ws.CommitFromChanges(object.ID{},
		[]revision.FileChangeSpec{{Path: "a/b/f.txt", Content: []byte("x\n")}},
		"init", store.Author{Name: "t"}, "")
	if err != nil {
		t.Fatal(err)
	}

	// Root takes "main".
	if _, err := ws.SetRef("main", store.RefBranch, rev.ID); err != nil {
		t.Fatalf("root main: %v", err)
	}
	// A child may NOT also take "main" (it is on the chain, root side).
	if _, err := ws.SetRefIn("a", "main", store.RefBranch, rev.ID); err == nil {
		t.Fatal("child scope 'a' should not be allowed to reuse root's 'main'")
	}
	// A deeper child may not either.
	if _, err := ws.SetRefIn("a/b", "main", store.RefBranch, rev.ID); err == nil {
		t.Fatal("scope 'a/b' should not be allowed to reuse root's 'main'")
	}

	// A NEW name taken by a CHILD...
	if _, err := ws.SetRefIn("a/b", "feat", store.RefBranch, rev.ID); err != nil {
		t.Fatalf("child feat should be allowed: %v", err)
	}
	// ...then blocks the PARENT and root (symmetric: the parent is limited by the
	// child here — this is the case the user chose to accept).
	if _, err := ws.SetRefIn("a", "feat", store.RefBranch, rev.ID); err == nil {
		t.Fatal("parent 'a' should not reuse a name already taken by child 'a/b'")
	}
	if _, err := ws.SetRef("feat", store.RefBranch, rev.ID); err == nil {
		t.Fatal("root should not reuse a name already taken by descendant 'a/b'")
	}

	// An UNRELATED sibling scope is independent: "sib" may use "feat".
	if _, err := ws.SetRefIn("sib", "feat", store.RefBranch, rev.ID); err != nil {
		t.Fatalf("sibling scope should be independent and allow 'feat': %v", err)
	}
	// And 'sib' may use "main"? NO — root's "main" projects into every scope, so it
	// must be blocked too (root is on sib's ancestor chain).
	if _, err := ws.SetRefIn("sib", "main", store.RefBranch, rev.ID); err == nil {
		t.Fatal("sibling 'sib' should still be blocked from root's 'main'")
	}

	// Updating the SAME ref in the SAME scope is allowed (move/lift), not a chain clash.
	if _, err := ws.SetRef("main", store.RefBranch, rev.ID); err != nil {
		t.Fatalf("re-setting root main should be allowed (update): %v", err)
	}

	// A projected view has no duplicate names: clone-level check via ListRefsIn.
	refs, err := repo.ListRefsIn("a", ws.HasDir("a"))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, r := range refs {
		seen[r.Name]++
	}
	for n, c := range seen {
		if c > 1 && !strings.HasPrefix(n, "@") {
			t.Fatalf("scope 'a' view has %d refs named %q (must be unique)", c, n)
		}
	}
}
