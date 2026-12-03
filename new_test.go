package maddystorage_test

import (
	"testing"

	maddystorage "github.com/foxcpp/maddy-storage"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/stretchr/testify/require"
)

// TestNewWiresBackend builds a Container over the backend selected with
// -test.db. It is the one test that exercises both the repository-container arm
// and the searcher/watcher/recents arm of New at once.
func TestNewWiresBackend(t *testing.T) {
	db, _ := testrepos.New(t)

	c, err := maddystorage.New(maddystorage.Components{
		DB:               db,
		TempBlobStore:    storememory.New(),
		MessageBlobStore: storememory.New(),
		Locker:           lockmemory.New(),
	}, maddystorage.Default())
	require.NoError(t, err)

	require.NotNil(t, c.Repos)
	require.NotNil(t, c.Repos.Account())
	require.NotNil(t, c.Repos.Quota())
}
