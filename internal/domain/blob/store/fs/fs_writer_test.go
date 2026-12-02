package storefs_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	"github.com/stretchr/testify/require"
)

// newBlobStore returns the narrow store together with its root. The writer
// contract is part of blob.Store, so the tests below deliberately do not reach
// for the rename extension.
func newBlobStore(t *testing.T) (blob.Store, string) {
	t.Helper()

	dir := t.TempDir()
	return storefs.NewTest(t, dir), dir
}

// entries returns the non-directory entries under root, so a leftover staging
// file is visible to a test as an extra name.
func entries(t *testing.T, root string) []string {
	t.Helper()

	var names []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		names = append(names, filepath.ToSlash(rel))
		return nil
	})
	require.NoError(t, err)
	return names
}

func TestCreateDoesNotPublishUntilClose(t *testing.T) {
	s, _ := newBlobStore(t)

	w, err := s.Create(context.Background(), "obj")
	require.NoError(t, err)

	// The name must stay unreadable while the write is in progress: a reader
	// that saw a half-written object would be a correctness bug, not a race.
	_, err = s.Open(context.Background(), "obj")
	require.True(t, blob.IsNotFound(err), "name must not be readable before Close, got %v", err)

	_, err = io.WriteString(w, "payload")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	require.Equal(t, "payload", readBlob(t, s, "obj"))
}

func TestCreateOnTakenNameReturnsErrExists(t *testing.T) {
	s, _ := newBlobStore(t)
	writeBlob(t, s, "obj", "first")

	_, err := s.Create(context.Background(), "obj")
	require.ErrorIs(t, err, blob.ErrExists)

	require.Equal(t, "first", readBlob(t, s, "obj"), "Create must not replace a published object")
}

func TestConcurrentCreatePublishesOneObject(t *testing.T) {
	s, dir := newBlobStore(t)
	ctx := context.Background()

	// Two writers may stage the same name at once; only the first Close
	// publishes, and the loser learns the name was taken instead of clobbering
	// it.
	first, err := s.Create(ctx, "obj")
	require.NoError(t, err)
	second, err := s.Create(ctx, "obj")
	require.NoError(t, err)

	_, err = io.WriteString(first, "winner")
	require.NoError(t, err)
	_, err = io.WriteString(second, "loser")
	require.NoError(t, err)

	require.NoError(t, first.Close())
	require.ErrorIs(t, second.Close(), blob.ErrExists)

	require.Equal(t, "winner", readBlob(t, s, "obj"))
	require.Equal(t, []string{"obj"}, entries(t, dir),
		"the losing write must not leave its staging file behind")
}

func TestAbortLeavesNothingBehind(t *testing.T) {
	s, dir := newBlobStore(t)

	w, err := s.Create(context.Background(), "obj")
	require.NoError(t, err)
	_, err = io.WriteString(w, "discarded")
	require.NoError(t, err)
	require.NoError(t, w.Abort())

	_, err = s.Open(context.Background(), "obj")
	require.True(t, blob.IsNotFound(err), "an aborted write must not be readable")
	require.Empty(t, entries(t, dir), "an aborted write must not leave files behind")
}

func TestCreateAfterAbortReusesTheName(t *testing.T) {
	s, _ := newBlobStore(t)
	ctx := context.Background()

	w, err := s.Create(ctx, "obj")
	require.NoError(t, err)
	require.NoError(t, w.Abort())

	w, err = s.Create(ctx, "obj")
	require.NoError(t, err, "an aborted name must be free again")
	_, err = io.WriteString(w, "second try")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	require.Equal(t, "second try", readBlob(t, s, "obj"))
}

func TestCloseAfterAbortAndAbortAfterCloseAreNoOps(t *testing.T) {
	s, _ := newBlobStore(t)

	w, err := s.Create(context.Background(), "obj")
	require.NoError(t, err)
	require.NoError(t, w.Abort())
	require.NoError(t, w.Close(), "Close after Abort must not publish anything")
	_, err = s.Open(context.Background(), "obj")
	require.True(t, blob.IsNotFound(err))

	w, err = s.Create(context.Background(), "other")
	require.NoError(t, err)
	_, err = io.WriteString(w, "kept")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, w.Abort(), "Abort after Close must not remove a published object")
	require.Equal(t, "kept", readBlob(t, s, "other"))
}

func TestCreateRejectsNonLocalNames(t *testing.T) {
	s, dir := newBlobStore(t)

	for _, name := range []string{escapeName, absoluteName} {
		_, err := s.Create(context.Background(), name)
		require.Error(t, err, "name %q", name)
	}

	require.Empty(t, entries(t, dir), "a rejected name must not create anything")
}
