package messagesqlite_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
)

// fixtureDialect is the narrow slice of dialect-specific behaviour the message
// repository suite needs: the direct-SQL reads and writes the tests used to
// inline.
//
// Keeping this behind an interface is what lets one suite run against either
// backend (see dialectFor): the tests are not duplicated and carry no build
// tag. The statements name their own dialect's table package; the values they
// return are the shared model types, which both generated packages produce
// identically.
//
// The db argument is the handle to run on, so a helper can be used inside a
// transaction as well as on the fixture's pool.
type fixtureDialect interface {
	// Flags returns every message_flags row.
	Flags(t *testing.T, ctx context.Context) []model.MessageFlags
	// BackdateEntryDeletedAt stamps folder_entries.deleted_at for every entry
	// of msgID, so retention-based cleanup sees it as expired.
	BackdateEntryDeletedAt(t *testing.T, ctx context.Context, db sqlcommon.DB, msgID uuid.UUID, to time.Time)
	// Entries returns every folder_entries row.
	Entries(t *testing.T, ctx context.Context) []model.FolderEntries
	// EntriesOfMessage returns the folder_entries rows referencing msgID.
	EntriesOfMessage(t *testing.T, ctx context.Context, db sqlcommon.DB, msgID uuid.UUID) []model.FolderEntries
	// IMAPFolders returns the imap_folders rows for ids.
	IMAPFolders(t *testing.T, ctx context.Context, db sqlcommon.DB, ids ...uuid.UUID) []model.ImapFolders
	// InsertCounter creates a messages_external_id_counters row directly.
	InsertCounter(t *testing.T, ctx context.Context, db sqlcommon.DB, extID string, copies int64)
	// SetPendingSince overwrites pending_since of extID.
	SetPendingSince(t *testing.T, ctx context.Context, db sqlcommon.DB, extID string, stamp int64)
	// CounterRow returns the counter row of extID.
	CounterRow(t *testing.T, ctx context.Context, db sqlcommon.DB, extID string) model.MessagesExternalIDCounters
	InsertFolder(t *testing.T, ctx context.Context, db sqlcommon.DB, m model.Folders)
	InsertAccount(t *testing.T, ctx context.Context, db sqlcommon.DB, m model.Accounts)
	InsertEntry(t *testing.T, ctx context.Context, db sqlcommon.DB, m model.FolderEntries)
	InsertIMAPFolder(t *testing.T, ctx context.Context, db sqlcommon.DB, m model.ImapFolders)
}

// dialectFor reads -test.db through testrepos (the only package that owns the
// flag) and returns the matching implementation. The interface carries no DB()
// accessor: each implementation stores the handle it was given.
func dialectFor(t *testing.T, db sqlcommon.DB) fixtureDialect {
	t.Helper()

	switch impl := testrepos.DBImplementation(); impl {
	case "sqlite":
		return newSQLiteDialect(t, db)
	case "postgres":
		return newPostgresDialect(t, db)
	default:
		t.Fatalf("unknown -test.db %q", impl)
		return nil
	}
}
