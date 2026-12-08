package e2e

// LFS / large-blob offload tests. Two layers:
//
//   TestBlobOffloadFileCAS  always runs: a blob above the threshold is written to
//                           the LOCAL FILE blob store, the objects row keeps a
//                           pointer (not the bytes), and reading returns them.
//   TestLFSGarageE2E        runs when EASY_VCS_TEST_S3_* is set (CI starts a
//                           docker Garage): the FULL LFS flow over HTTP — batch
//                           negotiate, PUT the bytes, GET them back, and a
//                           large-blob-offload round trip through S3 — proving
//                           the blob store works against an arbitrary
//                           S3-compatible service, not a mock.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/easydev-org/easy-vcs/blobstore"
	"github.com/easydev-org/easy-vcs/object"
	"github.com/easydev-org/easy-vcs/store"
)

// TestBlobOffloadFileCAS proves the store offloads a large blob to a file CAS
// and reads it back, leaving only a small pointer in the DB.
func TestBlobOffloadFileCAS(t *testing.T) {
	dir := t.TempDir()
	fs, err := blobstore.NewFileStore(dir + "/cas")
	if err != nil {
		t.Fatal(err)
	}
	cs, err := store.OpenDriver(store.DriverConfig{Kind: store.KindSQLite,
		DSN: dir + "/easy-vcs.db"})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer cs.Close()
	cs.WithBlobStore(fs, 1024) // offload anything > 1 KiB

	repo, err := cs.Create(store.NSRef{Name: "big" + uniqueName("")})
	if err != nil {
		t.Fatal(err)
	}
	// 2 MiB blob: definitely above the 1 KiB threshold.
	data := make([]byte, 2<<20)
	for i := range data {
		data[i] = byte(i * 7)
	}
	obj := &object.Object{Kind: object.KindBlob, Blob: data}
	id := obj.ID()
	if err := repo.WriteObject(obj); err != nil {
		t.Fatalf("write object: %v", err)
	}
	// Reading returns the FULL bytes even though they live in the CAS.
	got, err := repo.ReadObject(id)
	if err != nil {
		t.Fatalf("read object: %v", err)
	}
	if !bytes.Equal(got.Blob, data) {
		t.Fatalf("blob round-trip mismatch (%d vs %d bytes)", len(got.Blob), len(data))
	}
	// And the CAS actually holds it (proves offload, not inline).
	sum := sha256hex(data)
	if sz, err := fs.Stat(context.Background(), sum); err != nil || sz != int64(len(data)) {
		t.Fatalf("blob not in file CAS: size=%d err=%v", sz, err)
	}
	// Streaming: OpenBlobStream serves the offloaded blob straight from the CAS.
	rc, size, ok, err := repo.OpenBlobStream(id)
	if err != nil || !ok || size != int64(len(data)) {
		t.Fatalf("OpenBlobStream: ok=%v size=%d err=%v", ok, size, err)
	}
	defer rc.Close()
	streamed, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(streamed, data) {
		t.Fatalf("file-cas stream mismatch: err=%v equal=%v", err, bytes.Equal(streamed, data))
	}
}

