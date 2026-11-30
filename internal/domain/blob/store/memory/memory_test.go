package storememory_test

import (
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
