package repository_test

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/emersion/go-imap/v2"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/metadata"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	foldercore "github.com/foxcpp/maddy-storage/internal/pkg/conv"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

type fixture struct {
	t    *testing.T
	ctx  context.Context
	db   sqlcommon.DB
	rc   repos.Container
	d    fixtureDialect
	repo message.Repo
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	db, rc := testrepos.New(t)

	d := dialectFor(t, db) // "sqlite" or "postgres", from testrepos.DBImplementation()

	return &fixture{
		t:    t,
		ctx:  ctx,
		db:   db,
		rc:   rc,
		d:    d,
		repo: rc.Message(),
	}
}

type msgOpt func(*message.Msg)

func withModSeq(ms folder.ModSeq) msgOpt {
	return func(m *message.Msg) { m.CreatedAtModSeq, m.ModSeq = ms, ms }
}

func withFlags(flags ...string) msgOpt {
	return func(m *message.Msg) { m.Flags = flags }
}

func withParts(parts ...message.Part) msgOpt {
	return func(m *message.Msg) { m.Parts = parts }
}

func inlinePart(order int, path message.Path, body string) message.Part {
	return message.Part{
		ID:     uuid.NewV7(),
		Order:  order,
		Path:   path,
		Inline: []byte(body),
		Content: &message.ContentPartData{
			Type:        "text/plain",
			ContentSize: uint32(len(body)),
		},
	}
}

func externalPart(order int, path message.Path, extID string) message.Part {
	return message.Part{
		ID:             uuid.NewV7(),
		Order:          order,
		Path:           path,
		ExternalBlobID: extID,
		Content: &message.ContentPartData{
			Type:        "application/octet-stream",
			ContentSize: 100,
		},
	}
}

// newMsg builds a message, it is NOT stored.
func newMsg(opts ...msgOpt) message.Msg {
	now := time.Now().UTC()
	m := message.Msg{
		ID:              uuid.NewV7(),
		ReceivedAt:      now.Add(-time.Hour),
		CreatedAtModSeq: 1,
		ModSeq:          1,
		CreatedAt:       now,
		UpdatedAt:       now,
		Meta:            metadata.Md{"k": "v"},
		TotalSize:       5,
		Content: &message.ContentData{Envelope: &message.ContentEnvelope{
			Date:    now.Add(-2 * time.Hour),
			Subject: "hello",
		}},
		Parts: []message.Part{inlinePart(0, message.Path{1}, "hello")},
	}
	for _, o := range opts {
		o(&m)
	}
	return m
}

func (f *fixture) store(opts ...msgOpt) message.Msg {
	f.t.Helper()

	m := newMsg(opts...)
	require.NoError(f.t, f.repo.Create(f.ctx, m))

	return m
}

func (f *fixture) get(id uuid.UUID) *message.Msg {
	f.t.Helper()

	m, err := f.repo.GetByID(f.ctx, message.PartialMsgFull, id)
	require.NoError(f.t, err)

	return m
}

func (f *fixture) flagsOf(id uuid.UUID) []string {
	f.t.Helper()

	return sorted(f.get(id).Flags)
}

func ids(msgs []message.Msg) []uuid.UUID {
	res := make([]uuid.UUID, len(msgs))
	for i, m := range msgs {
		res[i] = m.ID
	}
	return res
}

func sorted(s []string) []string {
	s = append([]string{}, s...) // non-nil for nil input
	slices.Sort(s)
	return s
}

func requireSameMsg(t *testing.T, want message.Msg, got *message.Msg) {
	t.Helper()

	require.Equal(t, want.ID, got.ID)
	require.WithinDuration(t, want.ReceivedAt, got.ReceivedAt, time.Millisecond)
	require.WithinDuration(t, want.CreatedAt, got.CreatedAt, time.Millisecond)
	require.WithinDuration(t, want.UpdatedAt, got.UpdatedAt, time.Millisecond)
	require.Equal(t, want.CreatedAtModSeq, got.CreatedAtModSeq)
	require.Equal(t, want.ModSeq, got.ModSeq)
	require.Equal(t, want.TotalSize, got.TotalSize)
	require.Equal(t, want.Meta, got.Meta)
	require.Equal(t, sorted(want.Flags), sorted(got.Flags))
	require.Equal(t, want.Content.Envelope.Subject, got.Content.Envelope.Subject)
	require.WithinDuration(t, want.Content.Envelope.Date, got.Content.Envelope.Date, time.Millisecond)

	require.Len(t, got.Parts, len(want.Parts))
	for i, wp := range want.Parts {
		gp := got.Parts[i]
		require.Equal(t, wp.ID, gp.ID)
		require.Equal(t, wp.Order, gp.Order)
		require.Equal(t, wp.Path, gp.Path)
		require.Equal(t, wp.Inline, gp.Inline)
		require.Equal(t, wp.ExternalBlobID, gp.ExternalBlobID)
		require.Equal(t, wp.Compression, gp.Compression)
		require.Equal(t, wp.Content, gp.Content)
	}
}

func TestMessage_CreateGetByID(t *testing.T) {
	f := newFixture(t)

	want := f.store(
		withFlags(string(imap.FlagSeen), string(imap.FlagFlagged)),
		withParts(
			inlinePart(0, message.Path{1}, "hello"),
			externalPart(1, message.Path{2}, "ext-1"),
		),
	)

	got := f.get(want.ID)

	requireSameMsg(t, want, got)
}

func TestMessage_CreateNoFlags(t *testing.T) {
	f := newFixture(t)

	want := f.store()

	got := f.get(want.ID)
	require.Empty(t, got.Flags)
	requireSameMsg(t, want, got)
}

