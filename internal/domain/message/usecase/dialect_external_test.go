package messageusecase_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/kernel"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	sqlitetable "github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/stretchr/testify/require"
)

// The blackbox quota tests write a little state directly, bypassing the
// repositories: backdating a soft delete so retention cleanup sees it. Those
// statements name a dialect's table package, so they sit behind these helpers
// rather than hard-wiring SQLite.

// backendIsPostgres reports whether -test.db selected PostgreSQL.
func backendIsPostgres() bool {
	return testrepos.DBImplementation() == "postgres"
}

// expireEntryOfMessage backdates folder_entries.deleted_at for every entry of
// msgID, mirroring what the quota fixture used to inline.
func expireEntryOfMessage(t *testing.T, ctx context.Context, db sqlcommon.DB, msgID uuid.UUID, to time.Time) {
	t.Helper()

	if backendIsPostgres() {
		_, err := db.Exec(ctx, table.FolderEntries.UPDATE().
			SET(table.FolderEntries.DeletedAt.SET(j.Int64(to.UnixMilli()))).
			WHERE(table.FolderEntries.MessageID.EQ(kernel.ULID(msgID))))
		require.NoError(t, err)
		return
	}

	_, err := db.Exec(ctx, sqlitetable.FolderEntries.UPDATE().
		SET(sqlitetable.FolderEntries.DeletedAt.SET(j.Int64(to.UnixMilli()))).
		WHERE(sqlitetable.FolderEntries.MessageID.EQ(sqlite.ULID(msgID))))
	require.NoError(t, err)
}
