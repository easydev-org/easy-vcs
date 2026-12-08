package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/revision"
	"github.com/easydev-org/easy-vcs/server"
	"github.com/easydev-org/easy-vcs/store"
	"github.com/easydev-org/easy-vcs/transfer"
)

// startServer boots a REAL easy-vcs server on a real TCP loopback socket and
// returns its base URL. This is the whole point of the e2e suite: a real
// listener and a real http.Client, not httptest.NewRecorder.
func startServer(t *testing.T, cs *store.CentralStore) string {
	t.Helper()
	s := server.New(cs, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	hs := &http.Server{Handler: s.Router()}
	go func() { _ = hs.Serve(ln) }()
	t.Cleanup(func() {
		_ = hs.Close()
		_ = ln.Close()
	})
	base := "http://" + ln.Addr().String()
	// Wait until /healthz answers.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/api/v1/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return base
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("server did not become healthy")
	return ""
}

// seedCommit creates a public repo with one commit on `main` and returns it plus
// a write token (writes always require a token, even on an open instance).
func seedCommit(t *testing.T, cs *store.CentralStore) (*store.Repo, *store.Revision, string) {
	t.Helper()
	// A token's user owns the repo, so a push is authorized (public repos grant developer/read, not
	// push; ownership does). Single path segment: /namespaces/{ns} maps to ONE segment == the repo name.
	u, err := cs.CreateUser("u"+uniqueName(""), "U")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token := "tok" + uniqueName("")
	if _, err := cs.CreateToken(token, u.ID, "write"); err != nil {
		t.Fatalf("create token: %v", err)
	}
	name := "lib" + uniqueName("")
	repo, err := cs.Create(store.NSRef{Owner: u.ID, Name: name})
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	ws := revision.NewWorkspace(repo)
	_, rev, err := ws.CommitFromChanges(object.ID{},
		[]revision.FileChangeSpec{{Path: "a.txt", Content: []byte("hello\n")}},
		"init", store.Author{Name: "t", Email: "t@x"}, "")
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if _, err := ws.SetRef("main", store.RefBranch, rev.ID); err != nil {
		t.Fatalf("set ref: %v", err)
	}
	makePublic(t, repo)
	return repo, rev, token
}

func makePublic(t *testing.T, repo *store.Repo) {
	t.Helper()
	if err := repo.UpdateRepoMeta(store.RepoMeta{Visibility: "public", DefaultBranch: "main"}); err != nil {
		t.Fatalf("make public: %v", err)
	}
}

// TestHTTPProtocolE2E drives the engine protocol over a real socket: advertise,
// fetch, push (a new revision), and read the fetched bundle back. Runs on every
// available backend.
func TestHTTPProtocolE2E(t *testing.T) {
	forBackends(t, func(t *testing.T, cs *store.CentralStore) {
		base := startServer(t, cs)
		repo, rev, token := seedCommit(t, cs)
		repoName := repo.NSRef().Name // "<ns>/lib"

		// --- advertise ---
		advURL := fmt.Sprintf("%s/api/v1/namespaces/%s/advertise", base, repoName)
		body, code := postJSON(t, advURL, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("advertise: %d %s", code, body)
		}
		var adv struct {
			Repo    string            `json:"repo"`
			Changes []string          `json:"changes"`
			Refs    []json.RawMessage `json:"refs"`
		}
		if err := json.Unmarshal(body, &adv); err != nil {
			t.Fatalf("advertise decode: %v (%s)", err, body)
		}
		if len(adv.Refs) == 0 || len(adv.Changes) == 0 {
			t.Fatalf("advertise returned no refs/changes: %s", body)
		}

		// --- fetch: returns a bundle with the seeded revision + ref ---
		fetchURL := fmt.Sprintf("%s/api/v1/namespaces/%s/fetch", base, repoName)
		fb, code := postJSON(t, fetchURL, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("fetch: %d %s", code, fb)
		}
		bundle, err := transfer.UnmarshalBinary(fb)
		if err != nil {
			t.Fatalf("fetch bundle decode: %v", err)
		}
		if len(bundle.Revisions) == 0 || len(bundle.Refs) == 0 {
			t.Fatalf("fetch bundle empty: revisions=%d refs=%d", len(bundle.Revisions), len(bundle.Refs))
		}

		// --- push a NEW revision as a PRIVATE branch (public branches only change via a merged
		//     Revision Request, by design), then open and merge an RR onto main. ---
		ws := revision.NewWorkspace(repo)
		snap, rev2, err := ws.CommitFromChanges(rev.Hash,
			[]revision.FileChangeSpec{{Path: "b.txt", Content: []byte("second\n")}},
			"add b.txt", store.Author{Name: "t", Email: "t@x"}, "")
		if err != nil {
			t.Fatalf("commit2: %v", err)
		}
		pushBundle := buildBundle(t, repo, snap.RevisionHash)
		pushBundle.Refs = []*store.Ref{{Name: "feature", Kind: store.RefBranch, Target: rev2.ID}}
		payload, err := transfer.CompressBundle(pushBundle)
		if err != nil {
			t.Fatalf("compress: %v", err)
		}
		pushURL := fmt.Sprintf("%s/api/v1/namespaces/%s/push", base, repoName)
		req, _ := http.NewRequest(http.MethodPost, pushURL, bytes.NewReader(payload))
		req.Header.Set("Content-Encoding", "gzip")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("push: %v", err)
		}
		var pbuf bytes.Buffer
		_, _ = pbuf.ReadFrom(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("push private branch: %d %s", resp.StatusCode, pbuf.String())
		}

		// --- open an RR from the pushed snapshot onto main, then merge it ---
		rrURL := fmt.Sprintf("%s/api/v1/namespaces/%s/rr", base, repoName)
		rrBody := map[string]any{
			"source_snapshot": snap.RevisionHash.String(),
			"target_branch":   "main",
			"title":           "add b.txt",
		}
		rb, code := postJSONAuth(t, rrURL, rrBody, token)
		if code != http.StatusOK {
			t.Fatalf("rr create: %d %s", code, rb)
		}
		var rrResp struct {
			IID int `json:"iid"`
		}
		if err := json.Unmarshal(rb, &rrResp); err != nil || rrResp.IID == 0 {
			t.Fatalf("rr create decode: %v (%s)", err, rb)
		}
		mergeURL := fmt.Sprintf("%s/api/v1/namespaces/%s/rr/%d/merge", base, repoName, rrResp.IID)
		mb, code := postJSONAuth(t, mergeURL, map[string]any{}, token)
		if code != http.StatusOK {
			t.Fatalf("rr merge: %d %s", code, mb)
		}

		// --- after the merge, `main` must carry BOTH revisions: fetch returns >=2 ---
		fb2, code := postJSON(t, fetchURL, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("fetch after merge: %d %s", code, fb2)
		}
		bundle2, err := transfer.UnmarshalBinary(fb2)
		if err != nil {
			t.Fatalf("fetch2 decode: %v", err)
		}
		if len(bundle2.Revisions) < 2 {
			t.Fatalf("after merge, fetch has %d revisions, want >=2", len(bundle2.Revisions))
		}
	})
}