func TestMessage_CreateMany(t *testing.T) {
	f := newFixture(t)

	a, b := newMsg(withFlags("a")), newMsg(withFlags("b"))
	require.NoError(t, f.repo.Create(f.ctx, a, b))

	requireSameMsg(t, a, f.get(a.ID))
	requireSameMsg(t, b, f.get(b.ID))
}

func TestMessage_CreateDuplicateRollsBackBatch(t *testing.T) {
	f := newFixture(t)

	existing := f.store()
	fresh := newMsg()

	err := f.repo.Create(f.ctx, fresh, existing)
	require.Error(t, err)

	_, err = f.repo.GetByID(f.ctx, message.PartialMsgFull, fresh.ID)
	require.Error(t, err, "batch must be atomic")
}

func TestMessage_GetByIDNotFound(t *testing.T) {
	f := newFixture(t)

	_, err := f.repo.GetByID(f.ctx, message.PartialMsgFull, uuid.NewV7())
	require.ErrorIs(t, err, message.ErrNotFound)
}

func TestMessage_GetByIDs(t *testing.T) {
	f := newFixture(t)

	a := f.store(withModSeq(1), withFlags("a"))
	b := f.store(withModSeq(5), withFlags("b"), withParts(
		inlinePart(0, message.Path{1}, "x"),
		inlinePart(1, message.Path{2}, "y"),
	))
	c := f.store(withModSeq(9))

	t.Run("PreservesInputOrder", func(t *testing.T) {
		got, err := f.repo.GetByIDs(f.ctx, 0, message.PartialMsgFull, c.ID, a.ID, b.ID)
		require.NoError(t, err)
		require.Equal(t, []uuid.UUID{c.ID, a.ID, b.ID}, ids(got))

		requireSameMsg(t, b, &got[2])
	})
	t.Run("SkipsMissing", func(t *testing.T) {
		got, err := f.repo.GetByIDs(f.ctx, 0, message.PartialMsgFull, a.ID, uuid.NewV7(), b.ID)
		require.NoError(t, err)
		require.Equal(t, []uuid.UUID{a.ID, b.ID}, ids(got))
	})
	t.Run("DuplicateIDsReturnedOnce", func(t *testing.T) {
		got, err := f.repo.GetByIDs(f.ctx, 0, message.PartialMsgFull, a.ID, a.ID)
		require.NoError(t, err)
		require.Equal(t, []uuid.UUID{a.ID}, ids(got))
	})
	t.Run("ModSeqGt", func(t *testing.T) {
		got, err := f.repo.GetByIDs(f.ctx, 1, message.PartialMsgFull, a.ID, b.ID, c.ID)
		require.NoError(t, err)
		require.Equal(t, []uuid.UUID{b.ID, c.ID}, ids(got))
	})
	t.Run("NoIDs", func(t *testing.T) {
		got, err := f.repo.GetByIDs(f.ctx, 0, message.PartialMsgFull)
		require.NoError(t, err)
		require.Empty(t, got)
	})
}

func TestMessage_DeleteUnreferencedByIDsCascades(t *testing.T) {
	f := newFixture(t)

	a := f.store(withFlags("a"))
	b := f.store()
	keep := f.store(withFlags("keep"))

	deleted, err := f.repo.DeleteUnreferencedByIDs(f.ctx, a.ID, b.ID)
	require.NoError(t, err)
	require.Len(t, deleted, 2)

	got, err := f.repo.GetByIDs(f.ctx, 0, message.PartialMsgFull, a.ID, b.ID, keep.ID)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{keep.ID}, ids(got))

	require.Len(t, f.d.Flags(f.t, f.ctx), 1, "flags of deleted messages must be cascaded")

	none, err := f.repo.DeleteUnreferencedByIDs(f.ctx)
	require.NoError(t, err)
	require.Empty(t, none)
	f.get(keep.ID)
}

// TestMessage_DeleteUnreferencedByIDs covers the ownership decision cleanup
// makes: a message is deleted only when no folder entry still references it, and
// the ids actually removed are reported so only their blobs may be reclaimed.
func TestMessage_DeleteUnreferencedByIDs(t *testing.T) {
	f := newFixture(t)

	fldID := insertFolder(t, f)
	referenced := f.store(withParts(externalPart(0, message.Path{1}, "keep")))
	orphan := f.store(withParts(externalPart(0, message.Path{1}, "free")))
	insertEntry(t, f, fldID, referenced.ID, 1)

	deleted, err := f.repo.DeleteUnreferencedByIDs(f.ctx, referenced.ID, orphan.ID)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{orphan.ID}, deleted,
		"a referenced message must not be deleted or reported")

	got, err := f.repo.GetByIDs(f.ctx, 0, message.PartialMsgFull, referenced.ID, orphan.ID)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{referenced.ID}, ids(got))

	// The decrement trigger fired only for the deleted message, so only its
	// blob may be reclaimed.
	claimed, err := f.repo.ClaimUnreferencedExternalIDs(f.ctx, []string{"keep", "free"})
	require.NoError(t, err)
	require.Equal(t, []string{"free"}, claimed)

	empty, err := f.repo.DeleteUnreferencedByIDs(f.ctx)
	require.NoError(t, err)
	require.Empty(t, empty)
}

// TestMessage_DeleteUnreferencedByIDsSoftDeletedEntryPinsMessage verifies that
// an unexpired soft-deleted entry still pins its message. Cleanup purges expired
// entries in the same transaction before deciding ownership, so only entries
// that were just removed stop pinning.
func TestMessage_DeleteUnreferencedByIDsSoftDeletedEntryPinsMessage(t *testing.T) {
	f := newFixture(t)

	fldID := insertFolder(t, f)
	msg := f.store()
	insertEntry(t, f, fldID, msg.ID, 1)
	f.d.BackdateEntryDeletedAt(t, f.ctx, f.db, msg.ID, time.Now())

	deleted, err := f.repo.DeleteUnreferencedByIDs(f.ctx, msg.ID)
	require.NoError(t, err)
	require.Empty(t, deleted, "a soft-deleted entry still references its message")

	entries := f.d.Entries(t, f.ctx)
	require.Len(t, entries, 1, "the message must not be deleted behind a remaining entry")
}

