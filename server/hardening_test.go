package server

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/revision"
	"github.com/easydev-org/easy-vcs/store"
	"github.com/easydev-org/easy-vcs/transfer"
)

// TestPushToEmptyServerNoDanglingRefs reproduces the CLI bug where pushing to
// an empty server sent refs without revisions: every ref target must resolve.
func TestPushToEmptyServerNoDanglingRefs(t *testing.T) {
	s := newTestServer(t, "secret")
	// Server store exists but has NO repo yet; create it empty (owned by tester).
	tester, _ := s.cs.GetUserByUsername("tester")
	repo, err := s.cs.Create(store.NSRef{Owner: tester.ID, Name: "team-app"})
	if err != nil {
		t.Fatal(err)
	}
	makePublic(t, repo)
	// Plain push-mechanics fixture: disable branch protection (see seedRepo).
	if err := repo.SetProtectedBranches(nil); err != nil {
		t.Fatal(err)
	}

	// Client-side repo with two revisions (simulated via a second store).
	home := t.TempDir()
	t.Setenv("EASY_VCS_HOME", home)
	cs2, err := store.OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	_ = cs2.SetWAL()
	src, err := cs2.Create(store.NSRef{Name: "team-app"})
	if err != nil {
		t.Fatal(err)
	}
	seed := seedIn(t, src)

	// Full bundle (server advertised nothing).
	b, err := transfer.Collect(src, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := transfer.CompressBundle(b)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team-app/push", bytes.NewReader(payload))
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("push to empty server: %d %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if n, _ := resp["applied"].(float64); int(n) != len(b.Revisions) {
		t.Fatalf("applied=%v want %d (no revisions may be skipped)", resp["applied"], len(b.Revisions))
	}

	// Every ref target must resolve to a stored revision (no dangling refs).
	// Pushed refs are PRIVATE to the caller, so view them as that user.
	dst, err := s.cs.OpenRepo(store.NSRef{Name: "team-app"})
	if err != nil {
		t.Fatal(err)
	}
	if u, uerr := s.cs.GetUserByUsername("tester"); uerr == nil {
		dst = dst.WithViewer(u.ID)
	}
	refs, err := dst.ListRefs()
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) == 0 {
		t.Fatal("no refs landed")
	}
	for _, rf := range refs {
		if _, err := dst.GetRevision(rf.Target); err != nil {
			t.Fatalf("dangling ref %s -> %s: %v", rf.Name, rf.Target, err)
		}
	}
	_ = seed
}

