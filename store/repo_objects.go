package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"

	"github.com/easydev-org/easy-vcs/object"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// lfsPointerPrefix marks an objects row whose real bytes live in the external
// blob store. The row keeps the object's normal (blake3) id + Kind, but Content
// is this prefix followed by the SHA-256 digest the blob was stored under. This
// avoids a schema migration and keeps blobs <= threshold inline, unchanged.
const lfsPointerPrefix = "\x00easy-vcs-lfs\x00"

func isLfsPointer(content []byte) (string, bool) {
	if bytes.HasPrefix(content, []byte(lfsPointerPrefix)) {
		return string(content[len(lfsPointerPrefix):]), true
	}
	return "", false
}

func lfsPointer(digest string) []byte {
	return append([]byte(lfsPointerPrefix), []byte(digest)...)
}

// offloadIfLarge, when a blob store + threshold are configured and o is a BLOB
// whose encoded size exceeds the threshold, writes the bytes to the blob store
// (under their sha256) and returns the pointer payload to persist instead.
// Returns (payload, true) when offloaded; (nil, false) to store inline.
func (r *Repo) offloadIfLarge(o *object.Object, payload []byte) ([]byte, bool, error) {
	if r.cs.blobStore == nil || r.cs.blobThreshold <= 0 {
		return nil, false, nil
	}
	if o.Kind != object.KindBlob || int64(len(payload)) <= r.cs.blobThreshold {
		return nil, false, nil
	}
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	if _, _, err := r.cs.blobStore.Put(context.Background(), digest, bytes.NewReader(payload)); err != nil {
		return nil, false, err
	}
	return lfsPointer(digest), true, nil
}

// WriteObject stores a global content-addressed object. Objects are immutable,
// so an existing object is never overwritten.
func (r *Repo) WriteObject(o *object.Object) error {
	id := o.ID()
	payload, err := object.EncodeObject(o)
	if err != nil {
		return err
	}
	if ptr, offloaded, oerr := r.offloadIfLarge(o, payload); oerr == nil && offloaded {
		payload = ptr
	}
	row := &objectRow{ID: id.String(), Kind: int(o.Kind), Content: payload}
	// ON CONFLICT DO NOTHING
	if err := r.cs.d.gdb.Clauses(clause.OnConflict{DoNothing: true}).Create(row).Error; err != nil {
		return err
	}
	// A just-written object is hot: seed the cache ONLY when stored inline (an
	// offloaded object's in-memory form is the pointer, not the bytes).
	if _, isPtr := isLfsPointer(payload); !isPtr {
		r.cs.objCache.put(id, o)
	}
	return nil
}