func TestMessage_AddFlags(t *testing.T) {
	f := newFixture(t)

	m := f.store(withModSeq(3), withFlags(string(imap.FlagSeen)))

	// pad out updated_at that is restricted to milliseconds
	time.Sleep(2 * time.Millisecond)

	guard := folder.ModSeq(3)
	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{m.ID}, []string{string(imap.FlagFlagged), string(imap.FlagSeen)}, &guard, 7)
	require.NoError(t, err)

	changed := res.Changed
	require.Len(t, changed, 1)
	require.Equal(t, message.MsgFlags{
		ID:             m.ID,
		Flags:          changed[m.ID].Flags,
		ModSeq:         7,
		PreviousModSeq: 3,
	}, changed[m.ID])
	require.Equal(t, []string{string(imap.FlagFlagged), string(imap.FlagSeen)}, sorted(changed[m.ID].Flags))

	got := f.get(m.ID)
	require.Equal(t, folder.ModSeq(7), got.ModSeq)
	require.Equal(t, []string{string(imap.FlagFlagged), string(imap.FlagSeen)}, f.flagsOf(m.ID))
	require.True(t, got.UpdatedAt.After(m.UpdatedAt), "updated_at must be bumped")
}

func TestMessage_AddFlagsAlreadyPresentIsNoChange(t *testing.T) {
	f := newFixture(t)

	m := f.store(withFlags(string(imap.FlagSeen)))

	guard := folder.ModSeq(1)
	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{m.ID}, []string{string(imap.FlagSeen)}, &guard, 2)
	require.NoError(t, err)
	require.Empty(t, res.Changed)
}

func TestMessage_AddFlagsModSeqGuard(t *testing.T) {
	f := newFixture(t)

	old := f.store(withModSeq(2))
	fresh := f.store(withModSeq(9))

	guard := folder.ModSeq(5)
	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{old.ID, fresh.ID}, []string{"x"}, &guard, 10)
	require.NoError(t, err)

	changed := res.Changed
	require.Len(t, changed, 1)
	require.Contains(t, changed, old.ID)
	require.Equal(t, []string{"x"}, f.flagsOf(old.ID))
	require.Empty(t, f.flagsOf(fresh.ID))
	require.Equal(t, folder.ModSeq(9), f.get(fresh.ID).ModSeq)
}

func TestMessage_ReplaceFlags(t *testing.T) {
	f := newFixture(t)

	m := f.store(withModSeq(3), withFlags("a", "b"))
	guarded := f.store(withModSeq(9), withFlags("keep"))

	guard := folder.ModSeq(5)
	res, err := f.repo.ReplaceFlags(f.ctx, []uuid.UUID{m.ID, guarded.ID}, []string{"b", "c"}, &guard, 10)
	require.NoError(t, err)

	changed := res.Changed
	require.Len(t, changed, 1)
	require.Equal(t, message.MsgFlags{
		ID:             m.ID,
		Flags:          []string{"b", "c"},
		ModSeq:         10,
		PreviousModSeq: 3,
	}, changed[m.ID])

	require.Equal(t, []string{"b", "c"}, f.flagsOf(m.ID))
	require.Equal(t, folder.ModSeq(10), f.get(m.ID).ModSeq)
	require.Equal(t, []string{"keep"}, f.flagsOf(guarded.ID))
	require.Equal(t, folder.ModSeq(9), f.get(guarded.ID).ModSeq)
}

func TestMessage_DeleteFlags(t *testing.T) {
	f := newFixture(t)

	m := f.store(withModSeq(3), withFlags("a", "b", "c"))

	guard := folder.ModSeq(3)
	res, err := f.repo.DeleteFlags(f.ctx, []uuid.UUID{m.ID}, []string{"a", "c", "nonexistent"}, &guard, 8)
	require.NoError(t, err)

	changed := res.Changed
	require.Len(t, changed, 1)
	require.Equal(t, []string{"b"}, changed[m.ID].Flags)
	require.Equal(t, folder.ModSeq(8), changed[m.ID].ModSeq)
	require.Equal(t, folder.ModSeq(3), changed[m.ID].PreviousModSeq)

	require.Equal(t, []string{"b"}, f.flagsOf(m.ID))
	require.Equal(t, folder.ModSeq(8), f.get(m.ID).ModSeq)
}

func TestMessage_DeleteFlagsNothingToDeleteIsNoChange(t *testing.T) {
	f := newFixture(t)

	m := f.store(withFlags("a"))

	guard := folder.ModSeq(1)
	res, err := f.repo.DeleteFlags(f.ctx, []uuid.UUID{m.ID}, []string{"zzz"}, &guard, 2)
	require.NoError(t, err)
	require.Empty(t, res.Changed)
}

func TestMessage_DeleteFlagsModSeqGuard(t *testing.T) {
	f := newFixture(t)

	guarded := f.store(withModSeq(9), withFlags("a", "b"))

	guard := folder.ModSeq(5)
	res, err := f.repo.DeleteFlags(f.ctx, []uuid.UUID{guarded.ID}, []string{"a"}, &guard, 10)
	require.NoError(t, err)

	require.Empty(t, res.Changed)
	require.Equal(t, []string{"a", "b"}, f.flagsOf(guarded.ID), "flags of a message that failed the modseq check must stay")
	require.Equal(t, folder.ModSeq(9), f.get(guarded.ID).ModSeq)
}

