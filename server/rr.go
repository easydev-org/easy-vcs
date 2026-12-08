package server

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/rr"
	"github.com/easydev-org/easy-vcs/store"
	"github.com/easydev-org/easy-vcs/transfer"
)

// Revision Request endpoints. Unlike a git merge request (a mutable branch
// pointer), an RR pins a content-addressed snapshot; the review never drifts.

// canPropose reports whether the caller may open/update a request. Writing a
// request always requires a credential; developer+ (or an open instance for dev
// ergonomics) may propose.
func (s *Server) canPropose(rref store.NSRef, tk *store.Token) bool {
	if tk == nil {
		return false
	}
	role, err := s.cs.RoleOfRef(rref, userIDVal(tk))
	if err == nil && role.CanPropose() {
		return true
	}
	return s.cs.IsOpenInstance()
}

// canMerge reports whether the caller may merge a request (owner/maintainer).
func (s *Server) canMerge(rref store.NSRef, tk *store.Token) bool {
	role, err := s.cs.RoleOfRef(rref, userIDVal(tk))
	if err == nil && role.CanMerge() {
		return true
	}
	return s.cs.IsOpenInstance()
}

// callerAuthor builds the store.Author to attribute a server-side commit to the
// authenticated caller: the username resolved from the token. An anonymous
// caller (open instance / no token) is attributed to "anonymous". The Session
// is left empty here (a caller may supply it; the server does not invent one).
func (s *Server) callerAuthor(tk *store.Token) store.Author {
	if tk == nil {
		return store.Author{Name: "anonymous"}
	}
	u, err := s.cs.GetUser(tk.UserID)
	if err != nil || u.Username == "" {
		return store.Author{Name: "anonymous"}
	}
	return store.Author{Name: u.Username, Email: u.Username + "@easyvcs"}
}

// requirePropose guards a request-mutating handler with the propose capability.
func (s *Server) requirePropose(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, s.maxBody)
		r = s.stashIdentity(r)
		tk, ok := s.authenticate(r)
		if !ok {
			s.auditDenied(r, nil, "bad token")
			writeErr(w, http.StatusUnauthorized, errors.New("unauthorized: missing or invalid token"))
			return
		}
		if tk == nil {
			// Mutating a request always requires a credential.
			s.auditDenied(r, nil, "anonymous propose")
			writeErr(w, http.StatusUnauthorized, errors.New("unauthorized: propose requires a token"))
			return
		}
		rref := store.NSRef{Name: nsRefName(r)}
		if !s.canProposeReq(r, rref, tk) {
			s.auditDenied(r, tk, "no propose access")
			writeErr(w, http.StatusForbidden, fmt.Errorf("forbidden: no propose access to %s", rref))
			return
		}
		next(w, r.WithContext(withToken(r.Context(), tk)))
	}
}

// requireMerge guards a merge handler with the merge capability.
// requireMaintain gates an endpoint to owner OR maintainer (CanMerge): the
// everyday maintenance surface (tags, protection, mirrors, branch sync, public
// branches, import). Deleting a namespace / changing visibility stays owner-only.
func (s *Server) requireMaintain(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, s.maxBody)
		r = s.stashIdentity(r)
		tk, ok := s.authenticate(r)
		if !ok {
			s.auditDenied(r, nil, "bad token")
			writeErr(w, http.StatusUnauthorized, errors.New("unauthorized: missing or invalid token"))
			return
		}
		// An anonymous caller has no role: 401 (a token is required), matching
		// the write-gate semantics (not a 403, which means "authenticated but
		// not allowed").
		if tk == nil {
			s.auditDenied(r, nil, "anonymous maintain")
			writeErr(w, http.StatusUnauthorized, errors.New("unauthorized: a token is required"))
			return
		}
		rref := store.NSRef{Name: nsRefName(r)}
		if !s.canMergeReq(r, rref, tk) {
			s.auditDenied(r, tk, "no maintain access")
			writeErr(w, http.StatusForbidden, fmt.Errorf("forbidden: no maintain access to %s", rref))
			return
		}
		next(w, r.WithContext(withToken(r.Context(), tk)))
	}
}

