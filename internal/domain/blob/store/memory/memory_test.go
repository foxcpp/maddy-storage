package storememory_test

import (
	"context"
	"io"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/stretchr/testify/require"
)

func TestMemoryStore_StoreOnly(t *testing.T) {
	// Deliberate: the copy-fallback strategy must be exercised against a real
	// blob.Store, not a mock that happens to be able to rename.
	var s blob.Store = storememory.New()
	_, ok := s.(blob.RenameStore)
	require.False(t, ok)
}

func readMemoryBlob(t *testing.T, s blob.Store, name string) string {
	t.Helper()

	r, err := s.Open(context.Background(), name)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(b)
}

func TestMemoryCreateDoesNotPublishUntilClose(t *testing.T) {
	s := storememory.New()

	w, err := s.Create(context.Background(), "obj")
	require.NoError(t, err)

	_, err = s.Open(context.Background(), "obj")
	require.True(t, blob.IsNotFound(err), "name must not be readable before Close, got %v", err)

	_, err = io.WriteString(w, "payload")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	require.Equal(t, "payload", readMemoryBlob(t, s, "obj"))
}

func TestMemoryCreateOnTakenNameReturnsErrExists(t *testing.T) {
	s := storememory.New()
	ctx := context.Background()

	w, err := s.Create(ctx, "obj")
	require.NoError(t, err)
	_, err = io.WriteString(w, "first")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	_, err = s.Create(ctx, "obj")
	require.ErrorIs(t, err, blob.ErrExists, "Create must not replace a published object")
	require.Equal(t, "first", readMemoryBlob(t, s, "obj"))
}

func TestMemoryConcurrentCreatePublishesOneObject(t *testing.T) {
	s := storememory.New()
	ctx := context.Background()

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

	require.Equal(t, "winner", readMemoryBlob(t, s, "obj"))
	require.Len(t, s.Blobs, 1, "the losing write must not be stored")
}

func TestMemoryAbortLeavesNothingBehind(t *testing.T) {
	s := storememory.New()

	w, err := s.Create(context.Background(), "obj")
	require.NoError(t, err)
	_, err = io.WriteString(w, "discarded")
	require.NoError(t, err)
	require.NoError(t, w.Abort())

	_, err = s.Open(context.Background(), "obj")
	require.True(t, blob.IsNotFound(err), "an aborted write must not be readable")
	require.Zero(t, s.Len())
}

func TestMemoryCreateAfterAbortReusesTheName(t *testing.T) {
	s := storememory.New()
	ctx := context.Background()

	w, err := s.Create(ctx, "obj")
	require.NoError(t, err)
	require.NoError(t, w.Abort())

	w, err = s.Create(ctx, "obj")
	require.NoError(t, err, "an aborted name must be free again")
	_, err = io.WriteString(w, "second try")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	require.Equal(t, "second try", readMemoryBlob(t, s, "obj"))
}

func TestMemoryCloseAfterAbortAndAbortAfterCloseAreNoOps(t *testing.T) {
	s := storememory.New()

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
	require.Equal(t, "kept", readMemoryBlob(t, s, "other"))
}