// TestLFSGarageE2E drives the real LFS HTTP flow against a running S3 store
// (docker Garage in CI). Enabled when the S3 env is present.
func TestLFSGarageE2E(t *testing.T) {
	if os.Getenv("EASY_VCS_TEST_S3_ENDPOINT") == "" {
		t.Skip("EASY_VCS_TEST_S3_ENDPOINT not set; skipping Garage LFS e2e")
	}
	ctx := context.Background()
	bs, err := blobstore.Open(ctx, blobstore.FromEnv())
	if err != nil {
		t.Fatalf("open s3 blob store: %v", err)
	}
	if bs == nil {
		t.Fatal("expected an S3 blob store")
	}
	dir := t.TempDir()
	cs, err := store.OpenDriver(store.DriverConfig{Kind: store.KindSQLite, DSN: dir + "/easy-vcs.db"})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	cs.WithBlobStore(bs, 1024)

	base := startServer(t, cs)
	repo, _, token := seedCommit(t, cs)
	_ = repo

	// A ~2 MiB object, addressed by its sha256 (the LFS oid). The tail is unique
	// per run so the object is never already in the shared Garage from a prior run
	// (dedup would then omit the upload action, which is correct but makes the
	// assertion below racy).
	payload := make([]byte, 2<<20)
	for i := range payload {
		payload[i] = byte(i*13 + 1)
	}
	copy(payload[len(payload)-64:], []byte(uniqueName("lfs")))
	oid := sha256hex(payload)

	// 1) batch: upload negotiation should hand us an upload href (we don't have it).
	batchURL := fmt.Sprintf("%s/api/v1/namespaces/%s/info/lfs/objects/batch", base, repoName(repo))
	reqBody := map[string]any{
		"operation": "upload",
		"objects":   []map[string]any{{"oid": oid, "size": len(payload)}},
	}
	raw, code := postJSONAuth(t, batchURL, reqBody, token)
	if code != http.StatusOK {
		t.Fatalf("lfs batch upload: %d %s", code, raw)
	}
	var br struct {
		Objects []struct {
			Oid     string                       `json:"oid"`
			Actions map[string]json.RawMessage   `json:"actions"`
		} `json:"objects"`
	}
	if err := json.Unmarshal(raw, &br); err != nil {
		t.Fatalf("batch decode: %v (%s)", err, raw)
	}
	if len(br.Objects) != 1 || br.Objects[0].Actions["upload"] == nil {
		t.Fatalf("expected an upload action, got %s", raw)
	}

	// 2) PUT the bytes to the object endpoint.
	objURL := fmt.Sprintf("%s/api/v1/namespaces/%s/lfs/objects/%s", base, repoName(repo), oid)
	putReq, _ := http.NewRequest(http.MethodPut, objURL, bytes.NewReader(payload))
	putReq.Header.Set("Authorization", "Bearer "+token)
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatalf("lfs put: %v", err)
	}
	putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("lfs put: %d", putResp.StatusCode)
	}

	// 3) GET it back and compare.
	getResp, err := http.Get(objURL)
	if err != nil {
		t.Fatalf("lfs get: %v", err)
	}
	var back bytes.Buffer
	_, _ = back.ReadFrom(getResp.Body)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || !bytes.Equal(back.Bytes(), payload) {
		t.Fatalf("lfs get mismatch: status=%d got=%d want=%d", getResp.StatusCode, back.Len(), len(payload))
	}

	// 4) a large blob written through the STORE also lands in S3 and reads back.
	obj := &object.Object{Kind: object.KindBlob, Blob: payload}
	if err := repo.WriteObject(obj); err != nil {
		t.Fatalf("store write to s3: %v", err)
	}
	got, err := repo.ReadObject(obj.ID())
	if err != nil || !bytes.Equal(got.Blob, payload) {
		t.Fatalf("store s3 round-trip failed: err=%v equal=%v", err, got != nil && bytes.Equal(got.Blob, payload))
	}

	// 5) STREAMING: OpenBlobStream returns the bytes from S3 WITHOUT ReadObject,
	// and the size, proving a large blob can be served without full materialise.
	rc, size, ok, err := repo.OpenBlobStream(obj.ID())
	if err != nil || !ok {
		t.Fatalf("OpenBlobStream: ok=%v err=%v", ok, err)
	}
	defer rc.Close()
	if size != int64(len(payload)) {
		t.Fatalf("stream size %d != %d", size, len(payload))
	}
	streamed, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(streamed, payload) {
		t.Fatalf("stream read mismatch: err=%v equal=%v", err, bytes.Equal(streamed, payload))
	}
}

// repoName returns the single-segment repo name from a seeded repo.
func repoName(r *store.Repo) string { return r.NSRef().Name }

// sha256hex mirrors blobstore's digest so the test can name objects.
func sha256hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
