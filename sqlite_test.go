package maddystorage

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/stretchr/testify/require"
)

func TestNewUsingSQLiteRequiresLockDirectoryBeforeOpeningDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	_, err := NewUsingSQLite(DefaultsSQLite, path, StubAuth{}, blob.StubStore{}, blob.StubStore{})
	require.Error(t, err)
	_, err = os.Stat(path)
	require.True(t, os.IsNotExist(err), "database must not be created without a lock directory")
}

func TestNewUsingSQLiteCreatesLockDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "locks")
	cfg := DefaultsSQLite
	cfg.LockDir = dir
	_, err := NewUsingSQLite(cfg, filepath.Join(t.TempDir(), "test.db"), StubAuth{}, blob.StubStore{}, blob.StubStore{})
	require.NoError(t, err)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
}

func TestNewUsingSQLiteRejectsInvalidLockDirectoryBeforeOpeningDB(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0600))
	path := filepath.Join(dir, "test.db")
	cfg := DefaultsSQLite
	cfg.LockDir = filepath.Join(file, "locks")
	_, err := NewUsingSQLite(cfg, path, StubAuth{}, blob.StubStore{}, blob.StubStore{})
	require.Error(t, err)
	_, err = os.Stat(path)
	require.True(t, os.IsNotExist(err), "database must not be created when the lock directory is invalid")
}

// TestDefaultsSQLiteCarriesDeduplicationDefaults pins that the documented
// deduplication defaults travel with the container. A caller that starts from
// DefaultsSQLite gets them without naming a single value; the feature itself
// stays off, so default behaviour is unchanged.
func TestDefaultsSQLiteCarriesDeduplicationDefaults(t *testing.T) {
	require.Equal(t, dedup.DefaultConfig(false), DefaultsSQLite.Deduplicate)
}

// TestDefaultsSQLiteEnablesDocumentedDeduplication pins the regression the
// defaults exist for: enabling deduplication the way cmd/imapd does — start
// from DefaultsSQLite, set Enabled — must yield exactly the documented
// configuration. If a field is ever dropped from DefaultsSQLite, this fails
// even though enabling still "works", because the defaults would silently
// degrade to zero values.
func TestDefaultsSQLiteEnablesDocumentedDeduplication(t *testing.T) {
	cfg := DefaultsSQLite
	cfg.Deduplicate.Enabled = true

	require.Equal(t, dedup.DefaultConfig(true), cfg.Deduplicate)
}
