package foldersqlite_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	foldersqlite "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/stretchr/testify/require"
)

// sqliteDialect implements fixtureDialect over the SQLite repository package.
// The bodies are the direct-SQL helpers the suite used to inline, moved here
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

func (d sqliteDialect) NewRepo() folder.Repo {
	return foldersqlite.New(d.db)
}

func (d sqliteDialect) NewIMAP() folder.IMAPRepo {
	return foldersqlite.NewIMAP(d.db)
}

func (d sqliteDialect) NewWatcher(poll time.Duration, maxEntries int) folder.Watcher {
	return foldersqlite.NewWatcher(foldersqlite.WatcherConfig{
		PollInterval:   poll,
		MaxSyncEntries: maxEntries,
	}, d.db)
}

func (d sqliteDialect) MKMessage(t *testing.T, ctx context.Context, modSeq uint64, totalSize int64) uuid.UUID {
	t.Helper()

	id := uuid.NewV7()
	now := time.Now()
	stmt := table.Messages.INSERT(table.Messages.AllColumns).MODEL(model.Messages{
		ID:              id[:],
		Date:            now,
		ReceivedAt:      now,
		Modseq:          int64(modSeq),
		CreatedAtModseq: int64(modSeq),
		TotalSize:       totalSize,
		CreatedAt:       now.UnixMilli(),
		UpdatedAt:       now.UnixMilli(),
		Meta:            []byte("{}"),
		Content:         []byte("{}"),
	})
	_, err := d.db.Exec(ctx, stmt)
	require.NoError(t, err)

	return id
}

func (d sqliteDialect) SetMessageModSeq(t *testing.T, ctx context.Context, id uuid.UUID, modSeq uint64) {
	t.Helper()

	stmt := table.Messages.UPDATE(table.Messages.Modseq).
		SET(j.Int(int64(modSeq))).
		WHERE(table.Messages.ID.EQ(j.Blob(id[:])))
	_, err := d.db.Exec(ctx, stmt)
	require.NoError(t, err)
}

func (d sqliteDialect) AddFlag(t *testing.T, ctx context.Context, msgID uuid.UUID, flag string) {
	t.Helper()

	stmt := table.MessageFlags.INSERT(table.MessageFlags.AllColumns).MODEL(model.MessageFlags{
		MessageID: msgID[:],
		Flag:      flag,
	})
	_, err := d.db.Exec(ctx, stmt)
	require.NoError(t, err)
}

func (d sqliteDialect) BackdateEntryDeletedAt(t *testing.T, ctx context.Context, fldID uuid.UUID, uid uint32, to time.Time) {
	t.Helper()

	stmt := table.FolderEntries.UPDATE().
		SET(table.FolderEntries.DeletedAt.SET(j.Int64(to.UnixMilli()))).
		WHERE(table.FolderEntries.FolderID.EQ(sqlite.ULID(fldID)).
			AND(table.FolderEntries.UID.EQ(j.Int(int64(uid)))))
	_, err := d.db.Exec(ctx, stmt)
	require.NoError(t, err)
}