// TestPushAcceptsForeignAuthorSnapshot locks in the decision that the server
// authorizes the ACTION (a token may push to this repo/branch) and does NOT
// validate content: a pushed NEW snapshot authored by someone other than the
// caller must be accepted (like git, which never checks your commit's author).
func TestPushAcceptsForeignAuthorSnapshot(t *testing.T) {
	s := newTestServer(t, "secret") // registers user "tester" + token "secret"
	tester, _ := s.cs.GetUserByUsername("tester")
	repo, err := s.cs.Create(store.NSRef{Owner: tester.ID, Name: "team-app"})
	if err != nil {
		t.Fatal(err)
	}
	makePublic(t, repo)
	if err := repo.SetProtectedBranches(nil); err != nil {
		t.Fatal(err)
	}
	// Client-side repo whose single snapshot is authored by SOMEONE ELSE.
	home := t.TempDir()
	t.Setenv("EASY_VCS_HOME", home)
	cs2, err := store.OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	_ = cs2.SetWAL()
	src, err := cs2.Create(store.NSRef{Name: "team-app"})
	if err != nil {
		t.Fatal(err)
	}
	ws := revision.NewWorkspace(src)
	_, rev, err := ws.CommitFromChanges(object.ID{},
		[]revision.FileChangeSpec{{Path: "a.txt", Content: []byte("hi\n")}},
		"c1", store.Author{Name: "someone-else"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ws.SetRef("main", store.RefBranch, rev.ID); err != nil {
		t.Fatal(err)
	}
	b, err := transfer.Collect(src, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := transfer.CompressBundle(b)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team-app/push", bytes.NewReader(payload))
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("push of a foreign-author snapshot must be allowed (server checks the action, not content): got %d %s", rec.Code, rec.Body.String())
	}
}

// seedIn seeds a repo with two revisions and a main branch (server-side
// helper variant operating on an arbitrary repo handle).
func seedIn(t *testing.T, repo *store.Repo) string {
	t.Helper()
	ws := revision.NewWorkspace(repo)
	_, rev1, err := ws.CommitFromChanges(object.ID{}, []revision.FileChangeSpec{{Path: "a.txt", Content: []byte("hi\n")}}, "c1", store.Author{Name: "t"}, "")
	if err != nil {
		t.Fatal(err)
	}
	snap1, _ := ws.GetSnapshot(rev1.Hash)
	if _, _, err := ws.CommitFromChanges(snap1.RevisionHash, []revision.FileChangeSpec{{Path: "b.txt", Content: []byte("b\n")}}, "c2", store.Author{Name: "t"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.SetRef("main", store.RefBranch, rev1.ID); err != nil {
		t.Fatal(err)
	}
	return rev1.ID
}

// TestPrivateRepoTokenPull verifies the read path carries the remote token:
// a private repo rejects an anonymous pull but allows a token-holding member.
func TestPrivateRepoTokenPull(t *testing.T) {
	s := newTestServer(t, "secret")
	seedRepo(t, s)
	repo, _ := s.cs.OpenRepo(store.NSRef{Name: "team-app"})
	if err := repo.UpdateRepoMeta(store.RepoMeta{Visibility: "private", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team-app/advertise", bytes.NewReader([]byte(`{}`)))
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous advertise on private repo should be 401/403, got %d", rec.Code)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team-app/advertise", bytes.NewReader([]byte(`{}`)))
	req2.Header.Set("Authorization", "Bearer secret")
	rec2 := httptest.NewRecorder()
	s.Router().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("member advertise on private repo should be 200, got %d %s", rec2.Code, rec2.Body.String())
	}
}

// TestNonOwnerPushDenied verifies a user with no grant on a repo cannot push.
func TestNonOwnerPushDenied(t *testing.T) {
	s := newTestServer(t, "secret")
	seedRepo(t, s)
	// A second user with no role on team/app.
	intruder, err := s.cs.CreateUser("intruder", "Intruder")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.cs.CreateToken("intruder-token", intruder.ID, "write"); err != nil {
		t.Fatal(err)
	}

	repo, _ := s.cs.OpenRepo(store.NSRef{Name: "team-app"})
	revs, _ := repo.ListRevisions()
	b := &transfer.Bundle{Version: transfer.Version, Repo: repo.NSRef(), Revisions: revs,
		Refs: []*store.Ref{{Name: "mydraft", Kind: store.RefBranch, Target: revs[0].ID}}}
	payload, _ := transfer.CompressBundle(b)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team-app/push", bytes.NewReader(payload))
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Authorization", "Bearer intruder-token")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-owner push should be 403, got %d %s", rec.Code, rec.Body.String())
	}
}

// TestOwnerCanPush verifies the namespace owner can push.
func TestOwnerCanPush(t *testing.T) {
	s := newTestServer(t, "secret")
	seedRepo(t, s)
	repo, _ := s.cs.OpenRepo(store.NSRef{Name: "team-app"})
	revs, _ := repo.ListRevisions()
	b := &transfer.Bundle{Version: transfer.Version, Repo: repo.NSRef(), Revisions: revs,
		Refs: []*store.Ref{{Name: "mydraft", Kind: store.RefBranch, Target: revs[0].ID}}}
	payload, _ := transfer.CompressBundle(b)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team-app/push", bytes.NewReader(payload))
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner push should be 200, got %d %s", rec.Code, rec.Body.String())
	}
}

// TestReadLevelTokenStillPushesAsOwner verifies token level no longer gates
// authorization (the ROLE does): a read-level token held by the owner is
// accepted, since authorization is role-based, not token-level.
func TestReadLevelTokenStillPushesAsOwner(t *testing.T) {
	s := newTestServer(t, "secret")
	seedRepo(t, s)
	u, _ := s.cs.GetUserByUsername("tester")
	if _, err := s.cs.CreateToken("reader", u.ID, "read"); err != nil {
		t.Fatal(err)
	}
	repo, _ := s.cs.OpenRepo(store.NSRef{Name: "team-app"})
	revs, _ := repo.ListRevisions()
	b := &transfer.Bundle{Version: transfer.Version, Repo: repo.NSRef(), Revisions: revs,
		Refs: []*store.Ref{{Name: "mydraft", Kind: store.RefBranch, Target: revs[0].ID}}}
	payload, _ := transfer.CompressBundle(b)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team-app/push", bytes.NewReader(payload))
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Authorization", "Bearer reader")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner with read-level token should push (role-based), got %d %s", rec.Code, rec.Body.String())
	}
}

// TestMirrorRepoRejectsPush verifies read-only mirror repos reject pushes.
func TestMirrorRepoRejectsPush(t *testing.T) {
	s := newTestServer(t, "secret")
	seedRepo(t, s)
	repo, _ := s.cs.OpenRepo(store.NSRef{Name: "team-app"})
	if err := repo.UpdateMirrorMeta(store.RepoMeta{Kind: "mirror"}); err != nil {
		t.Fatal(err)
	}
	if !repo.IsMirror() {
		t.Fatal("repo should be a mirror")
	}
	revs, _ := repo.ListRevisions()
	b := &transfer.Bundle{Version: transfer.Version, Repo: repo.NSRef(), Revisions: revs,
		Refs: []*store.Ref{{Name: "mydraft", Kind: store.RefBranch, Target: revs[0].ID}}}
	payload, _ := transfer.CompressBundle(b)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team-app/push", bytes.NewReader(payload))
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("mirror push should be 403, got %d %s", rec.Code, rec.Body.String())
	}
}

