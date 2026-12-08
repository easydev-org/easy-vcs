package blobstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// S3Store is a content-addressed store on ANY S3-compatible object store
// (AWS S3, Garage, MinIO, Ceph RGW, ...). Keys are <prefix>/<first2>/<rest>.
type S3Store struct {
	client *s3.Client
	bucket string
	prefix string
}

// NewS3Store builds an S3-backed store from cfg. It targets the plain S3 API, so
// a custom Endpoint (Garage/MinIO/Ceph) works exactly like AWS.
func NewS3Store(ctx context.Context, cfg Config) (*S3Store, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("blobstore: s3 needs EASY_VCS_S3_BUCKET")
	}
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	prefix := strings.Trim(cfg.Prefix, "/")
	if prefix == "" {
		prefix = "easy-vcs"
	}
	// Path-style is the safe default when a custom endpoint is given (Garage,
	// MinIO and Ceph RGW all serve path-style; AWS virtual-host style needs DNS).
	usePathStyle := cfg.Endpoint != "" || cfg.PathStyle

	awsCfg := aws.Config{Region: region}
	if cfg.AccessKey != "" || cfg.SecretKey != "" {
		awsCfg.Credentials = credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = usePathStyle
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
	})
	// Fail fast on a bad endpoint/bucket instead of at first Put.
	if _, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(cfg.Bucket)}); err != nil {
		return nil, fmt.Errorf("blobstore: s3 bucket %q not reachable at %q: %w", cfg.Bucket, cfg.Endpoint, err)
	}
	return &S3Store{client: client, bucket: cfg.Bucket, prefix: prefix}, nil
}

func (s *S3Store) key(digest string) string {
	digest = strings.TrimPrefix(digest, "sha256:")
	if len(digest) < 2 {
		return s.prefix + "/" + digest
	}
	return s.prefix + "/" + digest[:2] + "/" + digest[2:]
}

func (s *S3Store) Put(ctx context.Context, digest string, r io.Reader) (string, bool, error) {
	digest = strings.TrimPrefix(digest, "sha256:")
	if digest != "" {
		// Already present? S3 Put is idempotent for identical bytes anyway, but a
		// HEAD avoids re-uploading a large object.
		if _, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
			Bucket: aws.String(s.bucket), Key: aws.String(s.key(digest)),
		}); err == nil {
			return digest, false, nil
		}
	}
	// Buffer to compute the digest (and to set ContentLength, which the SDK needs
	// for a non-seekable stream). Large objects are bounded by the caller's
	// max-body; for true streaming uploads the LFS handler uses PutStream.
	data, err := io.ReadAll(r)
	if err != nil {
		return "", false, err
	}
	got := sha256hex(data)
	if digest != "" && got != digest {
		return "", false, errors.New("blobstore: digest mismatch: got " + got + " want " + digest)
	}
	digest = got
	if _, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(s.key(digest)),
		Body:          bytes.NewReader(data),
		ContentLength: aws.Int64(int64(len(data))),
	}); err != nil {
		return "", false, err
	}
	return digest, true, nil
}

func (s *S3Store) Open(ctx context.Context, digest string) (io.ReadCloser, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(s.key(digest)),
	})
	if err != nil {
		return nil, asNotFound(err)
	}
	return out.Body, nil
}

func (s *S3Store) Stat(ctx context.Context, digest string) (int64, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(s.key(digest)),
	})
	if err != nil {
		return 0, asNotFound(err)
	}
	if out.ContentLength == nil {
		return 0, nil
	}
	return *out.ContentLength, nil
}

func (s *S3Store) Delete(ctx context.Context, digest string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(s.key(digest)),
	})
	return err
}

// asNotFound maps S3's 404 variants to ErrNotFound so callers treat a missing
// object uniformly across backends.
func asNotFound(err error) error {
	var nsk *types.NoSuchKey
	if errors.As(err, &nsk) {
		return ErrNotFound
	}
	var nf *types.NotFound
	if errors.As(err, &nf) {
		return ErrNotFound
	}
	if strings.Contains(err.Error(), "StatusCode: 404") || strings.Contains(err.Error(), "NotFound") {
		return ErrNotFound
	}
	return err
}
