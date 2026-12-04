package messageusecase

import (
	"context"
	"testing"
	"time"
	"uuid"

	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	sqlitetable "github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/stretchr/testify/require"
)

// The message use case tests write a little state directly, bypassing the
// repositories: backdating a soft delete so retention cleanup sees it, pinning
// a tombstone stamp, and reproducing a damaged entry. Those statements name a
// dialect's table package, so they sit behind these two helpers rather than
// hard-wiring SQLite.

// backendIsPostgres reports whether -test.db selected PostgreSQL.
func backendIsPostgres() bool {
	return testrepos.DBImplementation() == "postgres"
}

// dialectULID renders id as the selected backend's binary UUID literal.
func dialectULID(id uuid.UUID) j.BlobExpression {
	if backendIsPostgres() {
		return postgres.ULID(id)
	}
	return sqlite.ULID(id)
}

// expireEntry backdates folder_entries.deleted_at for one entry past the
// suite's retention window.
func expireEntryAt(t *testing.T, ctx context.Context, db sqlcommon.DB, folderID, msgID uuid.UUID, to time.Time) {
	t.Helper()

	if backendIsPostgres() {
		_, err := db.Exec(ctx, table.FolderEntries.UPDATE().
			SET(table.FolderEntries.DeletedAt.SET(j.Int64(to.UnixMilli()))).
			WHERE(table.FolderEntries.FolderID.EQ(postgres.ULID(folderID)).
				AND(table.FolderEntries.MessageID.EQ(postgres.ULID(msgID)))))
		require.NoError(t, err)
		return
	}

	_, err := db.Exec(ctx, sqlitetable.FolderEntries.UPDATE().
		SET(sqlitetable.FolderEntries.DeletedAt.SET(j.Int64(to.UnixMilli()))).
		WHERE(sqlitetable.FolderEntries.FolderID.EQ(sqlite.ULID(folderID)).
			AND(sqlitetable.FolderEntries.MessageID.EQ(sqlite.ULID(msgID)))))
	require.NoError(t, err)
}

// expireEntryByUID backdates folder_entries.deleted_at for one UID.
func expireEntryByUID(t *testing.T, ctx context.Context, db sqlcommon.DB, folderID uuid.UUID, uid uint32, to time.Time) {
	t.Helper()

	if backendIsPostgres() {
		_, err := db.Exec(ctx, table.FolderEntries.UPDATE().
			SET(table.FolderEntries.DeletedAt.SET(j.Int64(to.UnixMilli()))).
			WHERE(table.FolderEntries.FolderID.EQ(postgres.ULID(folderID)).
				AND(table.FolderEntries.UID.EQ(j.Int(int64(uid))))))
		require.NoError(t, err)
		return
	}

	_, err := db.Exec(ctx, sqlitetable.FolderEntries.UPDATE().
		SET(sqlitetable.FolderEntries.DeletedAt.SET(j.Int64(to.UnixMilli()))).
		WHERE(sqlitetable.FolderEntries.FolderID.EQ(sqlite.ULID(folderID)).
			AND(sqlitetable.FolderEntries.UID.EQ(j.Int(int64(uid))))))
	require.NoError(t, err)
}

// setPendingSince pins messages_external_id_counters.pending_since for extID.
func setPendingSince(t *testing.T, ctx context.Context, db sqlcommon.DB, extID string, stamp int64) {
	t.Helper()

	if backendIsPostgres() {
		_, err := db.Exec(ctx, table.MessagesExternalIDCounters.UPDATE().
			SET(table.MessagesExternalIDCounters.PendingSince.SET(j.Int(stamp))).
			WHERE(table.MessagesExternalIDCounters.ExternalID.EQ(j.String(extID))))
		require.NoError(t, err)
		return
	}

	_, err := db.Exec(ctx, sqlitetable.MessagesExternalIDCounters.UPDATE().
		SET(sqlitetable.MessagesExternalIDCounters.PendingSince.SET(j.Int(stamp))).
		WHERE(sqlitetable.MessagesExternalIDCounters.ExternalID.EQ(j.String(extID))))
	require.NoError(t, err)
}

// deleteMessageRaw removes a messages row directly, reproducing the damage the
// ON DELETE SET NULL foreign key leaves behind.
func deleteMessageRaw(t *testing.T, ctx context.Context, db sqlcommon.DB, id uuid.UUID) {
	t.Helper()

	if backendIsPostgres() {
		_, err := db.Exec(ctx, table.Messages.DELETE().
			WHERE(table.Messages.ID.EQ(postgres.ULID(id))))
		require.NoError(t, err)
		return
	}

	_, err := db.Exec(ctx, sqlitetable.Messages.DELETE().
		WHERE(sqlitetable.Messages.ID.EQ(sqlite.ULID(id))))
	require.NoError(t, err)
}
