package messagesqlite_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/kernel"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	ps "github.com/go-jet/jet/v2/postgres"
	"github.com/stretchr/testify/require"
)

// postgresDialect implements fixtureDialect over the PostgreSQL table package.
// The shared model package is byte-identical to the SQLite one (design D3), so
// only the table package and the jet import differ.
type postgresDialect struct {
	db sqlcommon.DB
}

func newPostgresDialect(t *testing.T, db sqlcommon.DB) fixtureDialect {
	t.Helper()

	if _, ok := db.(postgres.DB); !ok {
		t.Fatalf("postgres dialect requires a postgres.DB, got %T", db)
	}
	return postgresDialect{db: db}
}

func (d postgresDialect) Flags(t *testing.T, ctx context.Context) []model.MessageFlags {
	t.Helper()

	var flags []model.MessageFlags
	require.NoError(t, d.db.Query(ctx, table.MessageFlags.SELECT(table.MessageFlags.AllColumns), &flags))
	return flags
}

func (d postgresDialect) BackdateEntryDeletedAt(t *testing.T, ctx context.Context, db sqlcommon.DB, msgID uuid.UUID, to time.Time) {
	t.Helper()

	_, err := db.Exec(ctx, table.FolderEntries.UPDATE().
		SET(table.FolderEntries.DeletedAt.SET(ps.Int64(to.UnixMilli()))).
		WHERE(table.FolderEntries.MessageID.EQ(kernel.ULID(msgID))))
	require.NoError(t, err)
}

func (d postgresDialect) Entries(t *testing.T, ctx context.Context) []model.FolderEntries {
	t.Helper()

	var entries []model.FolderEntries
	require.NoError(t, d.db.Query(ctx, table.FolderEntries.SELECT(table.FolderEntries.AllColumns), &entries))
	return entries
}

func (d postgresDialect) EntriesOfMessage(t *testing.T, ctx context.Context, db sqlcommon.DB, msgID uuid.UUID) []model.FolderEntries {
	t.Helper()

	var rows []model.FolderEntries
	require.NoError(t, db.Query(ctx, table.FolderEntries.SELECT(table.FolderEntries.AllColumns).
		WHERE(table.FolderEntries.MessageID.EQ(kernel.ULID(msgID))), &rows))
	return rows
}

func (d postgresDialect) IMAPFolders(t *testing.T, ctx context.Context, db sqlcommon.DB, ids ...uuid.UUID) []model.ImapFolders {
	t.Helper()

	var rows []model.ImapFolders
	require.NoError(t, db.Query(ctx, table.ImapFolders.SELECT(table.ImapFolders.AllColumns).
		WHERE(table.ImapFolders.FolderID.IN(kernel.ULIDList(ids)...)), &rows))
	return rows
}

func (d postgresDialect) InsertCounter(t *testing.T, ctx context.Context, db sqlcommon.DB, extID string, copies int64) {
	t.Helper()

	_, err := db.Exec(ctx, table.MessagesExternalIDCounters.INSERT(
		table.MessagesExternalIDCounters.ExternalID,
		table.MessagesExternalIDCounters.Copies,
	).VALUES(extID, copies))
	require.NoError(t, err)
}

func (d postgresDialect) SetPendingSince(t *testing.T, ctx context.Context, db sqlcommon.DB, extID string, stamp int64) {
	t.Helper()

	_, err := db.Exec(ctx, table.MessagesExternalIDCounters.UPDATE().
		SET(table.MessagesExternalIDCounters.PendingSince.SET(ps.Int(stamp))).
		WHERE(table.MessagesExternalIDCounters.ExternalID.EQ(ps.String(extID))))
	require.NoError(t, err)
}

func (d postgresDialect) CounterRow(t *testing.T, ctx context.Context, db sqlcommon.DB, extID string) model.MessagesExternalIDCounters {
	t.Helper()

	var row model.MessagesExternalIDCounters
	require.NoError(t, db.Query(ctx, ps.SELECT(table.MessagesExternalIDCounters.AllColumns).
		FROM(table.MessagesExternalIDCounters).
		WHERE(table.MessagesExternalIDCounters.ExternalID.EQ(ps.String(extID))), &row))
	return row
}

func (d postgresDialect) InsertFolder(t *testing.T, ctx context.Context, db sqlcommon.DB, m model.Folders) {
	t.Helper()

	_, err := db.Exec(ctx, table.Folders.INSERT(table.Folders.AllColumns).MODEL(m))
	require.NoError(t, err)
}

func (d postgresDialect) InsertAccount(t *testing.T, ctx context.Context, db sqlcommon.DB, m model.Accounts) {
	t.Helper()

	_, err := db.Exec(ctx, table.Accounts.INSERT(table.Accounts.AllColumns).MODEL(m))
	require.NoError(t, err)
}

func (d postgresDialect) InsertEntry(t *testing.T, ctx context.Context, db sqlcommon.DB, m model.FolderEntries) {
	t.Helper()

	_, err := db.Exec(ctx, table.FolderEntries.INSERT(table.FolderEntries.AllColumns).MODEL(m))
	require.NoError(t, err)
}

func (d postgresDialect) InsertIMAPFolder(t *testing.T, ctx context.Context, db sqlcommon.DB, m model.ImapFolders) {
	t.Helper()

	_, err := db.Exec(ctx, table.ImapFolders.INSERT(table.ImapFolders.AllColumns).MODEL(m))
	require.NoError(t, err)
}
