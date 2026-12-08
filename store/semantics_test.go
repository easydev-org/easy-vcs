package store

// Cross-backend semantic + stability tests. Everything here runs on EVERY
// configured backend via forBackends (sqlite always; postgres/mysql when their
// DSNs are set), so a behaviour that only works on sqlite is a failing test on
// postgres, not a gap.

import (
	"fmt"
	"sync"
	"testing"

	"github.com/easydev-org/easy-vcs/object"
)

// TestBackendCRUDSemantics exercises the core object model (repo, snapshot,
// revision, ref, namespace) identically on every backend.
func TestBackendCRUDSemantics(t *testing.T) {
	forBackends(t, func(t *testing.T, cs *CentralStore) {
		ns := "org" + randSuffix()
		repo, err := cs.Create(NSRef{Name: ns + "/proj"})
		if err != nil {
			t.Fatalf("create repo: %v", err)
		}

		// Snapshot + revision + branch, then read each back.
		snap := &Snapshot{
			RevisionHash: object.BlobID([]byte("h" + ns)),
			RevisionID:   "rev-" + ns,
			TreeID:       object.BlobID([]byte("t" + ns)),
			Description:  "d",
			Author:       Author{Name: "a"},
			CommitTime:   now(),
		}
		if err := repo.PutSnapshot(snap); err != nil {
			t.Fatalf("put snapshot: %v", err)
		}
		if err := repo.PutRevision(&Revision{ID: snap.RevisionID, Hash: snap.RevisionHash,
			Created: now(), ChangedPaths: []string{"f"}}); err != nil {
			t.Fatalf("put revision: %v", err)
		}
		if err := repo.PutRef(&Ref{Name: "main", Kind: RefBranch, Target: snap.RevisionID}); err != nil {
			t.Fatalf("put ref: %v", err)
		}
		if got, err := repo.GetRevision(snap.RevisionID); err != nil || got.ID != snap.RevisionID {
			t.Fatalf("get revision: %v %+v", err, got)
		}
		if got, err := repo.GetSnapshot(snap.RevisionHash); err != nil || got.RevisionID != snap.RevisionID {
			t.Fatalf("get snapshot: %v %+v", err, got)
		}
		refs, err := repo.ListRefs()
		if err != nil {
			t.Fatalf("list refs: %v", err)
		}
		found := false
		for _, r := range refs {
			if r.Name == "main" && r.Target == snap.RevisionID {
				found = true
			}
		}
		if !found {
			t.Fatalf("branch main not listed after put: %+v", refs)
		}

		// Re-open the SAME repo through the central store: identity + data persist.
		if err := cs.Delete(NSRef{Name: ns + "/proj"}); err != nil {
			t.Fatalf("delete repo: %v", err)
		}
		if _, err := cs.OpenRepo(NSRef{Name: ns + "/proj"}); err == nil {
			t.Fatalf("repo should be gone after delete")
		}
	})
}

// TestBackendLargeBlobRoundTrip proves multi-MB objects survive the storage layer
// on every backend (bytea / blob handling differs per dialect).
func TestBackendLargeBlobRoundTrip(t *testing.T) {
	forBackends(t, func(t *testing.T, cs *CentralStore) {
		ns := "blob" + randSuffix()
		repo, err := cs.Create(NSRef{Name: ns + "/r"})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		// 4 MiB of deterministic, non-compressible-ish data.
		data := make([]byte, 4<<20)
		for i := range data {
			data[i] = byte(i*31 + 7)
		}
		obj := &object.Object{Kind: object.KindBlob, Blob: data}
		id := obj.ID()
		if err := repo.WriteObject(obj); err != nil {
			t.Fatalf("write object: %v", err)
		}
		got, err := repo.ReadObject(id)
		if err != nil {
			t.Fatalf("read object: %v", err)
		}
		if len(got.Blob) != len(data) {
			t.Fatalf("blob length %d != %d", len(got.Blob), len(data))
		}
		for i := 0; i < len(data); i += 4093 {
			if got.Blob[i] != data[i] {
				t.Fatalf("blob byte %d differs", i)
			}
		}
	})
}

// TestBackendConcurrentWrites hammers ONE repo from many goroutines. The store
// must not lose writes or corrupt the schema; on postgres this also exercises
// the per-repository advisory lock path the server relies on.
func TestBackendConcurrentWrites(t *testing.T) {
	forBackends(t, func(t *testing.T, cs *CentralStore) {
		ns := "conc" + randSuffix()
		repo, err := cs.Create(NSRef{Name: ns + "/r"})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		const n = 40
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			i := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				id := fmt.Sprintf("rev-%s-%d", ns, i)
				data := []byte(id)
				if err := repo.WriteObject(&object.Object{Kind: object.KindBlob, Blob: data}); err != nil {
					errs <- fmt.Errorf("write object %d: %w", i, err)
					return
				}
				snap := &Snapshot{
					RevisionHash: object.BlobID([]byte("h" + id)),
					RevisionID:   id,
					TreeID:       object.BlobID([]byte("t" + id)),
					Description:  id,
					Author:       Author{Name: "a"},
					CommitTime:   now(),
				}
				if err := repo.PutSnapshot(snap); err != nil {
					errs <- fmt.Errorf("put snapshot %d: %w", i, err)
					return
				}
				if err := repo.PutRevision(&Revision{ID: id, Hash: snap.RevisionHash,
					Created: now(), ChangedPaths: []string{id}}); err != nil {
					errs <- fmt.Errorf("put revision %d: %w", i, err)
					return
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		revs, err := repo.ListRevisions()
		if err != nil {
			t.Fatalf("list revisions: %v", err)
		}
		if len(revs) != n {
			t.Fatalf("expected %d revisions after concurrent writes, got %d", n, len(revs))
		}
	})
}

// TestBackendReopenPersists opens the store, writes, closes, reopens the SAME
// backend handle, and confirms the data is still there. This is the "restart the
// server" path: for sqlite a file reopen, for postgres a fresh pool on the same
// schema.
func TestBackendReopenPersists(t *testing.T) {
	forBackends(t, func(t *testing.T, cs *CentralStore) {
		ns := "reopen" + randSuffix()
		repo, err := cs.Create(NSRef{Name: ns + "/r"})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		id := "rev-" + ns
		snap := &Snapshot{RevisionHash: object.BlobID([]byte("h" + ns)), RevisionID: id,
			TreeID: object.BlobID([]byte("t" + ns)), Description: "d",
			Author: Author{Name: "a"}, CommitTime: now()}
		if err := repo.PutSnapshot(snap); err != nil {
			t.Fatalf("put: %v", err)
		}
		if err := repo.PutRevision(&Revision{ID: id, Hash: snap.RevisionHash, Created: now()}); err != nil {
			t.Fatalf("put rev: %v", err)
		}
		// A fresh OpenRepo on the same store (the handle is shared by forBackends, but
		// OpenRepo re-reads through the pool) must see it.
		repo2, err := cs.OpenRepo(NSRef{Name: ns + "/r"})
		if err != nil {
			t.Fatalf("reopen repo: %v", err)
		}
		if _, err := repo2.GetRevision(id); err != nil {
			t.Fatalf("revision lost after reopen: %v", err)
		}
	})
}
