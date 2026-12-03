package repospostgres_test

import (
	"context"
	"errors"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	repospostgres "github.com/foxcpp/maddy-storage/internal/pkg/repos/postgres"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/stretchr/testify/require"
)

// TestContainerSatisfiesRepos pins the container contract: every accessor is
// non-nil, including Quota, and the transaction-scoped container exposes the
// same six repositories.
func TestContainerSatisfiesRepos(t *testing.T) {
	if testing.Short() {
		t.Skip("fixture starts a database")
	}

	db, rc := testrepos.New(t)
	require.NotNil(t, db)
	require.NotNil(t, rc.Account())
	require.NotNil(t, rc.Folder())
	require.NotNil(t, rc.IMAPFolder())
	require.NotNil(t, rc.Message())
	require.NotNil(t, rc.ChangeLog())
	require.NotNil(t, rc.Quota(), "Quota() must be wired, not nil")

	err := rc.Tx(context.Background(), nil, func(ctx context.Context, r repos.Repos) error {
		require.NotNil(t, r.Account())
		require.NotNil(t, r.Folder())
		require.NotNil(t, r.IMAPFolder())
		require.NotNil(t, r.Message())
		require.NotNil(t, r.ChangeLog())
		require.NotNil(t, r.Quota())
		return errRollback
	})
	require.ErrorIs(t, err, errRollback)
}

var errRollback = errors.New("rollback")

// TestNewDirectWiresEveryParameter guards the trailing quota parameter: a
// container built from explicit repositories must report the exact ones it was
// given, and Quota in particular is easy to drop because it is last.
func TestNewDirectWiresEveryParameter(t *testing.T) {
	if testing.Short() {
		t.Skip("fixture starts a database")
	}
	if testrepos.DBImplementation() != "postgres" {
		t.Skip("NewDirect takes the PostgreSQL driver, so it is postgres-arm only")
	}

	db, rc := testrepos.Postgres(t)

	direct := repospostgres.NewDirect(
		db,
		rc.Account(),
		rc.Folder(),
		rc.IMAPFolder(),
		rc.Message(),
		rc.ChangeLog(),
		rc.Quota(),
	)
	require.NotNil(t, direct)

	require.NotNil(t, direct.Account())
	require.NotNil(t, direct.Folder())
	require.NotNil(t, direct.IMAPFolder())
	require.NotNil(t, direct.Message())
	require.NotNil(t, direct.ChangeLog())
	require.Equal(t, rc.Quota(), direct.Quota(), "NewDirect must keep the quota parameter")
}