func TestMessage_TouchMsgs(t *testing.T) {
	f := newFixture(t)

	a := f.store(withModSeq(3))
	time.Sleep(2 * time.Millisecond) // pad out operations to ensure updated_at timestamps are different
	b := f.store(withModSeq(20))
	time.Sleep(2 * time.Millisecond)
	other := f.store(withModSeq(3))

	require.NoError(t, f.repo.TouchMsgs(f.ctx, []uuid.UUID{a.ID, b.ID}, 10))

	require.Equal(t, folder.ModSeq(10), f.get(a.ID).ModSeq)
	require.Equal(t, folder.ModSeq(20), f.get(b.ID).ModSeq, "modseq must never go backwards")
	require.Equal(t, folder.ModSeq(3), f.get(other.ID).ModSeq)
	require.True(t, f.get(a.ID).UpdatedAt.After(a.UpdatedAt))
}

func TestMessage_TouchMsgsNoIDs(t *testing.T) {
	f := newFixture(t)

	m := f.store(withModSeq(3))

	require.NoError(t, f.repo.TouchMsgs(f.ctx, nil, 10))
	require.Equal(t, folder.ModSeq(3), f.get(m.ID).ModSeq)
}

// storeExternal creates a message whose part references extID and returns the
// message ID, so tests can drive the decrement trigger by deleting it.
func (f *fixture) storeExternal(extID string) uuid.UUID {
	f.t.Helper()

	m := f.store(withParts(externalPart(0, message.Path{1}, extID)))
	return m.ID
}