func (s *Server) requireMerge(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, s.maxBody)
		r = s.stashIdentity(r)
		tk, ok := s.authenticate(r)
		if !ok {
			s.auditDenied(r, nil, "bad token")
			writeErr(w, http.StatusUnauthorized, errors.New("unauthorized: missing or invalid token"))
			return
		}
		rref := store.NSRef{Name: nsRefName(r)}
		if !s.canMergeReq(r, rref, tk) {
			s.auditDenied(r, tk, "no merge access")
			writeErr(w, http.StatusForbidden, fmt.Errorf("forbidden: no merge access to %s", rref))
			return
		}
		next(w, r.WithContext(withToken(r.Context(), tk)))
	}
}

// mountRR registers the Revision Request routes on mux.
func (s *Server) mountRR(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/namespaces/{ns}/rr", s.requirePropose(s.handleRRCreate))
	mux.HandleFunc("POST /api/v1/namespaces/{ns}/rr/objects", s.requirePropose(s.handleRRObjects))
	mux.HandleFunc("GET /api/v1/namespaces/{ns}/rr", s.requireRepoAccess(false, s.handleRRList))
	mux.HandleFunc("GET /api/v1/namespaces/{ns}/rr/{iid}", s.requireRepoAccess(false, s.handleRRGet))
	mux.HandleFunc("GET /api/v1/namespaces/{ns}/rr/{iid}/diff", s.requireRepoAccess(false, s.handleRRDiff))
	mux.HandleFunc("POST /api/v1/namespaces/{ns}/rr/{iid}/update", s.requirePropose(s.handleRRUpdate))
	mux.HandleFunc("POST /api/v1/namespaces/{ns}/rr/{iid}/review", s.requirePropose(s.handleRRReview))
	mux.HandleFunc("POST /api/v1/namespaces/{ns}/rr/{iid}/comment", s.requirePropose(s.handleRRComment))
	mux.HandleFunc("POST /api/v1/namespaces/{ns}/rr/{iid}/resolve", s.requirePropose(s.handleRRResolve))
	mux.HandleFunc("POST /api/v1/namespaces/{ns}/rr/{iid}/merge", s.requireMerge(s.handleRRMerge))
	mux.HandleFunc("POST /api/v1/namespaces/{ns}/rr/{iid}/close", s.requireMerge(s.handleRRClose))
}

// rrService opens the RR service for the request's repo.
func (s *Server) rrService(w http.ResponseWriter, r *http.Request) (*rr.Service, *store.Repo, bool) {
	repo, ok := s.repo(w, r)
	if !ok {
		return nil, nil, false
	}
	return rr.New(s.cs, repo), repo, true
}

// rrIID parses the {iid} path value.
func rrIID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	iid, err := strconv.ParseInt(r.PathValue("iid"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid iid %q", r.PathValue("iid")))
		return 0, false
	}
	return iid, true
}

// rrCreateReq is the create/update request body. A Revision Request's source is
// always a pinned snapshot.
type rrCreateReq struct {
	SourceSnapshot string `json:"source_snapshot"`
	TargetBranch   string `json:"target_branch"`
	Title          string `json:"title"`
	Body           string `json:"body"`
}

func (s *Server) handleRRCreate(w http.ResponseWriter, r *http.Request) {
	svc, _, ok := s.rrService(w, r)
	if !ok {
		return
	}
	req, err := decodeJSONBody[rrCreateReq](r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.SourceSnapshot == "" {
		writeErr(w, http.StatusBadRequest, errors.New("source_snapshot is required"))
		return
	}
	id, herr := object.HexToID(req.SourceSnapshot)
	if herr != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid source_snapshot: %w", herr))
		return
	}
	src := rr.Source{Snapshot: id}
	tk := tokenFrom(r.Context())
	created, err := svc.CreateScoped(src, req.TargetBranch, scopePath(r), req.Title, req.Body, userID(tk))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.emitRREvent("rr.opened", r, created, tk)
	writeJSON(w, http.StatusOK, rrView(created))
}