// TestPushBodyLimit verifies oversized request bodies are rejected with 413.
func TestPushBodyLimit(t *testing.T) {
	s := newTestServer(t, "secret")
	seedRepo(t, s)
	s.SetMaxBody(1024)

	// A body whose decompressed size exceeds the limit after the wire bytes
	// are capped: send an uncompressed JSON bundle larger than the cap so the
	// MaxBytesReader trips mid-read.
	big := bytes.Repeat([]byte(" "), 8192)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team-app/push", bytes.NewReader(big))
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized push should be 413, got %d %s", rec.Code, rec.Body.String())
	}
}

// TestConcurrentPushOneFastForward verifies two concurrent pushes to the same
// branch serialize: both succeed in order (the second sees the first's refs
// and must itself be a fast-forward) or one is rejected — but the store must
// never end up with a dangling ref or interleaved partial state.
func TestConcurrentPushOneFastForward(t *testing.T) {
	s := newTestServer(t, "secret")
	seedRepo(t, s)
	repo, _ := s.cs.OpenRepo(store.NSRef{Name: "team-app"})
	revs, _ := repo.ListRevisions()
	var childID string
	for _, r := range revs {
		snap, _ := repo.GetSnapshot(r.Hash)
		if len(snap.Parents) > 0 {
			childID = r.ID
		}
	}
	// Push a PRIVATE branch (created by the push, owned by the caller): a public
	// branch would be RR-only.
	b := &transfer.Bundle{Version: transfer.Version, Repo: repo.NSRef(), Revisions: revs,
		Refs: []*store.Ref{{Name: "concurrent-draft", Kind: store.RefBranch, Target: childID}}}
	payload, _ := transfer.CompressBundle(b)

	var wg sync.WaitGroup
	codes := make([]int, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team-app/push", bytes.NewReader(payload))
			req.Header.Set("Content-Encoding", "gzip")
			req.Header.Set("Authorization", "Bearer secret")
			rec := httptest.NewRecorder()
			s.Router().ServeHTTP(rec, req)
			codes[i] = rec.Code
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("identical concurrent push %d should be idempotent-200, got %d", i, c)
		}
	}
	// Ref still resolves after the storm (viewed as its owner).
	ownerRepo := repo
	if u, uerr := s.cs.GetUserByUsername("tester"); uerr == nil {
		ownerRepo = repo.WithViewer(u.ID)
	}
	final, err := ownerRepo.GetRef("concurrent-draft")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.GetRevision(final.Target); err != nil {
		t.Fatalf("dangling ref after concurrent pushes: %v", err)
	}
}

// TestAuditIPNotSpoofed verifies X-Forwarded-For is ignored without
// EASY_VCS_TRUSTED_PROXY (the socket address is recorded instead).
func TestAuditIPNotSpoofed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("EASY_VCS_HOME", home)
	cs, err := store.OpenDefault()
	if err != nil {
		t.Fatal(err)
	}
	_ = cs.SetWAL()
	sink := &mockSink{}
	s := New(cs, sink)
	seedRepo(t, s)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/namespaces/team-app/advertise", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("advertise: %d", rec.Code)
	}
	if len(sink.events) == 0 {
		t.Fatal("no audit event")
	}
	if sink.events[0].IP == "1.2.3.4" {
		t.Fatal("X-Forwarded-For must not be trusted without EASY_VCS_TRUSTED_PROXY")
	}
}

// TestDecodeBundleBodyLargeCompressed guards the regression where the gzip
// decoder was wrapped in a LimitReader of the SAME size as the body limit: a
// compressed bundle LARGER than the limit (possible because the limit counts
// compressed bytes, while a highly-compressed frame can inflate far beyond it)
// was truncated mid-stream ("unexpected EOF"). The decode must succeed for a
// multi-MiB compressed bundle.
func TestDecodeBundleBodyLargeCompressed(t *testing.T) {
	b := transfer.Bundle{}
	for i := 0; i < 4000; i++ {
		buf := make([]byte, 4096)
		if _, err := rand.Read(buf); err != nil {
			t.Fatal(err)
		}
		b.Objects = append(b.Objects, transfer.ObjectRecord{
			Kind:    object.KindBlob,
			Content: buf,
		})
	}
	payload, err := transfer.CompressBundle(&b)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) <= 1<<20 {
		t.Fatalf("fixture compressed to %d bytes; need > 1 MiB to exercise the bug", len(payload))
	}
	req := httptest.NewRequest(http.MethodPost, "/push", bytes.NewReader(payload))
	req.Header.Set("Content-Encoding", "gzip")
	got, err := decodeBundleBody(req)
	if err != nil {
		t.Fatalf("decodeBundleBody failed on a %d-byte compressed bundle: %v", len(payload), err)
	}
	if len(got.Objects) != len(b.Objects) {
		t.Fatalf("decoded %d objects, want %d", len(got.Objects), len(b.Objects))
	}
}
