package server

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/storer"

	"github.com/easydev-org/easy-vcs/gitbridge"
	"github.com/easydev-org/easy-vcs/gitserver"
	"github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/revision"
	"github.com/easydev-org/easy-vcs/store"
)

// isGitHTTPPath reports whether the request targets the git smart-HTTP
// endpoints (info/refs, git-upload-pack, git-receive-pack), which need a
// 401+WWW-Authenticate (not 403) so the git CLI retries with credentials.
func isGitHTTPPath(path string) bool {
	return strings.HasSuffix(path, "/info/refs") ||
		strings.HasSuffix(path, "/git-upload-pack") ||
		strings.HasSuffix(path, "/git-receive-pack")
}

// gitHandler serves the git smart-HTTP protocol for a repository, INCLUDING a
// subdirectory. Clone/fetch (upload-pack) works at the root and at any subdir
// scope; push (receive-pack) is root-only and DOES NOT map merge/force (see
// gitbridge.ImportPack).
func (s *Server) gitHandler(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/")
	parts := strings.SplitN(trimmed, "/", 2)
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	r.SetPathValue("ns", strings.TrimSuffix(parts[0], ".git"))
	rest := parts[1]

	// Go module vanity for a SUBDIRECTORY: `.../{ns}/pkg-a?go-get=1`.
	if r.URL.Query().Get("go-get") == "1" {
		host := r.Host
		path := "/api/v1/namespaces/" + parts[0] + "/" + strings.Trim(rest, "/")
		path = strings.TrimSuffix(path, ".git")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!DOCTYPE html><html><head><meta name="go-import" content="%s%s git http://%s%s"></head><body>easyvcs</body></html>`,
			host, path, host, path)
		return
	}

	rest = strings.TrimPrefix(rest, "/")
	var sub string
	isInfoRefs, isUpload, isReceive := false, false, false
	switch {
	case strings.HasSuffix(rest, "info/refs"):
		sub = strings.TrimSuffix(rest, "info/refs")
		isInfoRefs = true
	case strings.HasSuffix(rest, "git-upload-pack"):
		sub = strings.TrimSuffix(rest, "git-upload-pack")
		isUpload = true
	case strings.HasSuffix(rest, "git-receive-pack"):
		sub = strings.TrimSuffix(rest, "git-receive-pack")
		isReceive = true
	default:
		http.NotFound(w, r)
		return
	}
	sub = strings.TrimSuffix(strings.Trim(sub, "/"), ".git")

	// A receive-pack request (POST, or info/refs with service=git-receive-pack) is a
	// WRITE and needs push access; everything else is a read.
	wantReceive := isReceive || (isInfoRefs && r.URL.Query().Get("service") == "git-receive-pack")
	write := wantReceive && !isInfoRefs

	s.requireRepoAccess(write, func(w http.ResponseWriter, r *http.Request) {
		repo, ok := s.repo(w, r)
		if !ok {
			return
		}
		if wantReceive && sub != "" {
			writeErr(w, http.StatusBadRequest,
				errText("git push to a subdirectory scope is not supported; push to the repository root"))
			return
		}
		ws := revision.NewWorkspace(repo)
		sto, err := gitserver.Build(ws, repo, sub)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		g := gitserver.New(sto)
		switch {
		case isInfoRefs && wantReceive:
			g.ReceiveInfoRefs(w, r)
		case isInfoRefs:
			g.InfoRefs(w, r)
		case isUpload:
			g.UploadPack(w, r)
		case isReceive:
			s.handleReceivePack(w, r, repo, ws, sto)
		}
	})(w, r)
}

// handleReceivePack applies a git push. SUBSET: fast-forward updates of branch refs
// with LINEAR history only (see gitbridge.ImportPack). Merge commits, rewinds/force,
// deletes, and tags are refused with a clear error. The write runs under the
// per-repo lock so it is atomic with respect to other writers.
func (s *Server) handleReceivePack(w http.ResponseWriter, r *http.Request, repo *store.Repo,
	ws *revision.Workspace, baseSto storer.EncodedObjectStorer) {
	req := packp.NewReferenceUpdateRequest()
	if err := req.Decode(r.Body); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("decode receive-pack request: %w", err))
		return
	}
	defer func() {
		if req.Packfile != nil {
			_ = req.Packfile.Close()
		}
	}()
	if len(req.Commands) == 0 {
		writeErr(w, http.StatusBadRequest, errText("no ref updates in push"))
		return
	}

	protected := map[string]bool{}
	if names, perr := repo.ProtectedBranches(); perr == nil {
		for _, n := range names {
			protected[n] = true
		}
	}
	tk := tokenFrom(r.Context())
	author := s.callerAuthor(tk)

	// Validate every command up front; refuse the whole push on any unsupported one.
	for _, c := range req.Commands {
		name := c.Name.String()
		if len(c.New) == 0 || c.New == plumbing.ZeroHash {
			writeErr(w, http.StatusBadRequest, errText("ref deletion is not supported"))
			return
		}
		if !strings.HasPrefix(name, "refs/heads/") {
			writeErr(w, http.StatusBadRequest,
				fmt.Errorf("only branch refs may be pushed (got %s; tags and other refs are not supported)", name))
			return
		}
		branch := strings.TrimPrefix(name, "refs/heads/")
		if protected[branch] {
			writeErr(w, http.StatusForbidden,
				fmt.Errorf("branch %q is protected: it changes only through a merged Revision Request", branch))
			return
		}
	}

	lockErr := s.withRepoLock(repo, func() error {
		for _, c := range req.Commands {
			branch := strings.TrimPrefix(c.Name.String(), "refs/heads/")
			var parentSnap object.ID
			base := ""
			if cur, gerr := repo.GetRef(branch); gerr == nil && cur != nil && cur.Target != "" {
				if rev, rerr := repo.GetRevision(cur.Target); rerr == nil {
					parentSnap = rev.Hash
				}
				if gh, herr := repo.GitCommitForRevision(cur.Target); herr == nil {
					base = gh
				}
			}
			if _, err := gitbridge.ImportPack(ws, repo, branch, req.Packfile, c.New,
				parentSnap, base, baseSto, author); err != nil {
				return err
			}
		}
		return nil
	})
	if lockErr != nil {
		writeErr(w, http.StatusConflict, lockErr)
		return
	}

	// Success: proper report-status (sideband-wrapped when the client negotiated it).
	rs := packp.NewReportStatus()
	rs.UnpackStatus = "ok"
	for _, c := range req.Commands {
		rs.CommandStatuses = append(rs.CommandStatuses, &packp.CommandStatus{
			ReferenceName: c.Name, Status: "ok",
		})
	}
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	w.WriteHeader(http.StatusOK)
	if req.Capabilities != nil && req.Capabilities.Supports(capability.Sideband64k) {
		var buf bytes.Buffer
		_ = rs.Encode(&buf)
		sidebandWrite(w, buf.Bytes())
	} else {
		_ = rs.Encode(w)
	}
}

// sidebandWrite multiplexes data on channel 1 (side-band-64k), then flushes.
func sidebandWrite(w http.ResponseWriter, data []byte) {
	enc := pktline.NewEncoder(w)
	const max = 65515 // 64k minus the 1-byte channel + pktline header
	for len(data) > 0 {
		n := len(data)
		if n > max {
			n = max
		}
		chunk := append([]byte{1}, data[:n]...)
		if err := enc.Encode(chunk); err != nil {
			return
		}
		data = data[n:]
	}
	_ = enc.Flush()
}

