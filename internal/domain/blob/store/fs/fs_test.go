package storefs_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	"github.com/stretchr/testify/require"
)

// nlinkSupported reports whether nlinkOf (fs_unix_test.go) can read a POSIX
// link count. See fs_nonunix_test.go for the stub used elsewhere.
var nlinkSupported = runtime.GOOS != "windows" && runtime.GOOS != "plan9"

func newRenameStore(t *testing.T) (blob.RenameStore, string) {
	t.Helper()
	dir := t.TempDir()

	st := storefs.NewTest(t, dir)

	s, ok := st.(blob.RenameStore)
	require.True(t, ok, "filesystem store must implement blob.RenameStore")
	return s, dir
}

func writeBlob(t *testing.T, s blob.Store, name, content string) {
	t.Helper()
	w, err := s.Create(context.Background(), name)
	require.NoError(t, err)
	_, err = io.WriteString(w, content)
	require.NoError(t, err)
	require.NoError(t, w.Close())
}

func readBlob(t *testing.T, s blob.Store, name string) string {
	t.Helper()
	r, err := s.Open(context.Background(), name)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(b)
}

func TestRenameToFreeName(t *testing.T) {
	rs, dir := newRenameStore(t)
	s := rs.(blob.Store)
	writeBlob(t, s, "gen", "payload")
	before, err := os.Stat(filepath.Join(dir, "gen"))
	require.NoError(t, err)

	require.NoError(t, rs.Rename(context.Background(), "gen", "dedup/abc"))

	require.Equal(t, "payload", readBlob(t, s, "dedup/abc"))
	_, err = os.Stat(filepath.Join(dir, "gen"))
	require.ErrorIs(t, err, os.ErrNotExist)

	after, err := os.Stat(filepath.Join(dir, "dedup/abc"))
	require.NoError(t, err)
	require.True(t, os.SameFile(before, after),
		"destination must be the same inode as the source, proving a link-based publish")

	if nlinkSupported {
		nlink, err := nlinkOf(filepath.Join(dir, "dedup/abc"))
		require.NoError(t, err)
		require.Equal(t, uint64(1), nlink,
			"destination must have a single link so deleting it frees the content")
	}
}

func TestRenameOntoExistingNameReturnsErrExists(t *testing.T) {
	rs, dir := newRenameStore(t)
	s := rs.(blob.Store)
	writeBlob(t, s, "gen", "new")
	writeBlob(t, s, "dedup/abc", "old")

	err := rs.Rename(context.Background(), "gen", "dedup/abc")
	require.ErrorIs(t, err, blob.ErrExists)

	require.Equal(t, "old", readBlob(t, s, "dedup/abc"), "destination must not be replaced")
	require.Equal(t, "new", readBlob(t, s, "gen"), "source must survive a failed rename")
	require.FileExists(t, filepath.Join(dir, "gen"))
}

// Names that must be rejected before anything touches the filesystem.
const (
	escapeName   = "../escape"
	absoluteName = "/abs"
)

func TestRenameRejectsNonLocalNames(t *testing.T) {
	for _, tc := range []struct{ oldName, newName string }{
		{"gen", escapeName},
		{"gen", absoluteName},
		{escapeName, "dedup/abc"},
	} {
		rs, dir := newRenameStore(t)
		s := rs.(blob.Store)
		writeBlob(t, s, "gen", "payload")

		err := rs.Rename(context.Background(), tc.oldName, tc.newName)
		require.Error(t, err, "%v -> %v", tc.oldName, tc.newName)

		entries := entries(t, dir)
		require.Len(t, entries, 1, "nothing may be created")
		require.Equal(t, "gen", entries[0], "source must not be removed")
	}
}
