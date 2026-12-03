package foldersqlite_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	folderpostgres "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/kernel"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	ps "github.com/go-jet/jet/v2/postgres"
	"github.com/stretchr/testify/require"
)

// postgresDialect implements fixtureDialect over the PostgreSQL repository
// package. The shared model package is byte-identical to the SQLite one
// (design D3), so only the table package and the jet import differ.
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

func (d postgresDialect) NewRepo() folder.Repo {
	return folderpostgres.New(d.db)
}

func (d postgresDialect) NewIMAP() folder.IMAPRepo {
	return folderpostgres.NewIMAP(d.db)
}

func (d postgresDialect) NewWatcher(poll time.Duration, maxEntries int) folder.Watcher {
	return folderpostgres.NewWatcher(folderpostgres.WatcherConfig{
		PollInterval:   poll,
		MaxSyncEntries: maxEntries,
	}, d.db)
}

func (d postgresDialect) MKMessage(t *testing.T, ctx context.Context, modSeq uint64, totalSize int64) uuid.UUID {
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

func (d postgresDialect) SetMessageModSeq(t *testing.T, ctx context.Context, id uuid.UUID, modSeq uint64) {
	t.Helper()

	stmt := table.Messages.UPDATE(table.Messages.Modseq).
		SET(ps.Int(int64(modSeq))).
		WHERE(table.Messages.ID.EQ(kernel.ULID(id)))
	_, err := d.db.Exec(ctx, stmt)
	require.NoError(t, err)
}

func (d postgresDialect) AddFlag(t *testing.T, ctx context.Context, msgID uuid.UUID, flag string) {
	t.Helper()

	stmt := table.MessageFlags.INSERT(table.MessageFlags.AllColumns).MODEL(model.MessageFlags{
		MessageID: msgID[:],
		Flag:      flag,
	})
	_, err := d.db.Exec(ctx, stmt)
	require.NoError(t, err)
}

func (d postgresDialect) BackdateEntryDeletedAt(t *testing.T, ctx context.Context, fldID uuid.UUID, uid uint32, to time.Time) {
	t.Helper()

	stmt := table.FolderEntries.UPDATE().
		SET(table.FolderEntries.DeletedAt.SET(ps.Int64(to.UnixMilli()))).
		WHERE(table.FolderEntries.FolderID.EQ(kernel.ULID(fldID)).
			AND(table.FolderEntries.UID.EQ(ps.Int(int64(uid)))))
	_, err := d.db.Exec(ctx, stmt)
	require.NoError(t, err)
}
