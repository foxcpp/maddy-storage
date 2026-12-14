// Package blobtest provides the shared blob-store fixture for tests.
package blobtest

import (
	"flag"
	"fmt"
	"os"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	stores3 "github.com/foxcpp/maddy-storage/internal/domain/blob/store/s3"
	"github.com/foxcpp/maddy-storage/internal/pkg/blobtest/s3mock"
)

const (
	envBlobStore = "TEST_BLOB_STORE"
	backendFS    = "fs"
	backendS3    = "s3"
)

// flagBlobStore is the explicit override for the shared fixture backend. An
// empty value falls back to TEST_BLOB_STORE, then to fs.
var flagBlobStore = flag.String("test.blob-store", "",
	"Blob store backend for the shared blob fixture: fs or s3 (default fs; overrides TEST_BLOB_STORE)")

func resolveBackend(flagValue, envValue string) (string, error) {
	value := flagValue
	if value == "" {
		value = envValue
	}
	if value == "" {
		return backendFS, nil
	}

	switch value {
	case backendFS, backendS3:
		return value, nil
	default:
		return "", fmt.Errorf("unknown blob store %q: expected %s or %s", value, backendFS, backendS3)
	}
}

// New returns a fresh isolated blob store for a test. The store is a temporary
// filesystem directory by default, or an isolated mock S3 bucket when
// -test.blob-store=s3 or TEST_BLOB_STORE=s3 is selected.
func New(t testing.TB) blob.Store {
	t.Helper()
	return NewClients(t, 1)[0]
}

// NewClients returns n separately constructed clients backed by one isolated
// store, so shared-object tests can observe one destination through distinct
// clients. Use New for independent fixtures.
func NewClients(t testing.TB, n int) []blob.Store {
	t.Helper()
	if n < 1 {
		t.Fatalf("blobtest: client count must be positive, got %d", n)
	}

	backend, err := resolveBackend(*flagBlobStore, os.Getenv(envBlobStore))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Using blob store %s", backend)

	clients := make([]blob.Store, n)
	switch backend {
	case backendFS:
		root := t.TempDir()
		for i := range clients {
			st, err := storefs.New(root)
			if err != nil {
				t.Fatalf("blobtest: open filesystem store: %v", err)
			}
			clients[i] = st
		}
	case backendS3:
		cfg := s3mock.New(t)
		for i := range clients {
			st, err := stores3.New(cfg)
			if err != nil {
				t.Fatalf("blobtest: construct mock S3 store: %v", err)
			}
			clients[i] = st
		}
	default:
		t.Fatalf("blobtest: unsupported backend %q", backend)
	}
	return clients
}
