// Package stores3 implements blob.Store on top of S3-compatible storage.
//
// Bytes are staged in a private local file and published only on Close using
// If-None-Match: * on either a single PUT or the final multipart completion.
// The store never falls back to unconditional publication and does not
// implement blob.RenameStore.
package stores3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
)

// Credential provider names matching the legacy maddy S3 configuration.
const (
	CredsTypeAccessKey = "access_key"
	CredsTypeFileMinio = "file_minio"
	CredsTypeFileAWS   = "file_aws"
	CredsTypeIAM       = "iam"
)

// DefaultMultipartThreshold is the object size above which publication uses a
// multipart upload. Parts are private to the upload until the conditional
// completion commits them.
const DefaultMultipartThreshold = 16 * 1024 * 1024

// TestMultipartThreshold lets tests force the multipart publication path
// without allocating multi-megabyte payloads. Exported only so the external
// test package can reference it; it is not a production default.
const TestMultipartThreshold = 64 * 1024

const (
	// minPartSize is the smallest part size accepted by S3 for non-final parts.
	minPartSize = 5 * 1024 * 1024
	// commitAbortTimeout bounds best-effort aborts of failed multipart uploads.
	commitAbortTimeout = 5 * time.Second
)

// Config configures an S3 blob store. The bucket must already exist; this
// package never provisions buckets.
type Config struct {
	Endpoint  string
	Secure    bool
	Region    string
	Bucket    string
	Prefix    string
	AccessKey string
	SecretKey string
	// CredsType selects the credential provider. Empty defaults to access_key.
	// Accepted values: access_key, file_minio, file_aws, iam.
	CredsType string
	// MultipartThreshold overrides DefaultMultipartThreshold when positive.
	// Intended for tests and internal tuning rather than routine configuration.
	MultipartThreshold int64
}

// Store implements blob.Store using conditional S3 writes.
type Store struct {
	cfg       Config
	core      *minio.Core
	threshold int64
	// bucketOK caches a confirmed bucket existence check used by the Create
	// fast path to distinguish a missing key from a missing bucket on HEAD.
	bucketOK atomic.Bool
}

// New validates cfg and constructs an S3 blob store. It does not contact the
// endpoint or create the bucket.
func New(cfg Config) (blob.Store, error) {
	if cfg.Endpoint == "" {
		return nil, errors.New("s3: endpoint not set")
	}
	if cfg.Bucket == "" {
		return nil, errors.New("s3: bucket not set")
	}

	credsType := cfg.CredsType
	if credsType == "" {
		credsType = CredsTypeAccessKey
	}

	var creds *credentials.Credentials
	switch credsType {
	case CredsTypeAccessKey:
		if cfg.AccessKey == "" || cfg.SecretKey == "" {
			return nil, errors.New("s3: access_key credentials require access_key and secret_key")
		}
		creds = credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, "")
	case CredsTypeFileMinio:
		creds = credentials.NewFileMinioClient("", "")
	case CredsTypeFileAWS:
		creds = credentials.NewFileAWSCredentials("", "")
	case CredsTypeIAM:
		creds = credentials.NewIAM("")
	default:
		return nil, fmt.Errorf("s3: unknown credentials provider %q", cfg.CredsType)
	}

	baseTransport, err := minio.DefaultTransport(cfg.Secure)
	if err != nil {
		return nil, fmt.Errorf("s3: build transport: %w", err)
	}

	core, err := minio.NewCore(cfg.Endpoint, &minio.Options{
		Creds:     creds,
		Secure:    cfg.Secure,
		Region:    cfg.Region,
		Transport: baseTransport,
		// Retransmission of a publishing request could commit once and then
		// replay into a 412 that would hide the earlier commit.
		MaxRetries: 1,
	})
	if err != nil {
		return nil, fmt.Errorf("s3: create client: %w", err)
	}

	threshold := cfg.MultipartThreshold
	if threshold <= 0 {
		threshold = DefaultMultipartThreshold
	}

	return &Store{
		cfg:       cfg,
		core:      core,
		threshold: threshold,
	}, nil
}

func (s *Store) objectKey(path string) string {
	return s.cfg.Prefix + path
}

// Create verifies with a HEAD fast path that the key is not already occupied,
// then returns a writer staging bytes in a private temporary file. The HEAD is
// only an optimization; Close arbitrates with a conditional publish.
func (s *Store) Create(ctx context.Context, path string) (blob.Writer, error) {
	key := s.objectKey(path)

	exists, err := s.objectExists(ctx, key)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, fmt.Errorf("s3: create %s: %w", key, blob.ErrExists)
	}

	f, err := os.CreateTemp("", ".maddy-s3-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("s3: create spool file: %w", err)
	}

	return &writer{
		store:    s,
		ctx:      ctx,
		key:      key,
		file:     f,
		tempPath: f.Name(),
	}, nil
}

func (s *Store) objectExists(ctx context.Context, key string) (bool, error) {
	_, err := s.core.StatObject(ctx, s.cfg.Bucket, key, minio.StatObjectOptions{})
	if err == nil {
		return true, nil
	}

	if !isMissingKey(err) {
		return false, fmt.Errorf("s3: head %s: %w", key, err)
	}

	// HEAD responses carry no body, so a missing bucket also looks like a
	// missing key. Confirm the bucket exists before accepting a write.
	if !s.bucketOK.Load() {
		ok, berr := s.core.BucketExists(ctx, s.cfg.Bucket)
		if berr != nil {
			return false, fmt.Errorf("s3: check bucket %s: %w", s.cfg.Bucket, berr)
		}
		if !ok {
			return false, fmt.Errorf("s3: bucket %s does not exist", s.cfg.Bucket)
		}
		s.bucketOK.Store(true)
	}

	return false, nil
}

// Open fetches the object eagerly with GET so a missing key is reported as
// blob.ErrNotFound immediately. Missing bucket and access errors stay errors
// and are not classified as absent.
func (s *Store) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	key := s.objectKey(path)
	body, _, _, err := s.core.GetObject(ctx, s.cfg.Bucket, key, minio.GetObjectOptions{})
	if err != nil {
		if isMissingKey(err) {
			return nil, fmt.Errorf("s3: open %s: %w", key, blob.ErrNotFound)
		}
		return nil, fmt.Errorf("s3: open %s: %w", key, err)
	}
	return body, nil
}

// Delete removes the object. S3 reports success for an absent key, so deleting
// a missing key is idempotent.
func (s *Store) Delete(ctx context.Context, path string) error {
	key := s.objectKey(path)
	if err := s.core.RemoveObject(ctx, s.cfg.Bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("s3: delete %s: %w", key, err)
	}
	return nil
}

func isMissingKey(err error) bool {
	resp := minio.ToErrorResponse(err)
	if resp.Code == minio.NoSuchKey {
		return true
	}
	// Open relies on a standard S3 XML error body to distinguish a missing key
	// from other 404 sources: only Create disambiguates a bodiless HEAD 404 via
	// BucketExists, so a non-standard endpoint returning a bodiless 404 on GET
	// is reported as a missing key.
	return resp.StatusCode == http.StatusNotFound && resp.Code == ""
}

var _ blob.Store = (*Store)(nil)
