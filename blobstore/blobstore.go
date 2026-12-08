// Package blobstore is a content-addressed blob store for large objects, backed
// by ANY S3-compatible service (AWS S3, Garage, MinIO, Ceph RGW, ...) or the
// local filesystem. It exists so easy-vcs can keep small objects (trees,
// conflicts, small blobs) inline in its SQL database while routing LARGE blobs
// — and Git LFS objects — to object storage.
//
// Nothing here depends on easyblobs: the S3 backend talks the plain S3 API
// (aws-sdk-go-v2), so any compatible endpoint works. Configure it by env:
//
//	EASY_VCS_BLOB_BACKEND   file | s3        (default: file)
//	EASY_VCS_BLOB_DIR       dir for the file CAS (default <data>/blobs)
//	EASY_VCS_S3_ENDPOINT    e.g. http://garage:3900, http://minio:9000
//	EASY_VCS_S3_BUCKET      required for s3
//	EASY_VCS_S3_REGION      default us-east-1
//	EASY_VCS_S3_ACCESS_KEY / EASY_VCS_S3_SECRET_KEY
//	EASY_VCS_S3_PREFIX      key prefix (default "easy-vcs")
//	EASY_VCS_S3_PATH_STYLE  1 forces path-style (default true for a custom endpoint)
//
// Objects are addressed by their sha256 hex digest (the same id Git LFS uses),
// so an LFS object uploaded by a stock `git lfs` client and a large blob offloaded
// by the store share ONE storage key when their bytes are equal.
package blobstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ErrNotFound is returned when an object is absent.
var ErrNotFound = errors.New("blobstore: object not found")

// Store is a content-addressed blob store over a digest (sha256 hex).
type Store interface {
	// Put streams r into the store under digest (hex sha256). If digest is empty
	// the store hashes the bytes and uses that. It returns the digest actually
	// used and whether the object was newly written (false = already present).
	Put(ctx context.Context, digest string, r io.Reader) (string, bool, error)
	// Open returns a reader for the object, or ErrNotFound.
	Open(ctx context.Context, digest string) (io.ReadCloser, error)
	// Stat reports the size, or ErrNotFound.
	Stat(ctx context.Context, digest string) (int64, error)
	// Delete removes the object (idempotent: absent is not an error).
	Delete(ctx context.Context, digest string) error
}

// hashingReader hashes while it reads, so Put computes the digest in one pass.
type hashingReader struct {
	r io.Reader
	h io.Writer
}

func (hr *hashingReader) Read(p []byte) (int, error) {
	n, err := hr.r.Read(p)
	if n > 0 {
		_, _ = hr.h.Write(p[:n])
	}
	return n, err
}

func sha256hex(p []byte) string {
	s := sha256.Sum256(p)
	return hex.EncodeToString(s[:])
}

// ---- file CAS ----

// FileStore is a filesystem content-addressed store: <dir>/<first2>/<rest>.
type FileStore struct{ dir string }

// NewFileStore creates a filesystem store rooted at dir.
func NewFileStore(dir string) (*FileStore, error) {
	if dir == "" {
		return nil, errors.New("blobstore: file store needs a dir")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &FileStore{dir: dir}, nil
}

func (s *FileStore) path(digest string) string {
	digest = strings.TrimPrefix(digest, "sha256:")
	if len(digest) < 2 {
		return filepath.Join(s.dir, digest)
	}
	return filepath.Join(s.dir, digest[:2], digest[2:])
}

func (s *FileStore) Put(ctx context.Context, digest string, r io.Reader) (string, bool, error) {
	if digest == "" {
		// Hash to a temp file, then move into place.
		tmp, err := os.CreateTemp(s.dir, "put-*")
		if err != nil {
			return "", false, err
		}
		defer os.Remove(tmp.Name())
		h := sha256.New()
		if _, err := io.Copy(io.MultiWriter(tmp, h), r); err != nil {
			tmp.Close()
			return "", false, err
		}
		tmp.Close()
		digest = hex.EncodeToString(h.Sum(nil))
		return s.moveInto(tmp.Name(), digest)
	}
	digest = strings.TrimPrefix(digest, "sha256:")
	if _, err := os.Stat(s.path(digest)); err == nil {
		return digest, false, nil
	}
	tmp, err := os.CreateTemp(s.dir, "put-*")
	if err != nil {
		return "", false, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), r); err != nil {
		tmp.Close()
		return "", false, err
	}
	tmp.Close()
	if got := hex.EncodeToString(h.Sum(nil)); got != digest {
		return "", false, errors.New("blobstore: digest mismatch: got " + got + " want " + digest)
	}
	return s.moveInto(tmp.Name(), digest)
}