func TestMessage_ClaimUnreferencedExternalIDs(t *testing.T) {
	f := newFixture(t)

	// "shared" is referenced twice, "solo" once, "orphan" not at all.
	const (
		shared = "shared"
		solo   = "solo"
		orphan = "orphan"
	)
	f.storeExternal(shared)
	f.storeExternal(shared)
	f.storeExternal(solo)

	f.d.InsertCounter(t, f.ctx, f.db, orphan, 0)

	got, err := f.repo.ClaimUnreferencedExternalIDs(f.ctx, []string{shared, solo, orphan, "unknown"})
	require.NoError(t, err)
	require.Equal(t, []string{orphan}, got)

	// The claim is single-use: a second caller gets nothing for the same id.
	got, err = f.repo.ClaimUnreferencedExternalIDs(f.ctx, []string{shared, solo, orphan, "unknown"})
	require.NoError(t, err)
	require.Empty(t, got)

	// Referenced rows survive untouched.
	got, err = f.repo.ClaimUnreferencedExternalIDs(f.ctx, []string{shared, solo})
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestMessage_ClaimUnreferencedExternalIDsNoIDs(t *testing.T) {
	f := newFixture(t)

	got, err := f.repo.ClaimUnreferencedExternalIDs(f.ctx, nil)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestMessage_ClaimExpiredOrphanExternalIDs(t *testing.T) {
	f := newFixture(t)
	cutoff := time.Unix(1700000000, 0)
	for _, id := range []string{"old", "boundary", "fresh"} {
		require.NoError(t, f.repo.RegisterOrphanBlob(f.ctx, id))
	}
	for id, stamp := range map[string]int64{"old": cutoff.Unix() - 1, "boundary": cutoff.Unix(), "fresh": cutoff.Unix() + 1} {
		f.d.SetPendingSince(t, f.ctx, f.db, id, stamp)
	}
	f.d.InsertCounter(t, f.ctx, f.db, "unstamped", 0)
	f.storeExternal("referenced")

	ids := []string{"old", "boundary", "fresh", "unstamped", "referenced", "missing"}
	claimed, err := f.repo.ClaimExpiredOrphanExternalIDs(f.ctx, ids, cutoff)
	require.NoError(t, err)
	require.Equal(t, []string{"old"}, claimed)
	claimed, err = f.repo.ClaimExpiredOrphanExternalIDs(f.ctx, ids, cutoff.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, []string{"boundary"}, claimed)
	claimed, err = f.repo.ClaimExpiredOrphanExternalIDs(f.ctx, ids, cutoff.Add(2*time.Second))
	require.NoError(t, err)
	require.Equal(t, []string{"fresh"}, claimed)
	claimed, err = f.repo.ClaimExpiredOrphanExternalIDs(f.ctx, nil, cutoff)
	require.NoError(t, err)
	require.Empty(t, claimed)
}

func TestMessage_OrphanCutoffSecondIsConservative(t *testing.T) {
	for _, operation := range []string{"select", "claim"} {
		t.Run(operation, func(t *testing.T) {
			for _, tc := range []struct {
				name  string
				nanos int64
			}{
				{"exact second", 0},
				{"fractional second", 200000000},
				{"end of second", 999999999},
			} {
				t.Run(tc.name, func(t *testing.T) {
					f := newFixture(t)
					cutoff := time.Unix(1700000000, tc.nanos)
					for id, stamp := range map[string]int64{"old": cutoff.Unix() - 1, "same-second": cutoff.Unix()} {
						require.NoError(t, f.repo.RegisterOrphanBlob(f.ctx, id))
						f.d.SetPendingSince(t, f.ctx, f.db, id, stamp)
					}
					var got []string
					var err error
					if operation == "select" {
						got, err = f.repo.OrphanExternalIDs(f.ctx, cutoff, 10)
					} else {
						got, err = f.repo.ClaimExpiredOrphanExternalIDs(f.ctx, []string{"old", "same-second"}, cutoff)
					}
					require.NoError(t, err)
					require.Equal(t, []string{"old"}, got, "the timestamp represents the entire cutoff second")
				})
			}
		})
	}
}

func TestMessage_ClaimRetainsSameSecondRefreshedTombstone(t *testing.T) {
	f := newFixture(t)
	id := "dedup/refreshed"
	require.NoError(t, f.repo.RegisterOrphanBlob(f.ctx, id))
	f.d.SetPendingSince(t, f.ctx, f.db, id, 1)
	selected, err := f.repo.OrphanExternalIDs(f.ctx, time.Now(), 10)
	require.NoError(t, err)
	require.Equal(t, []string{id}, selected)

	msgID := f.storeExternal(id)
	_, err = f.repo.DeleteUnreferencedByIDs(f.ctx, msgID)
	require.NoError(t, err)
	row := f.d.CounterRow(t, f.ctx, f.db, id)
	require.NotNil(t, row.PendingSince)
	cutoff := time.Unix(*row.PendingSince, 200000000)
	claimed, err := f.repo.ClaimExpiredOrphanExternalIDs(f.ctx, selected, cutoff)
	require.NoError(t, err)
	require.Empty(t, claimed, "a refreshed timestamp in the cutoff second may be newer than the cutoff")
}

func TestMessage_ClaimAfterDeleteFiresTriggers(t *testing.T) {
	f := newFixture(t)
	msgID := f.storeExternal("gen-1")

	err := f.rc.Tx(f.ctx, nil, func(ctx context.Context, r repos.Repos) error {
		if _, err := r.Message().DeleteUnreferencedByIDs(ctx, msgID); err != nil {
			return err
		}
		claimed, err := r.Message().ClaimUnreferencedExternalIDs(ctx, []string{"gen-1"})
		require.NoError(t, err)
		require.Equal(t, []string{"gen-1"}, claimed,
			"the decrement trigger must have produced a claimable row")
		return nil
	})
	require.NoError(t, err)
}

func TestMessage_RegisterOrphanBlob(t *testing.T) {
	f := newFixture(t)

	require.NoError(t, f.repo.RegisterOrphanBlob(f.ctx, "dedup/aaa"))

	got, err := f.repo.OrphanExternalIDs(f.ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{"dedup/aaa"}, got)

	// A cutoff in the past excludes it.
	got, err = f.repo.OrphanExternalIDs(f.ctx, time.Now().Add(-time.Minute), 10)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestMessage_RegisterOrphanBlobDoesNotResetDeadline(t *testing.T) {
	f := newFixture(t)

	require.NoError(t, f.repo.RegisterOrphanBlob(f.ctx, "dedup/aaa"))

	// Backdate the tombstone by a day. Second-granularity stamps mean a
	// "register again and check it is recent" assertion cannot tell a reset from
	// no-op, so the stamp is pinned to a value a reset would overwrite.
	oldStamp := time.Now().Add(-24 * time.Hour).Unix()
	f.d.SetPendingSince(t, f.ctx, f.db, "dedup/aaa", oldStamp)

	require.NoError(t, f.repo.RegisterOrphanBlob(f.ctx, "dedup/aaa"))

	got, err := f.repo.OrphanExternalIDs(f.ctx, time.Now().Add(-23*time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{"dedup/aaa"}, got,
		"re-registering must leave the original deadline in place")
}

func TestMessage_RegisterOrphanBlobKeepsReferencedRow(t *testing.T) {
	f := newFixture(t)
	f.storeExternal("dedup/bbb")

	require.NoError(t, f.repo.RegisterOrphanBlob(f.ctx, "dedup/bbb"))

	got, err := f.repo.OrphanExternalIDs(f.ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, got, "a referenced blob must not become an orphan tombstone")
}

func TestMessage_OrphanExternalIDsRespectsLimit(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"dedup/a", "dedup/b", "dedup/c"} {
		require.NoError(t, f.repo.RegisterOrphanBlob(f.ctx, id))
	}

	got, err := f.repo.OrphanExternalIDs(f.ctx, time.Now().Add(time.Hour), 2)
	require.NoError(t, err)
	require.Len(t, got, 2)
}

func TestMessage_DeleteStampsPendingSince(t *testing.T) {
	f := newFixture(t)
	msgID := f.storeExternal("gen-2")

	_, err := f.repo.DeleteUnreferencedByIDs(f.ctx, msgID)
	require.NoError(t, err)

	// The decrement trigger starts the grace period, so a cutoff before now must
	// not see the row. Without a stamp the row would be reclaimed without ever
	// waiting out the grace period.
	got, err := f.repo.OrphanExternalIDs(f.ctx, time.Now().Add(-time.Minute), 10)
	require.NoError(t, err)
	require.Empty(t, got, "a blob that just lost its last reference is still within the grace period")

	got, err = f.repo.OrphanExternalIDs(f.ctx, time.Now().Add(time.Minute), 10)
	require.NoError(t, err)
	require.Equal(t, []string{"gen-2"}, got)
}

func TestMessage_OrphanExternalIDsExcludesUnstampedRows(t *testing.T) {
	f := newFixture(t)

	// A zero row with no stamp is ambiguous: it is either pre-migration garbage or
	// a tombstone that an adoption cancelled (the trigger's ELSE NULL clears the
	// stamp) followed by a crash. Reclaiming it could delete a live blob, so it is
	// left alone rather than assumed to be long past.
	f.d.InsertCounter(t, f.ctx, f.db, "unstamped", 0)

	got, err := f.repo.OrphanExternalIDs(f.ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, got, "an unstamped zero row must not be reclaimed")
}

func TestMessage_OrphanExternalIDsNonPositiveLimit(t *testing.T) {
	f := newFixture(t)
	for _, id := range []string{"dedup/a", "dedup/b", "dedup/c"} {
		require.NoError(t, f.repo.RegisterOrphanBlob(f.ctx, id))
	}

	// A non-positive limit must stay bounded, not turn into "no LIMIT clause".
	got, err := f.repo.OrphanExternalIDs(f.ctx, time.Now().Add(time.Hour), 0)
	require.NoError(t, err)
	require.Empty(t, got)

	got, err = f.repo.OrphanExternalIDs(f.ctx, time.Now().Add(time.Hour), -1)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestMessage_OrphanExternalIDsIncludesPriorSecond(t *testing.T) {
	f := newFixture(t)
	msgID := f.storeExternal("gen-3")

	_, err := f.repo.DeleteUnreferencedByIDs(f.ctx, msgID)
	require.NoError(t, err)

	// A cutoff at the next second includes the current second's stamp.
	got, err := f.repo.OrphanExternalIDs(f.ctx, time.Now().Add(time.Second), 10)
	require.NoError(t, err)
	require.Equal(t, []string{"gen-3"}, got)
}

// XXX: Old (gorm) implementation filtered by messages.account_id, a column
// that does not exist, so it always failed. A message is considered
// dangling if no folder entry references it.
func TestMessage_DanglingMsgIDs(t *testing.T) {
	f := newFixture(t)

	referenced := f.store()
	dangling1 := f.store()
	dangling2 := f.store()

	fld := insertFolder(t, f)
	insertEntry(t, f, fld, referenced.ID, 1)

	got, err := f.repo.DanglingMsgIDs(f.ctx, 10)
	require.NoError(t, err)
	require.ElementsMatch(t, []uuid.UUID{dangling1.ID, dangling2.ID}, got)

	got, err = f.repo.DanglingMsgIDs(f.ctx, 1)
	require.NoError(t, err)
	require.Len(t, got, 1)
}

// insertFolder creates an account with a folder using raw statements, the
// message repository does not depend on the account and folder repositories.
func insertFolder(t *testing.T, f *fixture) uuid.UUID {
	t.Helper()

	return insertAccountFolder(t, f, insertAccount(t, f, "test"), "INBOX")
}

// insertAccountFolder creates a folder in an existing account. accounts.name
// is UNIQUE and folders.path is UNIQUE per account, so a second folder either
// needs its own account or a different path — hence the caller supplies both.
func insertAccountFolder(t *testing.T, f *fixture, acctID uuid.UUID, name string) uuid.UUID {
	t.Helper()

	now := time.Now()
	fldID := uuid.NewV7()

	f.d.InsertFolder(t, f.ctx, f.db, model.Folders{
		ID: fldID[:], AccountID: acctID[:], Name: name, Path: name,
		Subscribed: 1, SortOrder: 1, Meta: []byte("{}"), CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli(),
	})

	return fldID
}

// insertAccount creates an account, the message repository does not depend on
// the account repository.
func insertAccount(t *testing.T, f *fixture, name string) uuid.UUID {
	t.Helper()

	now := time.Now()
	acctID := uuid.NewV7()

	f.d.InsertAccount(t, f.ctx, f.db, model.Accounts{
		ID: acctID[:], Name: name, CreatedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli(), Namespace: []byte("{}"),
	})

	return acctID
}

func insertEntry(t *testing.T, f *fixture, fldID, msgID uuid.UUID, uid int64) {
	t.Helper()

	f.d.InsertEntry(t, f.ctx, f.db, model.FolderEntries{
		FolderID: fldID[:], MessageID: new(msgID[:]), UID: uid, Modseq: 1, CreatedAtModseq: 1, CreatedAt: time.Now().UnixMilli(),
	})
}

func insertIMAPFolder(t *testing.T, f *fixture, fldID uuid.UUID) {
	t.Helper()

	f.d.InsertIMAPFolder(t, f.ctx, f.db, model.ImapFolders{
		FolderID: fldID[:], UIDValidity: 1, UIDNext: 1, HighestModseq: 1,
	})
}

func TestMessage_GuardedNoopDoesNotBumpModSeq(t *testing.T) {
	f := newFixture(t)

	m := f.store(withModSeq(3), withFlags("x"))

	guard := folder.ModSeq(5)
	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{m.ID}, []string{"x"}, &guard, 9)
	require.NoError(t, err)

	require.Empty(t, res.Changed)
	require.Empty(t, res.Rejected, "the guard accepted it, so it is not MODIFIED")
	require.Equal(t, folder.ModSeq(3), f.get(m.ID).ModSeq, "a no-op must not advance modseq")
}

func TestMessage_AddFlagsAdvancesEntryModSeq(t *testing.T) {
	f := newFixture(t)

	fldID := insertFolder(t, f)
	m := f.store(withModSeq(3))
	insertEntry(t, f, fldID, m.ID, 1)

	_, err := f.repo.AddFlags(f.ctx, []uuid.UUID{m.ID}, []string{"x"}, nil, 7)
	require.NoError(t, err)

	rows := f.d.EntriesOfMessage(t, f.ctx, f.db, m.ID)
	require.Len(t, rows, 1)
	require.EqualValues(t, 7, rows[0].Modseq)
	require.EqualValues(t, 1, rows[0].CreatedAtModseq, "created_at_modseq must not move")
	require.Equal(t, folder.ModSeq(7), f.get(m.ID).ModSeq, "message and entry modseq must agree")
}

func TestMessage_AddFlagsAdvancesEveryMailboxOfMessage(t *testing.T) {
	f := newFixture(t)

	// Two mailboxes of one account, so this is a message in two mailboxes
	// rather than two unrelated accounts.
	acctID := insertAccount(t, f, "multi")
	fld1, fld2 := insertAccountFolder(t, f, acctID, "INBOX"), insertAccountFolder(t, f, acctID, "Archive")
	insertIMAPFolder(t, f, fld1)
	insertIMAPFolder(t, f, fld2)
	m := f.store(withModSeq(3))
	insertEntry(t, f, fld1, m.ID, 1)
	insertEntry(t, f, fld2, m.ID, 1)

	_, err := f.repo.AddFlags(f.ctx, []uuid.UUID{m.ID}, []string{"x"}, nil, 7)
	require.NoError(t, err)

	entryRows := f.d.EntriesOfMessage(t, f.ctx, f.db, m.ID)
	require.Len(t, entryRows, 2)
	for _, row := range entryRows {
		require.EqualValues(t, 7, row.Modseq, "every mailbox of the message must advance")
	}

	imapRows := f.d.IMAPFolders(t, f.ctx, f.db, fld1, fld2)
	require.Len(t, imapRows, 2)
	for _, row := range imapRows {
		require.EqualValues(t, 7, row.HighestModseq, "every mailbox counter must advance")
	}
}

func TestMessage_AddFlagsRaisesFolderCounter(t *testing.T) {
	f := newFixture(t)

	fldID := insertFolder(t, f)
	insertIMAPFolder(t, f, fldID)
	m := f.store(withModSeq(3))
	insertEntry(t, f, fldID, m.ID, 1)

	_, err := f.repo.AddFlags(f.ctx, []uuid.UUID{m.ID}, []string{"x"}, nil, 7)
	require.NoError(t, err)

	rows := f.d.IMAPFolders(t, f.ctx, f.db, fldID)
	require.Len(t, rows, 1)
	require.EqualValues(t, 7, rows[0].HighestModseq)
}

func TestMessage_EmptyFlagListDoesNotBumpModSeq(t *testing.T) {
	f := newFixture(t)

	fldID := insertFolder(t, f)
	insertIMAPFolder(t, f, fldID)
	m := f.store(withModSeq(3))
	insertEntry(t, f, fldID, m.ID, 1)

	guard := folder.ModSeq(5)
	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{m.ID}, nil, &guard, 9)
	require.NoError(t, err)

	require.Empty(t, res.Changed)
	require.Empty(t, res.Rejected, "the guard accepted it, so it is not MODIFIED")
	require.Equal(t, folder.ModSeq(3), f.get(m.ID).ModSeq, "an empty flag list changes nothing")

	entryRows := f.d.EntriesOfMessage(t, f.ctx, f.db, m.ID)
	require.Len(t, entryRows, 1)
	require.EqualValues(t, 1, entryRows[0].Modseq, "no real change, so the entry must not move")

	imapRows := f.d.IMAPFolders(t, f.ctx, f.db, fldID)
	require.Len(t, imapRows, 1)
	require.EqualValues(t, 1, imapRows[0].HighestModseq, "no real change, so the counter must not move")
}

func TestMessage_RejectedDoesNotFanOut(t *testing.T) {
	f := newFixture(t)

	fldID := insertFolder(t, f)
	insertIMAPFolder(t, f, fldID)
	m := f.store(withModSeq(9))
	insertEntry(t, f, fldID, m.ID, 1)

	guard := folder.ModSeq(5)
	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{m.ID}, []string{"x"}, &guard, 10)
	require.NoError(t, err)

	require.Equal(t, []uuid.UUID{m.ID}, res.Rejected)

	entryRows := f.d.EntriesOfMessage(t, f.ctx, f.db, m.ID)
	require.Len(t, entryRows, 1)
	require.EqualValues(t, 1, entryRows[0].Modseq, "a rejected message must not move its entry")

	imapRows := f.d.IMAPFolders(t, f.ctx, f.db, fldID)
	require.Len(t, imapRows, 1)
	require.EqualValues(t, 1, imapRows[0].HighestModseq, "a rejected message must not move the counter")
}

func TestMessage_FlagOpsWithEmptyFlagListAreNoop(t *testing.T) {
	f := newFixture(t)

	m := f.store(withFlags("a"))

	guard := folder.ModSeq(1)
	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{m.ID}, nil, &guard, 2)
	require.NoError(t, err)
	require.Empty(t, res.Changed)

	res, err = f.repo.DeleteFlags(f.ctx, []uuid.UUID{m.ID}, nil, &guard, 2)
	require.NoError(t, err)
	require.Empty(t, res.Changed)

	require.Equal(t, []string{"a"}, f.flagsOf(m.ID))
}