// WriteObjectsBatch stores many objects in a single transaction, reducing
// round-trips when applying a bundle. Each object's id is recomputed from its
// content; duplicate ids are ignored (idempotent).
func (r *Repo) WriteObjectsBatch(objs []*object.Object) error {
	if len(objs) == 0 {
		return nil
	}
	return r.cs.d.gdb.Transaction(func(tx *gorm.DB) error {
		for _, o := range objs {
			id := o.ID()
			payload, err := object.EncodeObject(o)
			if err != nil {
				return err
			}
			if ptr, offloaded, oerr := r.offloadIfLarge(o, payload); oerr == nil && offloaded {
				payload = ptr
			}
			row := &objectRow{ID: id.String(), Kind: int(o.Kind), Content: payload}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(row).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// OpenBlobStream returns a streaming reader for a blob when it is OFFLOADED to the
// external blob store. ok=false means the object is inline (no blob store, or
// below the threshold) — the caller should use ReadObject. It never loads the
// offloaded bytes into memory.
func (r *Repo) OpenBlobStream(id object.ID) (rc io.ReadCloser, size int64, ok bool, err error) {
	var row objectRow
	gerr := r.cs.d.gdb.Where("sha=?", id.String()).First(&row).Error
	if errors.Is(gerr, gorm.ErrRecordNotFound) {
		return nil, 0, false, ErrNotFound
	}
	if gerr != nil {
		return nil, 0, false, gerr
	}
	if row.Kind != int(object.KindBlob) {
		return nil, 0, false, nil // trees/conflicts are always inline
	}
	digest, isPtr := isLfsPointer(row.Content)
	if !isPtr {
		return nil, 0, false, nil
	}
	if r.cs.blobStore == nil {
		return nil, 0, false, errors.New("store: blob is offloaded but no blob store is configured")
	}
	n, serr := r.cs.blobStore.Stat(context.Background(), digest)
	if serr != nil {
		return nil, 0, false, serr
	}
	rc, oerr := r.cs.blobStore.Open(context.Background(), digest)
	if oerr != nil {
		return nil, 0, false, oerr
	}
	return rc, n, true, nil
}

// ReadObject reads a global content-addressed object. When the row is an LFS
// pointer (the bytes were offloaded to the blob store), it fetches them back and
// returns the full object, so callers are unaware where the bytes live.
func (r *Repo) ReadObject(id object.ID) (*object.Object, error) {
	if o, ok := r.cs.objCache.get(id); ok {
		return o, nil
	}
	var row objectRow
	err := r.cs.d.gdb.Where("sha=?", id.String()).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	payload := row.Content
	if digest, isPtr := isLfsPointer(payload); isPtr {
		if r.cs.blobStore == nil {
			return nil, errors.New("store: object is in the blob store but none is configured")
		}
		rc, oerr := r.cs.blobStore.Open(context.Background(), digest)
		if oerr != nil {
			return nil, oerr
		}
		b, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			return nil, rerr
		}
		payload = b
	}
	o, err := object.DecodeObject(id, payload)
	if err != nil {
		return nil, err
	}
	// Cache inline-loaded and offloaded objects alike: once in memory the object
	// is complete and immutable.
	r.cs.objCache.put(id, o)
	return o, nil
}

// ObjectIDs returns all content-addressed object ids held anywhere in the
// central store (objects are global and deduplicated across repositories). It
// is used by clients to advertise "have" objects during fetch/push so a peer
// only sends objects the destination lacks.
func (r *Repo) ObjectIDs() ([]object.ID, error) {
	var rows []string
	if err := r.cs.d.gdb.Model(&objectRow{}).Pluck("sha", &rows).Error; err != nil {
		return nil, err
	}
	out := make([]object.ID, 0, len(rows))
	for _, s := range rows {
		if id, err := object.HexToID(s); err == nil {
			out = append(out, id)
		}
	}
	return out, nil
}

// StreamObjectIDs iterates every object id in the GLOBAL store without loading
// them all into memory (rows are streamed via a database cursor). fn returns
// false to stop early. It lets GC scale to millions of objects.
func (r *Repo) StreamObjectIDs(fn func(id object.ID) bool) error {
	rows, err := r.cs.d.gdb.Model(&objectRow{}).Select("sha").Rows()
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return err
		}
		id, err := object.HexToID(s)
		if err != nil {
			continue
		}
		if !fn(id) {
			return nil
		}
	}
	return rows.Err()
}

// CountObjects returns the number of objects in the global store (a COUNT, not
// a full id load).
func (r *Repo) CountObjects() (int64, error) {
	var n int64
	err := r.cs.d.gdb.Model(&objectRow{}).Count(&n).Error
	return n, err
}

// ObjectExists reports whether an object is present.
func (r *Repo) ObjectExists(id object.ID) (bool, error) {
	var count int64
	if err := r.cs.d.gdb.Model(&objectRow{}).Where("sha=?", id.String()).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// DeleteObject removes a single content-addressed object (global). It is used
// by the GC command to prune objects no longer referenced by any snapshot. The
// caller is responsible for reachability analysis.
func (r *Repo) DeleteObject(id object.ID) error {
	return r.cs.d.gdb.Where("sha=?", id.String()).Delete(&objectRow{}).Error
}

// WriteObjectsBatchTx stores objects in the given transaction.
func (r *Repo) WriteObjectsBatchTx(tx *gorm.DB, objs []*object.Object) error {
	for _, o := range objs {
		id := o.ID()
		payload, err := object.EncodeObject(o)
		if err != nil {
			return err
		}
		row := &objectRow{ID: id.String(), Kind: int(o.Kind), Content: payload}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(row).Error; err != nil {
			return err
		}
	}
	return nil
}