// TestGitCloneE2E clones the repo with the REAL git CLI over the real server, to
// prove git-as-a-package consumers work end to end. Skips when git is absent.
func TestGitCloneE2E(t *testing.T) {
	if _, err := lookGit(); err != nil {
		t.Skip("git CLI not available")
	}
	forBackends(t, func(t *testing.T, cs *store.CentralStore) {
		base := startServer(t, cs)
		repo, _, _ := seedCommit(t, cs)
		// Clone URL: /api/v1/namespaces/<ns>.git
		url := fmt.Sprintf("%s/api/v1/namespaces/%s.git", base, repo.NSRef().Name)
		dst := t.TempDir() + "/clone"
		out, err := runGit("clone", url, dst)
		if err != nil {
			t.Fatalf("git clone: %v\n%s", err, out)
		}
		if !fileExists(dst + "/a.txt") {
			t.Fatalf("clone missing a.txt")
		}
	})
}

// --- helpers ---

// buildBundle gathers a snapshot, its revision, and every reachable object into
// a transfer bundle (the same shape a real push sends).
func buildBundle(t *testing.T, repo *store.Repo, snapID object.ID) *transfer.Bundle {
	t.Helper()
	snap, err := repo.GetSnapshot(snapID)
	if err != nil {
		t.Fatalf("get snapshot: %v", err)
	}
	b := &transfer.Bundle{Version: transfer.Version, Repo: repo.NSRef()}
	b.Snapshots = append(b.Snapshots, snap)
	if rev, rerr := repo.GetRevision(snap.RevisionID); rerr == nil {
		b.Revisions = append(b.Revisions, rev)
	}
	seen := map[string]bool{}
	var walk func(id object.ID)
	walk = func(id object.ID) {
		if seen[id.String()] {
			return
		}
		seen[id.String()] = true
		o, rerr := repo.ReadObject(id)
		if rerr != nil {
			t.Fatalf("read object: %v", rerr)
		}
		payload, eerr := object.EncodeObject(o)
		if eerr != nil {
			t.Fatalf("encode object: %v", eerr)
		}
		b.Objects = append(b.Objects, transfer.ObjectRecord{Kind: o.Kind, Content: payload})
		if o.Kind == object.KindTree && o.Tree != nil {
			for _, e := range o.Tree.SortedEntries() {
				walk(e.ID)
			}
		}
	}
	walk(snap.TreeID)
	return b
}

func postJSON(t *testing.T, url string, body any) ([]byte, int) {
	t.Helper()
	return postJSONAuth(t, url, body, "")
}

func postJSONAuth(t *testing.T, url string, body any, token string) ([]byte, int) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req, _ := http.NewRequest(http.MethodPost, url, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return out.Bytes(), resp.StatusCode
}

func getJSON(t *testing.T, url string) ([]byte, int) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	var out bytes.Buffer
	_, _ = out.ReadFrom(resp.Body)
	return out.Bytes(), resp.StatusCode
}