func TestMessage_ReplaceFlagsWithEmptyListClearsFlags(t *testing.T) {
	f := newFixture(t)

	m := f.store(withFlags("a"))

	guard := folder.ModSeq(1)
	_, err := f.repo.ReplaceFlags(f.ctx, []uuid.UUID{m.ID}, nil, &guard, 2)
	require.NoError(t, err)

	require.Empty(t, f.flagsOf(m.ID))
}

func TestMessage_AddFlagsReportsRejected(t *testing.T) {
	f := newFixture(t)

	old := f.store(withModSeq(2))
	fresh := f.store(withModSeq(9))

	guard := folder.ModSeq(5)
	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{old.ID, fresh.ID}, []string{"x"}, &guard, 10)
	require.NoError(t, err)

	require.Contains(t, res.Changed, old.ID)
	require.Equal(t, []uuid.UUID{fresh.ID}, res.Rejected)
	require.Equal(t, folder.ModSeq(9), f.get(fresh.ID).ModSeq, "rejected message must keep its modseq")
	require.Empty(t, f.flagsOf(fresh.ID))
}

func TestMessage_ZeroGuardRejectsExisting(t *testing.T) {
	f := newFixture(t)

	m := f.store(withModSeq(1))

	guard := folder.ModSeq(0)
	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{m.ID}, []string{"x"}, &guard, 5)
	require.NoError(t, err)

	require.Empty(t, res.Changed)
	require.Equal(t, []uuid.UUID{m.ID}, res.Rejected)
	require.Equal(t, folder.ModSeq(1), f.get(m.ID).ModSeq)
	require.Empty(t, f.flagsOf(m.ID))
}

