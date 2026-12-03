package foldersqlite_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
)

// fixtureDialect is the narrow slice of dialect-specific behaviour the folder
// repository suite needs: constructing a second repository/watcher instance over
// the fixture's handle and the few direct-SQL writes the tests used to inline.
//
// Keeping this behind an interface is what lets one suite run against either
// backend (see dialectFor): the 38 folder tests below are not duplicated and
// carry no build tag.
type fixtureDialect interface {
	// NewRepo / NewIMAP return the dialect's folder repositories over the
	// suite's db handle, for tests that need a second repository instance.
	NewRepo() folder.Repo
	NewIMAP() folder.IMAPRepo
	// NewWatcher returns the dialect's watcher.
	NewWatcher(poll time.Duration, maxEntries int) folder.Watcher
	// MKMessage inserts a message row with the suite's fixed shape.
	MKMessage(t *testing.T, ctx context.Context, modSeq uint64, totalSize int64) uuid.UUID
	// SetMessageModSeq / AddFlag / BackdateEntryDeletedAt are the remaining
	// direct-SQL operations the suite needs.
	SetMessageModSeq(t *testing.T, ctx context.Context, id uuid.UUID, modSeq uint64)
	AddFlag(t *testing.T, ctx context.Context, msgID uuid.UUID, flag string)
	BackdateEntryDeletedAt(t *testing.T, ctx context.Context, fldID uuid.UUID, uid uint32, to time.Time)
}

// dialectFor reads -test.db through testrepos (the only package that owns the
// flag) and returns the matching implementation over db. The interface carries
// no DB() accessor: each implementation stores the handle it was given.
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

// newWatcher constructs a dialect watcher with the suite's usual shape, so the
// test bodies do not repeat the config struct.
func (f *fixture) newWatcher(poll time.Duration, maxEntries int) folder.Watcher {
	f.t.Helper()

	return f.d.NewWatcher(poll, maxEntries)
}
