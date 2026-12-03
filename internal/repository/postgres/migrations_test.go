//go:build postgres

package postgres_test

import (
	"context"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	ps "github.com/go-jet/jet/v2/postgres"
	"github.com/stretchr/testify/require"
)

func TestMigrationsUpDown(t *testing.T) {
	db := openTestDB(t, postgres.Cfg{})
	ctx := context.Background()

	// A database opened without MigrateOnOpen has no schema yet.
	_, err := db.Exec(ctx, rawSQL(`SELECT count(*) FROM accounts`))
	require.Error(t, err, "empty database must not have the schema")

	require.NoError(t, db.MigrationsUp(ctx))
	require.True(t, tableExists(t, ctx, db, "accounts"))
	require.Equal(t, 0, countAccounts(t, ctx, db), "accounts must exist and be empty")
	require.Equal(t, int64(1), appliedMigrationVersion(t, ctx, db))

	// goose's Provider.Down steps a single version, which is the whole schema
	// today.
	require.NoError(t, db.MigrationsDown(ctx))
	require.False(t, tableExists(t, ctx, db, "accounts"))
}

func TestMigrateOnOpen(t *testing.T) {
	db := newTestDB(t)

	require.True(t, tableExists(t, context.Background(), db, "accounts"))
	require.Equal(t, int64(1), appliedMigrationVersion(t, context.Background(), db))
}

func tableExists(t *testing.T, ctx context.Context, db postgres.DB, name string) bool {
	t.Helper()

	var dest struct{ N int64 }
	stmt := ps.SELECT(ps.COUNT(ps.STAR).AS("n")).
		FROM(ps.NewTable("information_schema", "tables", "",
			ps.StringColumn("table_name"))).
		WHERE(ps.RawBool(`table_name = @name AND table_schema = 'public'`,
			ps.RawArgs{"@name": name}))

	require.NoError(t, db.Query(ctx, stmt, &dest))
	return dest.N > 0
}

// appliedMigrationVersion reads goose's bookkeeping table directly. It is
// created by goose, not by the jet generator, so there is no bound table for
// it.
func appliedMigrationVersion(t *testing.T, ctx context.Context, db postgres.DB) int64 {
	t.Helper()

	var dest struct{ Version int64 }
	stmt := ps.RawStatement(`SELECT max(version_id) AS "version" FROM goose_db_version`)

	require.NoError(t, db.Query(ctx, stmt, &dest))
	return dest.Version
}