// handleRRObjects accepts a bundle carrying only objects + snapshots (NO refs)
// and applies it to the repo. It is the propose-level upload channel for a
// request's source snapshot: a developer (not just an owner) can push the
// content of a request without the owner-only /push path.
func (s *Server) handleRRObjects(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repo(w, r)
	if !ok {
		return
	}
	b, err := decodeBundleBody(r)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, fmt.Errorf("request body exceeds limit (%d bytes)", mbe.Limit))
			return
		}
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// A request upload must never move refs: reject any bundle that carries
	// ref changes so this channel cannot be used to bypass /push.
	if len(b.Refs) > 0 {
		writeErr(w, http.StatusBadRequest, errors.New("rr/objects must not carry refs"))
		return
	}
	n, err := transfer.Apply(repo, b)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"applied": n})
}

func (s *Server) handleRRList(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repo(w, r)
	if !ok {
		return
	}
	list, err := s.cs.ListRevisionRequests(repo.NamespaceID(), r.URL.Query().Get("state"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	svc := rr.New(s.cs, repo)
	out := make([]map[string]any, 0, len(list))
	for _, x := range list {
		v := rrView(x)
		// Derive conflicts from the pending merge so the list can flag them.
		v["conflicts"] = svc.PendingConflicts(x)
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"requests": out})
}

func (s *Server) handleRRGet(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repo(w, r)
	if !ok {
		return
	}
	iid, ok := rrIID(w, r)
	if !ok {
		return
	}
	x, err := s.cs.GetRevisionRequest(repo.NamespaceID(), iid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	reviews, err := s.cs.ListRRReviews(x.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	comments, err := s.cs.ListRRComments(x.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// merged_by (nil when the RR is not merged yet) — "who triggered the merge".
	var mergedBy *int64
	if pm, merr := s.cs.GetRRMerge(x.ID); merr == nil {
		mergedBy = pm.MergedBy
	}
	view := rrViewDetail(x, reviews, comments, mergedBy)
	// Conflicts are DERIVED from the pending merge, not an RR state. Expose the
	// pending merge revision so a client can view each conflict's ways
	// (GET .../conflict?ref=<pending_revision>&path=).
	if svc, _, ok := s.rrService(w, r); ok {
		view["conflicts"] = svc.PendingConflicts(x)
		if pr, perr := s.cs.GetRRMerge(x.ID); perr == nil && pr.State == "pending" {
			view["pending_revision"] = pr.MergedRevisionID
		}
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleRRDiff(w http.ResponseWriter, r *http.Request) {
	svc, repo, ok := s.rrService(w, r)
	if !ok {
		return
	}
	iid, ok := rrIID(w, r)
	if !ok {
		return
	}
	x, err := s.cs.GetRevisionRequest(repo.NamespaceID(), iid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	diffs, err := svc.Diff(x)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]map[string]any, 0, len(diffs))
	for _, d := range diffs {
		out = append(out, map[string]any{
			"path": d.Path, "status": string(d.Status),
			"added": d.AddedLines, "removed": d.RemovedLines, "content": d.Content,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out})
}

func (s *Server) handleRRUpdate(w http.ResponseWriter, r *http.Request) {
	svc, repo, ok := s.rrService(w, r)
	if !ok {
		return
	}
	iid, ok := rrIID(w, r)
	if !ok {
		return
	}
	req, err := decodeJSONBody[rrCreateReq](r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.SourceSnapshot == "" {
		writeErr(w, http.StatusBadRequest, errors.New("source_snapshot is required"))
		return
	}
	id, herr := object.HexToID(req.SourceSnapshot)
	if herr != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid source_snapshot: %w", herr))
		return
	}
	x, err := s.cs.GetRevisionRequest(repo.NamespaceID(), iid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	tk := tokenFrom(r.Context())
	updated, err := svc.Update(x, id, userID(tk))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	s.emitRREvent("rr.synced", r, updated, tk)
	writeJSON(w, http.StatusOK, rrView(updated))
}

// rrReviewReq is the review body.
type rrReviewReq struct {
	State string `json:"state"` // approved | request_changes | comment
	Body  string `json:"body"`
}

func (s *Server) handleRRReview(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repo(w, r)
	if !ok {
		return
	}
	iid, ok := rrIID(w, r)
	if !ok {
		return
	}
	x, err := s.cs.GetRevisionRequest(repo.NamespaceID(), iid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	req, err := decodeJSONBody[rrReviewReq](r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.State == "" {
		req.State = "comment"
	}
	tk := tokenFrom(r.Context())
	rv, err := s.cs.AddRRReview(x.ID, userID(tk), req.State, req.Body)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "review": rv.ID, "state": rv.State})
}

// rrCommentReq is the comment body.
type rrCommentReq struct {
	Body string `json:"body"`
	Path string `json:"path"`
}

func (s *Server) handleRRComment(w http.ResponseWriter, r *http.Request) {
	repo, ok := s.repo(w, r)
	if !ok {
		return
	}
	iid, ok := rrIID(w, r)
	if !ok {
		return
	}
	x, err := s.cs.GetRevisionRequest(repo.NamespaceID(), iid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	req, err := decodeJSONBody[rrCommentReq](r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	tk := tokenFrom(r.Context())
	c, err := s.cs.AddRRComment(x.ID, userID(tk), req.Body, req.Path)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "comment": c.ID})
}

// rrResolveReq is the resolve body.
type rrResolveReq struct {
	Path string `json:"path"`
	// Side selects one of the conflict's add terms (0-based). Ignored when
	// Content or ChoosePath is set.
	Side int `json:"side"`
	// Content (base64) resolves by WRITING the merged bytes — the binary
	// escape hatch. Wins over Side.
	Content string `json:"content,omitempty"`
	// ChoosePath resolves a RENAME conflict by choosing which side's path wins
	// (must equal one of the conflict's term paths). Wins over Side.
	ChoosePath string `json:"choose_path,omitempty"`
}

func (s *Server) handleRRResolve(w http.ResponseWriter, r *http.Request) {
	svc, repo, ok := s.rrService(w, r)
	if !ok {
		return
	}
	iid, ok := rrIID(w, r)
	if !ok {
		return
	}
	x, err := s.cs.GetRevisionRequest(repo.NamespaceID(), iid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	req, err := decodeJSONBody[rrResolveReq](r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	tk := tokenFrom(r.Context())
	var updated *store.RevisionRequest
	switch {
	case req.Content != "":
		content, derr := base64.StdEncoding.DecodeString(req.Content)
		if derr != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid base64 content: %w", derr))
			return
		}
		updated, err = svc.ResolveToContent(x, req.Path, content, s.callerAuthor(tk), userID(tk))
	case req.ChoosePath != "":
		updated, err = svc.ResolveToPath(x, req.Path, req.ChoosePath, s.callerAuthor(tk), userID(tk))
	default:
		updated, err = svc.Resolve(x, req.Path, req.Side, s.callerAuthor(tk), userID(tk))
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, rrView(updated))
}

func (s *Server) handleRRMerge(w http.ResponseWriter, r *http.Request) {
	svc, repo, ok := s.rrService(w, r)
	if !ok {
		return
	}
	iid, ok := rrIID(w, r)
	if !ok {
		return
	}
	x, err := s.cs.GetRevisionRequest(repo.NamespaceID(), iid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	// Serialize pushes/merges per repo so the merge + ref move is atomic with
	// respect to concurrent writers (no TOCTOU), matching handlePush.
	tk := tokenFrom(r.Context())
	// ?allow_conflict=true lands the merge even when it carries conflict objects
	// (the target moves to a tree with conflict markers). Off by default: a
	// conflicted merge stays pending until resolved.
	opts := rr.MergeOptions{AllowConflict: r.URL.Query().Get("allow_conflict") == "true"}
	var res rr.MergeResult
	err = s.withRepoLock(repo, func() error {
		var merr error
		res, merr = svc.ApplyMergeOpts(x, s.callerAuthor(tk), userID(tk), opts)
		return merr
	})
	if err != nil {
		// A closed or already-merged request is a client error, not a server one.
		if errors.Is(err, rr.ErrNotMergeable) {
			writeErr(w, http.StatusConflict, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if !res.Clean && !opts.AllowConflict {
		// The merge stayed PENDING (nothing landed on the target). 409 tells the
		// client to resolve and retry.
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "conflicted", "conflicts": res.Conflicts,
			"message": "the request has conflicts; resolve them and merge again",
		})
		return
	}
	s.auditOK(r, tk, fmt.Sprintf("rr-merge iid=%d", iid))
	// The merge is the event a deployment pipeline reacts to.
	if merged, merr := s.cs.GetRevisionRequest(repo.NamespaceID(), iid); merr == nil {
		s.emitRREvent("rr.merged", r, merged, tk)
	}
	out := map[string]any{
		"ok":              true,
		"clean":           res.Clean,
		"merged_snapshot": res.MergedSnapshot.String(), "merged_revision": res.MergedRevisionID,
		"merged_by": userID(tk),
	}
	if len(res.Conflicts) > 0 {
		// Landed WITH conflicts (allow_conflict): surface them so the client
		// knows the tree carries conflict objects to resolve later.
		out["conflicts"] = res.Conflicts
	}
	writeJSON(w, http.StatusOK, out)
}

// handleRRClose closes an RR without merging it (requireMerge: the same
// authority that may merge may also close). Idempotent for an already-closed
// request; a merged request is refused (it is terminal).
func (s *Server) handleRRClose(w http.ResponseWriter, r *http.Request) {
	svc, repo, ok := s.rrService(w, r)
	if !ok {
		return
	}
	iid, ok := rrIID(w, r)
	if !ok {
		return
	}
	x, err := s.cs.GetRevisionRequest(repo.NamespaceID(), iid)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	tk := tokenFrom(r.Context())
	updated, err := svc.Close(x, userID(tk))
	if err != nil {
		writeErr(w, http.StatusConflict, err)
		return
	}
	s.auditOK(r, tk, fmt.Sprintf("rr-close iid=%d", iid))
	writeJSON(w, http.StatusOK, rrView(updated))
}

// rrView renders an RR for JSON.
func rrView(x *store.RevisionRequest) map[string]any {
	v := map[string]any{
		"iid":             x.IID,
		"source_snapshot": x.SourceSnapshot,
		"base_snapshot":   x.BaseSnapshot,
		"target_branch":   x.TargetBranch,
		"state":           x.State,
		"title":           x.Title, "body": x.Body,
		"created": x.Created.UnixMilli(), "updated": x.Updated.UnixMilli(),
	}
	if x.Path != "" {
		v["path"] = x.Path // the scope this RR is limited to
	}
	return v
}

// rrViewDetail is rrView plus the RR's reviews and comments, which the detail
// endpoint (GET .../rr/{iid}) returns so a reviewer's verdict and the discussion
// are actually readable back (the list endpoint omits them to avoid N+1). It also
// surfaces merged_by (the user who triggered the merge; nil when not merged).
func rrViewDetail(x *store.RevisionRequest, reviews []*store.RRReview, comments []*store.RRComment, mergedBy *int64) map[string]any {
	out := rrView(x)
	rv := make([]map[string]any, 0, len(reviews))
	for _, r := range reviews {
		rv = append(rv, map[string]any{
			"id": r.ID, "state": r.State, "body": r.Body,
			"reviewer_id": r.ReviewerID, "created": r.Created.UnixMilli(),
		})
	}
	cm := make([]map[string]any, 0, len(comments))
	for _, c := range comments {
		cm = append(cm, map[string]any{
			"id": c.ID, "body": c.Body, "path": c.Path,
			"author_id": c.AuthorID, "created": c.Created.UnixMilli(),
		})
	}
	out["reviews"] = rv
	out["comments"] = cm
	out["merged_by"] = mergedBy
	return out
}

// emitRREvent delivers a Revision Request transition to the webhook sink.
//
// A webhook is a NOTIFICATION, never a write path: a delivery problem must not
// change the HTTP response.
func (s *Server) emitRREvent(event string, r *http.Request, x *store.RevisionRequest, tk *store.Token) {
	if s.webhook == nil || x == nil {
		return
	}
	actor := ""
	if tk != nil {
		if u, err := s.cs.GetUser(tk.UserID); err == nil && u != nil {
			actor = u.Username
		}
	}
	s.emitWebhook(WebhookEvent{
		Event:     event,
		Namespace: nsRefName(r),
		Ref:       x.TargetBranch,
		RR:        x.IID,
		Base:      x.BaseSnapshot,
		Head:      x.SourceSnapshot,
		Actor:     actor,
	})
}