func (s *FileStore) moveInto(tmpPath, digest string) (string, bool, error) {
	dst := s.path(digest)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", false, err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		// A concurrent writer may have won the race; that is fine (content equal).
		if _, statErr := os.Stat(dst); statErr == nil {
			return digest, false, nil
		}
		return "", false, err
	}
	return digest, true, nil
}

func (s *FileStore) Open(ctx context.Context, digest string) (io.ReadCloser, error) {
	f, err := os.Open(s.path(digest))
	if os.IsNotExist(err) {
		return nil, ErrNotFound
	}
	return f, err
}

func (s *FileStore) Stat(ctx context.Context, digest string) (int64, error) {
	st, err := os.Stat(s.path(digest))
	if os.IsNotExist(err) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func (s *FileStore) Delete(ctx context.Context, digest string) error {
	err := os.Remove(s.path(digest))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// ---- factory ----

// Config selects a backend. Empty Kind means "file".
type Config struct {
	Kind      string // "file" | "s3"
	Dir       string // file backend dir
	Endpoint  string
	Bucket    string
	Region    string
	AccessKey string
	SecretKey string
	Prefix    string
	PathStyle bool
	UsePathStyleSet bool // true when PathStyle was explicitly configured
}

// FromEnv builds a Config from the EASY_VCS_* environment.
func FromEnv() Config {
	return Config{
		Kind:      strings.ToLower(strings.TrimSpace(os.Getenv("EASY_VCS_BLOB_BACKEND"))),
		Dir:       os.Getenv("EASY_VCS_BLOB_DIR"),
		Endpoint:  os.Getenv("EASY_VCS_S3_ENDPOINT"),
		Bucket:    os.Getenv("EASY_VCS_S3_BUCKET"),
		Region:    os.Getenv("EASY_VCS_S3_REGION"),
		AccessKey: os.Getenv("EASY_VCS_S3_ACCESS_KEY"),
		SecretKey: os.Getenv("EASY_VCS_S3_SECRET_KEY"),
		Prefix:    os.Getenv("EASY_VCS_S3_PREFIX"),
		PathStyle: os.Getenv("EASY_VCS_S3_PATH_STYLE") == "1",
	}
}

// DefaultThreshold is the size above which a BLOB is offloaded to the blob store
// when one is configured: 1 MiB. Small objects stay inline in SQL.
const DefaultThreshold int64 = 1 << 20

// ThresholdFromEnv reads EASY_VCS_BLOB_THRESHOLD (bytes); <=0 disables offload
// (everything inline). Unset uses DefaultThreshold.
func ThresholdFromEnv() int64 {
	v := strings.TrimSpace(os.Getenv("EASY_VCS_BLOB_THRESHOLD"))
	if v == "" {
		return DefaultThreshold
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return DefaultThreshold
	}
	return n
}

// Open builds the Store for cfg. An empty Kind returns (nil, nil): the caller
// then keeps everything inline in the database (the historical behaviour).
func Open(ctx context.Context, cfg Config) (Store, error) {
	switch cfg.Kind {
	case "", "file":
		if cfg.Dir == "" {
			return nil, nil // inline mode
		}
		return NewFileStore(cfg.Dir)
	case "s3":
		return NewS3Store(ctx, cfg)
	default:
		return nil, errors.New("blobstore: unknown backend " + cfg.Kind + " (file|s3)")
	}
}