func TestMessage_NilGuardAppliesChange(t *testing.T) {
	f := newFixture(t)

	m := f.store(withModSeq(9))

	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{m.ID}, []string{"x"}, nil, 10)
	require.NoError(t, err)

	require.Contains(t, res.Changed, m.ID)
	require.Empty(t, res.Rejected)
}

func TestMessage_EmptyFlagListStillReportsRejected(t *testing.T) {
	f := newFixture(t)

	fresh := f.store(withModSeq(9))

	guard := folder.ModSeq(5)
	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{fresh.ID}, nil, &guard, 10)
	require.NoError(t, err)

	require.Empty(t, res.Changed)
	require.Equal(t, []uuid.UUID{fresh.ID}, res.Rejected)
}

// TestMessage_AddFlagsRejectsInInputOrder pins the contract that Rejected
// follows the input slice rather than the accepted map's iteration order.
func TestMessage_AddFlagsRejectsInInputOrder(t *testing.T) {
	f := newFixture(t)

	a := f.store(withModSeq(1), withFlags(`\Seen`))
	b := f.store(withModSeq(5), withFlags(`\Seen`))
	c := f.store(withModSeq(2), withFlags(`\Seen`))

	guard := folder.ModSeq(3) // a and c pass, b does not

	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{c.ID, a.ID, b.ID},
		[]string{`\Flagged`}, &guard, 10)
	require.NoError(t, err)

	require.Equal(t, []uuid.UUID{b.ID}, res.Rejected,
		"Rejected must follow the input slice, not map iteration order")
	require.Contains(t, res.Changed, a.ID)
	require.Contains(t, res.Changed, c.ID)
	require.NotContains(t, res.Changed, b.ID)
}

