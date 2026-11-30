package blob_test

import (
	"context"
	"errors"
	"io/fs"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/stretchr/testify/require"
)

type renamingStore struct{ blob.StubStore }

func (renamingStore) Rename(ctx context.Context, oldName, newName string) error { return nil }

var _ blob.Store = renamingStore{}

func TestStubStoreDoesNotImplementRenameStore(t *testing.T) {
	_, ok := any(blob.StubStore{}).(blob.RenameStore)
	require.False(t, ok)
}

func TestStoreImplementingRenameIsDetected(t *testing.T) {
	_, ok := any(renamingStore{}).(blob.RenameStore)
	require.True(t, ok)
}

func TestIsNotFound(t *testing.T) {
	require.True(t, blob.IsNotFound(blob.ErrNotFound))
	require.True(t, blob.IsNotFound(&fs.PathError{Op: "open", Path: "x", Err: fs.ErrNotExist}))
	require.False(t, blob.IsNotFound(errors.New("boom")))
	require.False(t, blob.IsNotFound(nil))
}
