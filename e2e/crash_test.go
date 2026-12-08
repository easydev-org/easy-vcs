package e2e

// Fault-injection tests: prove the store SURVIVES interruptions without corruption.
// Industrial means correct when things go wrong, not just on the happy path.

import (
	"bytes"
	"net/http"
	"testing"
	"time"

	"github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/revision"
	"github.com/easydev-org/easy-vcs/store"
	"github.com/easydev-org/easy-vcs/transfer"
)

func openStore(t *testing.T) *store.CentralStore {
	t.Helper()
	cs, err := store.OpenDriver(store.DriverConfig{Kind: store.KindSQLite, DSN: t.TempDir() + "/easy-vcs.db"})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return cs
}

func openSQLiteAt(t *testing.T, path string) *store.CentralStore {
	t.Helper()
	cs, err := store.OpenDriver(store.DriverConfig{Kind: store.KindSQLite, DSN: path})
	if err != nil {
		t.Fatalf("open sqlite %s: %v", path, err)
	}
	return cs
}

// TestRestartConsistency: commit, close, reopen the same DB file, Verify == 0 broken.
func TestRestartConsistency(t *testing.T) {
	path := t.TempDir() + "/easy-vcs.db"
	cs := openSQLiteAt(t, path)
	repo, _, _ := seedCommit(t, cs)
	ws := revision.NewWorkspace(repo)
	if _, _, err := ws.CommitFromChanges(object.ID{},
		[]revision.FileChangeSpec{{Path: "b.txt", Content: []byte("more\n")}}, "c2",
		store.Author{Name: "t"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	cs2 := openSQLiteAt(t, path)
	defer cs2.Close()
	res, err := revision.Verify(cs2)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if res.BrokenSnapshots != 0 || res.MissingObjects != 0 {
		t.Fatalf("corruption after restart: %+v", res)
	}
	if res.Revisions < 2 {
		t.Fatalf("expected >=2 revisions after restart, got %d", res.Revisions)
	}
}

// TestAbortedTransactionLeavesNoDebris: a rolled-back commit leaves nothing behind.
func TestAbortedTransactionLeavesNoDebris(t *testing.T) {
	cs := openStore(t)
	defer cs.Close()
	repo, _, _ := seedCommit(t, cs)
	before, _ := repo.ListRevisions()

	tx := repo.BeginTx()
	snap := &store.Snapshot{RevisionID: "ghost", TreeID: object.BlobID([]byte("t")),
		Description: "ghost", CommitTime: time.Now().UTC()}
	snap.RevisionHash = store.SnapshotHashFor(snap)
	if err := repo.PutSnapshotTx(tx, snap); err != nil {
		t.Fatal(err)
	}
	if err := repo.PutRevisionTx(tx, &store.Revision{ID: "ghost", Hash: snap.RevisionHash}); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()

	if _, err := repo.GetRevision("ghost"); err == nil {
		t.Fatal("rolled-back revision is still visible")
	}
	after, _ := repo.ListRevisions()
	if len(after) != len(before) {
		t.Fatalf("revision count changed by an aborted tx: %d -> %d", len(before), len(after))
	}
	res, err := revision.Verify(cs)
	if err != nil || res.BrokenSnapshots != 0 || res.MissingObjects != 0 {
		t.Fatalf("verify after aborted tx: res=%+v err=%v", res, err)
	}
}

// TestTruncatedPushRejected: a push whose bundle is cut mid-stream is rejected and
// moves no ref.
func TestTruncatedPushRejected(t *testing.T) {
	cs := openStore(t)
	defer cs.Close()
	base := startServer(t, cs)
	repo, rev, token := seedCommit(t, cs)
	name := repo.NSRef().Name

	ws := revision.NewWorkspace(repo)
	snap, rev2, err := ws.CommitFromChanges(rev.Hash,
		[]revision.FileChangeSpec{{Path: "c.txt", Content: []byte("x\n")}}, "c2",
		store.Author{Name: "t", Email: "t@x"}, "")
	if err != nil {
		t.Fatal(err)
	}
	b := buildBundle(t, repo, snap.RevisionHash)
	b.Refs = []*store.Ref{{Name: "broken", Kind: store.RefBranch, Target: rev2.ID}}
	payload, err := transfer.CompressBundle(b)
	if err != nil {
		t.Fatal(err)
	}
	torn := payload[:len(payload)/2]

	req, _ := http.NewRequest(http.MethodPost, base+"/api/v1/namespaces/"+name+"/push", bytes.NewReader(torn))
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("push request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode < 400 {
		t.Fatalf("truncated push should be rejected, got %d", resp.StatusCode)
	}
	if _, err := repo.GetRef("broken"); err == nil {
		t.Fatal("a truncated push moved/created a ref")
	}
	res, _ := revision.Verify(cs)
	if res.BrokenSnapshots != 0 || res.MissingObjects != 0 {
		t.Fatalf("verify after truncated push: %+v", res)
	}
}