// TestMessage_AddFlagsNilGuardRejectsNothing pins that a nil guard adds no
// modseq condition at all, however high the stored modseq is.
func TestMessage_AddFlagsNilGuardRejectsNothing(t *testing.T) {
	f := newFixture(t)

	high := f.store(withModSeq(1000), withFlags(`\Seen`))

	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{high.ID},
		[]string{`\Flagged`}, nil, 1)
	require.NoError(t, err)

	require.Empty(t, res.Rejected,
		"a nil guard must not reject anything, however high the stored modseq")
	require.Contains(t, res.Changed, high.ID)
}

// TestMessage_AddFlagsRejectedOrderFollowsInputNotUUIDOrder proves the order
// matters: two rejected ids are fed in reverse UUID order.
func TestMessage_AddFlagsRejectedOrderFollowsInputNotUUIDOrder(t *testing.T) {
	f := newFixture(t)

	x := f.store(withModSeq(5), withFlags(`\Seen`))
	y := f.store(withModSeq(6), withFlags(`\Seen`))
	guard := folder.ModSeq(1)

	// Feed the higher UUID first; a UUID-ordered implementation would swap these.
	first, second := x.ID, y.ID
	if bytes.Compare(second[:], first[:]) < 0 {
		first, second = second, first
	}

	res, err := f.repo.AddFlags(f.ctx, []uuid.UUID{first, second},
		[]string{`\Flagged`}, &guard, 10)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{first, second}, res.Rejected)
}

// addToFolder links an already stored message into fldID with uid.
func (f *fixture) addToFolder(msgID, fldID uuid.UUID, uid int64) {
	f.t.Helper()

	insertEntry(f.t, f, fldID, msgID, uid)
}

// foldersOf returns the folders whose entries reference msgID.
func (f *fixture) foldersOf(msgID uuid.UUID) []uuid.UUID {
	f.t.Helper()

	var ids []uuid.UUID
	for _, row := range f.d.EntriesOfMessage(f.t, f.ctx, f.db, msgID) {
		id, err := foldercore.UUIDFromBlob(row.FolderID)
		require.NoError(f.t, err)
		ids = append(ids, id)
	}
	return ids
}

// highestModSeq reads the mailbox HIGHESTMODSEQ counter of fldID.
func (f *fixture) highestModSeq(fldID uuid.UUID) folder.ModSeq {
	f.t.Helper()

	rows := f.d.IMAPFolders(f.t, f.ctx, f.db, fldID)
	require.Len(f.t, rows, 1)

	return folder.ModSeq(rows[0].HighestModseq)
}

// createdAtModSeq reads the created_at_modseq of the message's entries, which
// all share one value because the entry appeared at one point in time.
func (f *fixture) createdAtModSeq(msgID uuid.UUID) folder.ModSeq {
	f.t.Helper()

	rows := f.d.EntriesOfMessage(f.t, f.ctx, f.db, msgID)
	require.NotEmpty(f.t, rows)

	got := folder.ModSeq(rows[0].CreatedAtModseq)
	for _, row := range rows[1:] {
		require.EqualValues(f.t, got, row.CreatedAtModseq, "entries of one message must agree")
	}
	return got
}

// TestMessage_FlagsAdvanceHighestModSeqOnEveryFolder pins the parity
// requirement that a flag change advances every folder holding the message to
// at least the applied modseq, while leaving created_at_modseq alone.
func TestMessage_FlagsAdvanceHighestModSeqOnEveryFolder(t *testing.T) {
	f := newFixture(t)

	acctID := insertAccount(t, f, "fanout")
	first := insertAccountFolder(t, f, acctID, "INBOX")
	second := insertAccountFolder(t, f, acctID, "Archive")
	insertIMAPFolder(t, f, first)
	insertIMAPFolder(t, f, second)

	msg := f.store(withModSeq(1), withFlags(`\Seen`))
	f.addToFolder(msg.ID, first, 1)
	f.addToFolder(msg.ID, second, 1)

	_, err := f.repo.AddFlags(f.ctx, []uuid.UUID{msg.ID}, []string{`\Flagged`}, nil, 42)
	require.NoError(t, err)

	folders := f.foldersOf(msg.ID)
	require.Len(t, folders, 2)
	for _, fldID := range folders {
		require.GreaterOrEqual(t, uint64(f.highestModSeq(fldID)), uint64(42),
			"every folder holding the message must observe the change")
	}

	require.Equal(t, folder.ModSeq(1), f.createdAtModSeq(msg.ID),
		"a flag change must not move created_at_modseq")
}
