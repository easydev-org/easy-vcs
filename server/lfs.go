package server

// Git LFS endpoints, backed by the store's external blob store (any
// S3-compatible service or the file CAS). This lets a STOCK `git lfs` client
// push/pull large files to easy-vcs: the client negotiates with the batch API and
// streams bytes to/from the blob store, keyed by the LFS object id (sha256) —
// the same digest the store uses when it offloads a large blob. When no blob
// store is configured these endpoints answer 501, so a plain deployment simply
// does not advertise LFS.
//
// Wire format (LFS basic transfer adapter):
//
//	POST /api/v1/namespaces/{ns}/info/lfs/objects/batch
//	  {"operation":"upload"|"download","objects":[{"oid":"<sha256hex>","size":N}]}
//	  -> 200 {"objects":[{"oid","size","authenticated":true,
//	        "actions":{"upload"|"download":{"href",...}}}]}
//	PUT  .../lfs/objects/{oid}   upload the bytes
//	GET  .../lfs/objects/{oid}   download the bytes

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

type lfsBatchRequest struct {
	Operation string        `json:"operation"`
	Objects   []lfsBatchObj `json:"objects"`
}

type lfsBatchObj struct {
	Oid  string `json:"oid"`
	Size int64  `json:"size"`
}

type lfsBatchResponse struct {
	Objects []lfsBatchObjOut `json:"objects"`
}

type lfsBatchObjOut struct {
	Oid           string              `json:"oid"`
	Size          int64               `json:"size"`
	Authenticated bool                `json:"authenticated"`
	Actions       map[string]lfsHref  `json:"actions,omitempty"`
	Error         *lfsObjectError     `json:"error,omitempty"`
}

type lfsHref struct {
	Href   string            `json:"href"`
	Header map[string]string `json:"header,omitempty"`
}

type lfsObjectError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// mountLFS registers the LFS endpoints. They are always registered; they answer
// 501 when no blob store is configured (so behaviour is explicit, not a 404).
func (s *Server) mountLFS(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/namespaces/{ns}/info/lfs/objects/batch", s.handleLFSBatch)
	mux.HandleFunc("GET /api/v1/namespaces/{ns}/lfs/objects/{oid}", s.handleLFSObject)
	mux.HandleFunc("PUT /api/v1/namespaces/{ns}/lfs/objects/{oid}", s.handleLFSObject)
}

func (s *Server) lfsReady(w http.ResponseWriter) bool {
	if s.cs.BlobStore() == nil {
		writeErr(w, http.StatusNotImplemented,
			errText("Git LFS is not enabled on this server (no blob store configured)"))
		return false
	}
	return true
}

func (s *Server) handleLFSBatch(w http.ResponseWriter, r *http.Request) {
	if !s.lfsReady(w) {
		return
	}
	var req lfsBatchRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 32<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errText("bad LFS batch body"))
		return
	}
	// Upload requires an authenticated writer; download is open to readers. The
	// object bytes carry no repo secret, and LFS objects are content-addressed.
	if req.Operation == "upload" {
		if _, ok := s.authenticate(r); !ok {
			writeErr(w, http.StatusUnauthorized, errText("unauthorized: LFS upload needs a token"))
			return
		}
	}
	ns := r.PathValue("ns")
	base := selfBase(r)
	bs := s.cs.BlobStore()
	out := lfsBatchResponse{Objects: make([]lfsBatchObjOut, 0, len(req.Objects))}
	for _, o := range req.Objects {
		entry := lfsBatchObjOut{Oid: o.Oid, Size: o.Size, Authenticated: true}
		switch req.Operation {
		case "download":
			// Only offer a download if we actually hold it.
			if _, err := bs.Stat(r.Context(), o.Oid); err == nil {
				entry.Actions = map[string]lfsHref{"download": {Href: base + lfsObjPath(ns, o.Oid)}}
			} else {
				entry.Error = &lfsObjectError{Code: 404, Message: "object not found"}
			}
		case "upload":
			// Offer an upload only when we do NOT already have it (dedup) — but a
			// client that wants to push anyway can still PUT.
			if _, err := bs.Stat(r.Context(), o.Oid); err != nil {
				entry.Actions = map[string]lfsHref{"upload": {Href: base + lfsObjPath(ns, o.Oid)}}
			}
		}
		out.Objects = append(out.Objects, entry)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleLFSObject(w http.ResponseWriter, r *http.Request) {
	if !s.lfsReady(w) {
		return
	}
	oid := strings.ToLower(r.PathValue("oid"))
	if !isSha256Hex(oid) {
		writeErr(w, http.StatusBadRequest, errText("invalid oid (want sha256 hex)"))
		return
	}
	bs := s.cs.BlobStore()
	switch r.Method {
	case http.MethodGet:
		rc, err := bs.Open(r.Context(), oid)
		if err != nil {
			writeErr(w, http.StatusNotFound, errText("object not found"))
			return
		}
		defer rc.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = io.Copy(w, rc)
	case http.MethodPut:
		if _, ok := s.authenticate(r); !ok {
			writeErr(w, http.StatusUnauthorized, errText("unauthorized: LFS upload needs a token"))
			return
		}
		// Stream the body straight into the blob store; verify the digest there.
		if _, _, err := bs.Put(r.Context(), oid, r.Body); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		w.WriteHeader(http.StatusOK)
	default:
		writeErr(w, http.StatusMethodNotAllowed, errText("method not allowed"))
	}
}

func lfsObjPath(ns, oid string) string {
	return "/api/v1/namespaces/" + ns + "/lfs/objects/" + oid
}

// selfBase is the external base URL the client uses, derived from the request
// (honouring a reverse proxy's X-Forwarded-Proto/Host when present).
func selfBase(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		scheme = p
	}
	host := r.Host
	if h := r.Header.Get("X-Forwarded-Host"); h != "" {
		host = h
	}
	return scheme + "://" + host
}

func isSha256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// errText is a tiny error type so writeErr can render a plain message.
type errText string

func (e errText) Error() string { return string(e) }
