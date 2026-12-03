package recentsql_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/emersion/go-imap/v2"
	"github.com/foxcpp/maddy-storage/internal/domain/account"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent"
	recentpostgres "github.com/foxcpp/maddy-storage/internal/domain/folder/recent/postgres"
	recentsql "github.com/foxcpp/maddy-storage/internal/domain/folder/recent/sqlite"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// newTracker picks the tracker matching the backend selected with -test.db, so
// the same assertions guard both implementations.
func newTracker(db sqlcommon.DB) recent.Tracker {
	if testrepos.DBImplementation() == "postgres" {
		return recentpostgres.New(db)
	}
	return recentsql.New(db)
}

type fixture struct {
	t       *testing.T
	ctx     context.Context
	tracker recent.Tracker
	acct    *account.Account
	folders folder.Repo
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	db, rc := testrepos.New(t)

	acct, err := account.NewAccount("test")
	require.NoError(t, err)
	require.NoError(t, rc.Account().Create(ctx, acct))

	return &fixture{
		t: t, ctx: ctx, acct: acct,
		tracker: newTracker(db),
		folders: rc.Folder(),
	}
}

func (f *fixture) mkFolder(name string) uuid.UUID {
	f.t.Helper()

	fld, err := folder.NewFolder(nil, f.acct.ID, name, folder.RoleNone)
	require.NoError(f.t, err)
	require.NoError(f.t, f.folders.Create(f.ctx, fld))

	return fld.ID
}

func uids(set recent.Set) []int {
	return set.AsIMAPUIDList()
}

func TestTracker_AddGetCount(t *testing.T) {
	f := newFixture(t)
	a, b := f.mkFolder("a"), f.mkFolder("b")

	require.NoError(t, f.tracker.AddRecent(f.ctx, a, 1, 5))
	require.NoError(t, f.tracker.AddRecent(f.ctx, a, 3, 6))
	require.NoError(t, f.tracker.AddRecent(f.ctx, b, 1, 7))

	got, err := f.tracker.GetRecents(f.ctx, a, 100)
	require.NoError(t, err)
	require.Equal(t, []int{1, 3}, uids(got))
	require.Equal(t, 2, got.Len())
	require.True(t, got.IsRecent(3))
	require.False(t, got.IsRecent(2))

	cnt, err := f.tracker.CountRecent(f.ctx, a)
	require.NoError(t, err)
	require.Equal(t, uint32(2), cnt)

	cnt, err = f.tracker.CountRecent(f.ctx, uuid.NewV7())
	require.NoError(t, err)
	require.Zero(t, cnt)
}

func TestTracker_GetRecentsModSeqLe(t *testing.T) {
	f := newFixture(t)
	a := f.mkFolder("a")

	require.NoError(t, f.tracker.AddRecent(f.ctx, a, 1, 5))
	require.NoError(t, f.tracker.AddRecent(f.ctx, a, 2, 6))
	require.NoError(t, f.tracker.AddRecent(f.ctx, a, 3, 7))

	got, err := f.tracker.GetRecents(f.ctx, a, 6)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, uids(got))

	got, err = f.tracker.GetRecents(f.ctx, a, 4)
	require.NoError(t, err)
	require.True(t, got.Empty())
}

func TestTracker_GetRecentsDoesNotRemove(t *testing.T) {
	f := newFixture(t)
	a := f.mkFolder("a")

	require.NoError(t, f.tracker.AddRecent(f.ctx, a, 1, 5))

	for range 2 {
		got, err := f.tracker.GetRecents(f.ctx, a, 100)
		require.NoError(t, err)
		require.Equal(t, 1, got.Len())
	}
}

func TestTracker_PopRecents(t *testing.T) {
	f := newFixture(t)
	a, b := f.mkFolder("a"), f.mkFolder("b")

	require.NoError(t, f.tracker.AddRecent(f.ctx, a, 1, 5))
	require.NoError(t, f.tracker.AddRecent(f.ctx, a, 2, 6))
	require.NoError(t, f.tracker.AddRecent(f.ctx, a, 3, 7))
	require.NoError(t, f.tracker.AddRecent(f.ctx, b, 1, 5))

	got, err := f.tracker.PopRecents(f.ctx, a, 6)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, uids(got))
	require.Equal(t, 2, got.Size)

	left, err := f.tracker.GetRecents(f.ctx, a, 100)
	require.NoError(t, err)
	require.Equal(t, []int{3}, uids(left), "entries above modseq must stay")

	other, err := f.tracker.GetRecents(f.ctx, b, 100)
	require.NoError(t, err)
	require.Equal(t, []int{1}, uids(other), "other folders must not be affected")

	again, err := f.tracker.PopRecents(f.ctx, a, 6)
	require.NoError(t, err)
	require.True(t, again.Empty(), "second pop has nothing to return")
}

func TestTracker_AddRecentIsIdempotent(t *testing.T) {
	f := newFixture(t)
	a := f.mkFolder("a")

	require.NoError(t, f.tracker.AddRecent(f.ctx, a, 1, 5))
	require.NoError(t, f.tracker.AddRecent(f.ctx, a, 1, 9), "duplicate must be ignored")

	got, err := f.tracker.GetRecents(f.ctx, a, 6)
	require.NoError(t, err)
	require.Equal(t, []int{1}, uids(got), "the first modseq is kept")
}

func TestTracker_AddRecentEntries(t *testing.T) {
	f := newFixture(t)
	a, b := f.mkFolder("a"), f.mkFolder("b")

	ents := []folder.Entry{
		folder.NewEntry(a, uuid.NewV7(), 1, 5, time.Now()),
		folder.NewEntry(a, uuid.NewV7(), 2, 6, time.Now()),
		folder.NewEntry(b, uuid.NewV7(), 1, 7, time.Now()),
	}
	require.NoError(t, f.tracker.AddRecentEntries(f.ctx, ents))
	require.NoError(t, f.tracker.AddRecentEntries(f.ctx, ents), "duplicates must be ignored")

	gotA, err := f.tracker.GetRecents(f.ctx, a, 100)
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, uids(gotA))

	gotB, err := f.tracker.GetRecents(f.ctx, b, 6)
	require.NoError(t, err)
	require.True(t, gotB.Empty(), "modseq of entry must be stored")
}

func TestTracker_AddRecentEntriesEmpty(t *testing.T) {
	f := newFixture(t)

	require.NoError(t, f.tracker.AddRecentEntries(f.ctx, nil))
}

func TestTracker_AddRecentUnknownFolder(t *testing.T) {
	f := newFixture(t)

	err := f.tracker.AddRecent(f.ctx, uuid.NewV7(), imap.UID(1), 1)
	require.Error(t, err, "recent_uids references folders")
}
