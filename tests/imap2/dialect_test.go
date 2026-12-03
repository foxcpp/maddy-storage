package imap2

// Direct-SQL assertions for both backends.
//
// A handful of tests here need to reach past the repositories: back-date a
// soft-delete tombstone so retention cleanup sees it as expired, or read the
// dedup counter row that the unlink gate must have committed. Such statements
// name a dialect's generated table package, so they live behind these helpers
// and are selected by the concrete handle type rather than by -test.db.
//
// This is not cosmetic: a SQLite-dialect statement renders "?" placeholders and
// PostgreSQL parses "?" as the JSON existence operator, so it dies with
// SQLSTATE 42601 instead of selecting anything.

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	pgtable "github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/kernel"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	sqlitetable "github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	pgj "github.com/go-jet/jet/v2/postgres"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/stretchr/testify/require"
)

// backdateEntryDeletedAt moves the tombstone of one folder entry into the past,
// so the retention sweep treats it as expired.
func backdateEntryDeletedAt(t *testing.T, ctx context.Context, db sqlcommon.DB,
	folderID, msgID uuid.UUID, at time.Time) {
	t.Helper()

	switch hdb := db.(type) {
	case sqlite.DB:
		_, err := hdb.Exec(ctx, sqlitetable.FolderEntries.UPDATE().
			SET(sqlitetable.FolderEntries.DeletedAt.SET(j.Int64(at.UnixMilli()))).
			WHERE(sqlitetable.FolderEntries.FolderID.EQ(sqlite.ULID(folderID)).
				AND(sqlitetable.FolderEntries.MessageID.EQ(sqlite.ULID(msgID)))))
		require.NoError(t, err)
	case postgres.DB:
		_, err := hdb.Exec(ctx, pgtable.FolderEntries.UPDATE().
			SET(pgtable.FolderEntries.DeletedAt.SET(pgj.Int64(at.UnixMilli()))).
			WHERE(pgtable.FolderEntries.FolderID.EQ(kernel.ULID(folderID)).
				AND(pgtable.FolderEntries.MessageID.EQ(kernel.ULID(msgID)))))
		require.NoError(t, err)
	default:
		t.Fatalf("unknown database type %T", db)
	}
}

// externalIDCounters returns the dedup counter rows for externalID. The model
// package is shared by both dialects (the generated model trees are deliberately
// byte-identical), so only the statement is per-dialect.
func externalIDCounters(t *testing.T, ctx context.Context, db sqlcommon.DB,
	externalID string) []model.MessagesExternalIDCounters {
	t.Helper()

	var rows []model.MessagesExternalIDCounters

	switch hdb := db.(type) {
	case sqlite.DB:
		err := hdb.Query(ctx, j.SELECT(sqlitetable.MessagesExternalIDCounters.AllColumns).
			FROM(sqlitetable.MessagesExternalIDCounters).
			WHERE(sqlitetable.MessagesExternalIDCounters.ExternalID.EQ(j.String(externalID))), &rows)
		require.NoError(t, err)
	case postgres.DB:
		err := hdb.Query(ctx, pgj.SELECT(pgtable.MessagesExternalIDCounters.AllColumns).
			FROM(pgtable.MessagesExternalIDCounters).
			WHERE(pgtable.MessagesExternalIDCounters.ExternalID.EQ(pgj.String(externalID))), &rows)
		require.NoError(t, err)
	default:
		t.Fatalf("unknown database type %T", db)
	}

	return rows
}
