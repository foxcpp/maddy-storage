// Package s3mock provides an isolated gofakes3 HTTP server for blob store
// tests. It uses only httptest and memory storage, never real credentials or
// external services.
package s3mock

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"

	stores3 "github.com/foxcpp/maddy-storage/internal/domain/blob/store/s3"
)

// SecretCredentials returns placeholder static credentials for the mock bucket.
// gofakes3 does not validate signatures or credentials.
func SecretCredentials() (accessKey, secretKey string) {
	return "test-access-key", "test-secret-key"
}

// New starts an in-memory gofakes3 server with a seeded bucket and returns a
// Config pointing at it. The backend and bucket live only in memory and are
// discarded when the test finishes; cleanup shuts down the HTTP server.
func New(t testing.TB) stores3.Config {
	t.Helper()

	backend := s3mem.New()
	const bucket = "blobtest"
	if err := backend.CreateBucket(bucket); err != nil {
		t.Fatalf("s3mock: create bucket: %v", err)
	}

	fake := gofakes3.New(backend, gofakes3.WithTimeSkewLimit(0))
	srv := httptest.NewServer(fake.Server())
	t.Cleanup(func() {
		srv.Close()
	})

	accessKey, secretKey := SecretCredentials()
	endpoint := strings.TrimPrefix(srv.URL, "http://")
	return stores3.Config{
		Endpoint:  endpoint,
		Secure:    false,
		Region:    "us-east-1",
		AccessKey: accessKey,
		SecretKey: secretKey,
		Bucket:    bucket,
		CredsType: stores3.CredsTypeAccessKey,
	}
}
