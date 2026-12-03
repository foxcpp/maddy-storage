package messagesqlite_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/stretchr/testify/require"
)

// sqliteDialect implements fixtureDialect over the SQLite table package. The
// bodies are the direct-SQL helpers the suite used to inline, moved here
// verbatim.
type sqliteDialect struct {
	db sqlcommon.DB
}

func newSQLiteDialect(t *testing.T, db sqlcommon.DB) fixtureDialect {
	t.Helper()

	if _, ok := db.(sqlite.DB); !ok {
		t.Fatalf("sqlite dialect requires a sqlite.DB, got %T", db)
	}
	return sqliteDialect{db: db}
}

func (d sqliteDialect) Flags(t *testing.T, ctx context.Context) []model.MessageFlags {
	t.Helper()

	var flags []model.MessageFlags
	require.NoError(t, d.db.Query(ctx, table.MessageFlags.SELECT(table.MessageFlags.AllColumns), &flags))
	return flags
}

func (d sqliteDialect) BackdateEntryDeletedAt(t *testing.T, ctx context.Context, db sqlcommon.DB, msgID uuid.UUID, to time.Time) {
	t.Helper()

	_, err := db.Exec(ctx, table.FolderEntries.UPDATE().
		SET(table.FolderEntries.DeletedAt.SET(j.Int64(to.UnixMilli()))).
		WHERE(table.FolderEntries.MessageID.EQ(j.Blob(msgID[:]))))
	require.NoError(t, err)
}

func (d sqliteDialect) Entries(t *testing.T, ctx context.Context) []model.FolderEntries {
	t.Helper()

	var entries []model.FolderEntries
	require.NoError(t, d.db.Query(ctx, table.FolderEntries.SELECT(table.FolderEntries.AllColumns), &entries))
	return entries
}

func (d sqliteDialect) EntriesOfMessage(t *testing.T, ctx context.Context, db sqlcommon.DB, msgID uuid.UUID) []model.FolderEntries {
	t.Helper()

	var rows []model.FolderEntries
	require.NoError(t, db.Query(ctx, table.FolderEntries.SELECT(table.FolderEntries.AllColumns).
		WHERE(table.FolderEntries.MessageID.EQ(sqlite.ULID(msgID))), &rows))
	return rows
}

func (d sqliteDialect) IMAPFolders(t *testing.T, ctx context.Context, db sqlcommon.DB, ids ...uuid.UUID) []model.ImapFolders {
	t.Helper()

	var rows []model.ImapFolders
	require.NoError(t, db.Query(ctx, table.ImapFolders.SELECT(table.ImapFolders.AllColumns).
		WHERE(table.ImapFolders.FolderID.IN(sqlite.ULIDList(ids)...)), &rows))
	return rows
}

func (d sqliteDialect) InsertCounter(t *testing.T, ctx context.Context, db sqlcommon.DB, extID string, copies int64) {
	t.Helper()

	_, err := db.Exec(ctx, table.MessagesExternalIDCounters.INSERT(
		table.MessagesExternalIDCounters.ExternalID,
		table.MessagesExternalIDCounters.Copies,
	).VALUES(extID, copies))
	require.NoError(t, err)
}

func (d sqliteDialect) SetPendingSince(t *testing.T, ctx context.Context, db sqlcommon.DB, extID string, stamp int64) {
	t.Helper()

	_, err := db.Exec(ctx, table.MessagesExternalIDCounters.UPDATE().
		SET(table.MessagesExternalIDCounters.PendingSince.SET(j.Int(stamp))).
		WHERE(table.MessagesExternalIDCounters.ExternalID.EQ(j.String(extID))))
	require.NoError(t, err)
}

func (d sqliteDialect) CounterRow(t *testing.T, ctx context.Context, db sqlcommon.DB, extID string) model.MessagesExternalIDCounters {
	t.Helper()

	var row model.MessagesExternalIDCounters
	require.NoError(t, db.Query(ctx, j.SELECT(table.MessagesExternalIDCounters.AllColumns).
		FROM(table.MessagesExternalIDCounters).
		WHERE(table.MessagesExternalIDCounters.ExternalID.EQ(j.String(extID))), &row))
	return row
}

func (d sqliteDialect) InsertFolder(t *testing.T, ctx context.Context, db sqlcommon.DB, m model.Folders) {
	t.Helper()

	_, err := db.Exec(ctx, table.Folders.INSERT(table.Folders.AllColumns).MODEL(m))
	require.NoError(t, err)
}

func (d sqliteDialect) InsertAccount(t *testing.T, ctx context.Context, db sqlcommon.DB, m model.Accounts) {
	t.Helper()

	_, err := db.Exec(ctx, table.Accounts.INSERT(table.Accounts.AllColumns).MODEL(m))
	require.NoError(t, err)
}

func (d sqliteDialect) InsertEntry(t *testing.T, ctx context.Context, db sqlcommon.DB, m model.FolderEntries) {
	t.Helper()

	_, err := db.Exec(ctx, table.FolderEntries.INSERT(table.FolderEntries.AllColumns).MODEL(m))
	require.NoError(t, err)
}

func (d sqliteDialect) InsertIMAPFolder(t *testing.T, ctx context.Context, db sqlcommon.DB, m model.ImapFolders) {
	t.Helper()

	_, err := db.Exec(ctx, table.ImapFolders.INSERT(table.ImapFolders.AllColumns).MODEL(m))
	require.NoError(t, err)
}
