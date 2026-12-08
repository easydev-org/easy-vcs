package e2e

// Executable-bit + symlink over the real HTTP API: propose a snapshot carrying an
// executable file and a symlink through POST .../snapshot (the proposal write
// path), then read the tree listing back and confirm the kinds. Proves mode and
// symlink survive the full server path (JSON FileOp -> tree v2 encoding).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/easydev-org/easy-vcs/store"
)

func TestCommitModeSymlinkHTTP(t *testing.T) {
	forBackends(t, func(t *testing.T, cs *store.CentralStore) {
		base := startServer(t, cs)
		repo, _ /*rev*/, token := seedCommit(t, cs)
		name := repo.NSRef().Name

		// Propose a snapshot with an executable file and a symlink.
		snapURL := fmt.Sprintf("%s/api/v1/namespaces/%s/snapshot", base, name)
		body := map[string]any{
			"message": "modes",
			"files": []map[string]any{
				{"path": "run.sh", "content": "#!/bin/sh\n", "mode": "755"},
				{"path": "data.txt", "content": "x\n"},
				{"path": "alias", "content": "data.txt", "symlink": true},
			},
		}
		raw, code := postJSONAuth(t, snapURL, body, token)
		if code != http.StatusOK {
			t.Fatalf("snapshot: %d %s", code, raw)
		}
		var sr struct {
			RevisionID string `json:"revision_id"`
		}
		if err := json.Unmarshal(raw, &sr); err != nil || sr.RevisionID == "" {
			t.Fatalf("snapshot decode: %v (%s)", err, raw)
		}

		// Read the tree of that revision and check the symlink + exec mode.
		listURL := fmt.Sprintf("%s/api/v1/namespaces/%s/tree?ref=%s", base, name, sr.RevisionID)
		tb, code := getJSON(t, listURL)
		if code != http.StatusOK {
			t.Fatalf("tree: %d %s", code, tb)
		}
		var tree struct {
			Entries []struct {
				Name string `json:"name"`
				Kind string `json:"kind"`
				Mode string `json:"mode"`
			} `json:"entries"`
		}
		if err := json.Unmarshal(tb, &tree); err != nil {
			t.Fatalf("tree decode: %v (%s)", err, tb)
		}
		var sawSymlink, sawExec bool
		for _, e := range tree.Entries {
			switch e.Name {
			case "alias":
				sawSymlink = e.Kind == "symlink"
			case "run.sh":
				sawExec = e.Mode == "755"
			}
		}
		if !sawSymlink {
			t.Fatalf("symlink not reported in tree listing: %s", tb)
		}
		if !sawExec {
			t.Fatalf("executable mode not reported in tree listing: %s", tb)
		}
	})
}
