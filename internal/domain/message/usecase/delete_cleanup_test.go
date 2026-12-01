package messageusecase

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/locker"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/stretchr/testify/require"
)

// expireEntry backdates the soft deletion of msgID in folderID past the
// one-hour retention, so DeletedEntries starts seeing the row. CleanDeleted
// stamps deleted_at with time.Now(), which is deliberately invisible to its own
// cutoff, so a sweep test has to move the stamp with direct SQL.
func expireEntry(t *testing.T, env *dedupEnv, folderID, msgID uuid.UUID) {
	t.Helper()

	_, err := env.db.Exec(env.ctx, table.FolderEntries.UPDATE().
		SET(table.FolderEntries.DeletedAt.SET(j.Int64(time.Now().Add(-2*time.Hour).UnixMilli()))).
		WHERE(table.FolderEntries.FolderID.EQ(sqlite.ULID(folderID)).
			AND(table.FolderEntries.MessageID.EQ(sqlite.ULID(msgID)))))
	require.NoError(t, err)
}

type cleanupRequestLocker struct {
	locker.Locker
	requests chan string
}

func (l cleanupRequestLocker) Lock(ctx context.Context, name string) (func() error, error) {
	select {
	case l.requests <- name:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return l.Locker.Lock(ctx, name)
}

func TestCleanupWriterFirstPreservesBlob(t *testing.T) {
	for _, kind := range []string{"deleted", "dangling"} {
		t.Run(kind, func(t *testing.T) {
			env := newDedupEnv(t)
			uc := env.usecase(dedup.DefaultConfig(true))
			acct := env.newAccount("cleanup_writer_first")
			body := strings.Repeat("w", 20000)
			raw := attachmentMessageRaw("a.txt", body)
			inbox, err := env.container.Folder().GetByPath(env.ctx, acct.ID, folder.FolderINBOX)
			require.NoError(t, err)
			var doomed *message.Msg
			if kind == "deleted" {
				doomed = createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
				_, err = uc.DeleteByIDs(env.ctx, acct.ID, inbox.ID, []uuid.UUID{doomed.ID})
				require.NoError(t, err)
				expireEntry(t, env, inbox.ID, doomed.ID)
			} else {
				doomed = prepareDanglingMessage(t, uc, acct, raw)
			}
			id := externalPart(t, doomed).ExternalBlobID
			prepared, err := uc.PrepareMessage(env.ctx, acct.ID, time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
			require.NoError(t, err)
			t.Cleanup(func() { _ = prepared.Release() })
			requests := make(chan string, 1)
			cleaner := uc
			cleaner.blobLocker = cleanupRequestLocker{Locker: env.locker, requests: requests}
			ctx, cancel := context.WithTimeout(env.ctx, 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				if kind == "deleted" {
					done <- cleaner.CleanDeleted(ctx, acct.ID, inbox.ID)
				} else {
					done <- cleaner.CleanDanglingMessages(ctx)
				}
			}()
			finished := false
			t.Cleanup(func() {
				cancel()
				_ = prepared.Release()
				if !finished {
					<-done
				}
			})
			select {
			case name := <-requests:
				require.Equal(t, id, name)
			case err := <-done:
				finished = true
				t.Fatalf("cleanup finished without waiting for writer lock: %v", err)
			case <-ctx.Done():
				t.Fatal("cleanup did not request writer lock")
			}
			result, err := uc.AddMessageToFolder(env.ctx, acct.ID, prepared.Message, inbox)
			require.NoError(t, err)
			require.NoError(t, prepared.Release())
			select {
			case err := <-done:
				finished = true
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("cleanup did not finish")
			}
			got := reloadMessage(t, uc, result.Msg.ID)
			require.Contains(t, writePartBody(t, uc, got, externalPart(t, got).Path), body)
		})
	}
}

func TestCleanupWaitsForUniqueBlobDelivery(t *testing.T) {
	env := newDedupEnv(t)
	uc := env.usecase(dedup.Config{})
	first := env.newAccount("unique_first")
	second := env.newAccount("unique_second")
	inbox1, err := env.container.Folder().GetByPath(env.ctx, first.ID, folder.FolderINBOX)
	require.NoError(t, err)
	inbox2, err := env.container.Folder().GetByPath(env.ctx, second.ID, folder.FolderINBOX)
	require.NoError(t, err)
	body := strings.Repeat("u", 20000)
	raw := attachmentMessageRaw("a.txt", body)
	prepared, err := uc.PrepareMessage(env.ctx, first.ID, time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	t.Cleanup(func() { _ = prepared.Release() })
	id := externalNewPart(t, prepared.Message).ExternalID
	result, err := uc.AddMessageToFolder(env.ctx, first.ID, prepared.Message, inbox1)
	require.NoError(t, err)
	_, err = uc.DeleteByIDs(env.ctx, first.ID, inbox1.ID, []uuid.UUID{result.Msg.ID})
	require.NoError(t, err)
	expireEntry(t, env, inbox1.ID, result.Msg.ID)
	requests := make(chan string, 1)
	cleaner := uc
	cleaner.blobLocker = cleanupRequestLocker{Locker: env.locker, requests: requests}
	ctx, cancel := context.WithTimeout(env.ctx, 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- cleaner.CleanDeleted(ctx, first.ID, inbox1.ID) }()
	finished := false
	t.Cleanup(func() {
		cancel()
		_ = prepared.Release()
		if !finished {
			<-done
		}
	})
	select {
	case name := <-requests:
		require.Equal(t, id, name)
	case err := <-done:
		finished = true
		t.Fatalf("cleanup finished before delivery settled: %v", err)
	case <-ctx.Done():
		t.Fatal("cleanup did not request the unique blob lock")
	}
	prepared.Message.ID = uuid.NewV7()
	for i := range prepared.Message.Parts {
		prepared.Message.Parts[i].ID = uuid.NewV7()
	}
	secondResult, err := uc.AddMessageToFolder(env.ctx, second.ID, prepared.Message, inbox2)
	require.NoError(t, err)
	require.NoError(t, prepared.Release())
	select {
	case err := <-done:
		finished = true
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("cleanup did not finish after delivery")
	}
	got := reloadMessage(t, uc, secondResult.Msg.ID)
	require.Contains(t, writePartBody(t, uc, got, externalPart(t, got).Path), body)
}

var errCleanupClaimRollback = errors.New("cleanup claim rollback")

type cleanupRollbackRepos struct {
	repos.Container
	calls int
}

func (r *cleanupRollbackRepos) Tx(ctx context.Context, opts *repos.TxOptions, fn func(context.Context, repos.Repos) error) error {
	r.calls++
	return r.Container.Tx(ctx, opts, func(ctx context.Context, tx repos.Repos) error {
		if err := fn(ctx, tx); err != nil {
			return err
		}
		if r.calls == 2 {
			return errCleanupClaimRollback
		}
		return nil
	})
}

func TestCleanupClaimRollbackLeavesRecoverableTombstone(t *testing.T) {
	uc, blobs, _, acct, container := initDedupTestUsecaseRepos(t, dedup.DefaultConfig(true))
	ctx := context.Background()
	msg := prepareDanglingMessage(t, uc, acct, attachmentMessageRaw("a.txt", strings.Repeat("x", 20000)))
	id := externalPart(t, msg).ExternalBlobID
	l := &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs}
	uc.blobLocker = l
	uc.repos = &cleanupRollbackRepos{Container: container}
	require.ErrorIs(t, uc.CleanDanglingMessages(ctx), errCleanupClaimRollback)
	require.Equal(t, []string{id}, l.acquired)
	require.Equal(t, l.acquired, l.released)
	require.NotEmpty(t, readBlob(t, blobs, id))
	orphans, err := container.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{id}, orphans)
	uc.repos = container
	require.NoError(t, uc.ReclaimOrphanBlobs(ctx, 0))
	_, err = blobs.Open(ctx, id)
	require.ErrorIs(t, err, blob.ErrNotFound)
}

func TestCleanupLockFailureLeavesRecoverableTombstone(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := context.Background()
	msg := prepareDanglingMessage(t, uc, acct, attachmentMessageRaw("a.txt", strings.Repeat("x", 20000)))
	id := externalPart(t, msg).ExternalBlobID
	uc.blobLocker = &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs, failAt: 1}
	require.ErrorIs(t, uc.CleanDanglingMessages(ctx), context.DeadlineExceeded)
	require.NotEmpty(t, readBlob(t, blobs, id))
	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{id}, orphans)
}

// requireEntryExpired fails unless the sweep query itself returns the backdated
// entry. Without this a test could silently pass on an early return: an entry
// the query does not see leaves CleanDeleted with nothing to do.
func requireEntryExpired(t *testing.T, env *dedupEnv, folderID, msgID uuid.UUID) {
	t.Helper()

	ents, err := env.container.Folder().DeletedEntries(env.ctx, folderID, time.Now().Add(-time.Hour), 100)
	require.NoError(t, err)
	require.Len(t, ents, 1, "precondition: the backdated entry must be past the retention period")
	require.Equal(t, msgID, ents[0].MsgID)
}

// requireMessageGone fails unless the message row no longer exists, which is
// what CleanDeleted does just before releasing blobs. Asserting it keeps a test
// from passing because the sweep returned early.
func requireMessageGone(t *testing.T, env *dedupEnv, msgID uuid.UUID) {
	t.Helper()

	msgs, err := env.container.Message().GetByIDs(env.ctx, 0, message.PartialMsgParts, msgID)
	require.NoError(t, err)
	require.Empty(t, msgs, "the expired message must have been deleted from the database")
}

// TestCleanDeletedReleasesBlobOfExpiredEntry covers the ordinary EXPUNGE
// cleanup path: an entry soft-deleted more than an hour ago is swept, and the
// blob its part references is released through the reference counter. The
// sweep is the only thing that turns an EXPUNGE into a blob release, so
// dropping its externalIDs argument leaks every deduplicated attachment
// forever.
func TestCleanDeletedReleasesBlobOfExpiredEntry(t *testing.T) {
	env := newDedupEnv(t)
	uc := env.usecase(dedup.DefaultConfig(true))
	acct := env.newAccount("clean_deleted")
	body := strings.Repeat("a", 20000)

	msg := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
	part := externalPart(t, msg)
	require.True(t, strings.HasPrefix(part.ExternalBlobID, dedup.NamePrefix),
		"precondition: the part must be deduplicated")
	require.Equal(t, []string{part.ExternalBlobID}, dedupStoreNames(env.blobs))

	inbox, err := uc.repos.Folder().GetByPath(env.ctx, acct.ID, folder.FolderINBOX)
	require.NoError(t, err)

	_, err = uc.DeleteByIDs(env.ctx, acct.ID, inbox.ID, []uuid.UUID{msg.ID})
	require.NoError(t, err)

	expireEntry(t, env, inbox.ID, msg.ID)
	requireEntryExpired(t, env, inbox.ID, msg.ID)

	require.NoError(t, uc.CleanDeleted(env.ctx, acct.ID, inbox.ID))

	requireMessageGone(t, env, msg.ID)
	_, err = env.blobs.Open(env.ctx, part.ExternalBlobID)
	require.ErrorIs(t, err, blob.ErrNotFound,
		"the blob of an expired entry must be released on the ordinary deletion path")
	require.Empty(t, dedupStoreNames(env.blobs))
}

// TestCleanDeletedKeepsBlobSharedWithSurvivingMessage covers "Shared blob
// survives partial deletion" through the sweep: two messages share one blob,
// only one expires, and both the blob and the surviving message must remain.
func TestCleanDeletedKeepsBlobSharedWithSurvivingMessage(t *testing.T) {
	env := newDedupEnv(t)
	uc := env.usecase(dedup.DefaultConfig(true))
	acct := env.newAccount("clean_shared")
	body := strings.Repeat("a", 20000)

	doomed := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
	survivor := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
	sharedID := externalPart(t, doomed).ExternalBlobID
	require.Equal(t, sharedID, externalPart(t, survivor).ExternalBlobID,
		"precondition: identical attachments must share one blob")
	content := readBlob(t, env.blobs, sharedID)

	inbox, err := uc.repos.Folder().GetByPath(env.ctx, acct.ID, folder.FolderINBOX)
	require.NoError(t, err)

	_, err = uc.DeleteByIDs(env.ctx, acct.ID, inbox.ID, []uuid.UUID{doomed.ID})
	require.NoError(t, err)

	expireEntry(t, env, inbox.ID, doomed.ID)
	requireEntryExpired(t, env, inbox.ID, doomed.ID)

	require.NoError(t, uc.CleanDeleted(env.ctx, acct.ID, inbox.ID))

	requireMessageGone(t, env, doomed.ID)

	_, err = env.blobs.Open(env.ctx, sharedID)
	require.NoError(t, err, "a blob another message still references must survive the sweep")
	require.Equal(t, content, readBlob(t, env.blobs, sharedID))

	reloaded := reloadMessage(t, uc, survivor.ID)
	require.Contains(t, writePartBody(t, uc, reloaded, externalPart(t, reloaded).Path), body,
		"the surviving message must still read the shared blob back")
}

func TestCleanDeletedPreservesOtherEntriesUntilTheirRetentionExpires(t *testing.T) {
	env := newDedupEnv(t)
	uc := env.usecase(dedup.DefaultConfig(true))
	owner := env.newAccount("owner")
	other := env.newAccount("other")
	body := strings.Repeat("r", 20000)
	msg := createTestMessageWithAttachment(t, uc, owner, "a.txt", body)
	id := externalPart(t, msg).ExternalBlobID
	source, err := env.container.Folder().GetByPath(env.ctx, owner.ID, folder.FolderINBOX)
	require.NoError(t, err)
	otherInbox, err := env.container.Folder().GetByPath(env.ctx, other.ID, folder.FolderINBOX)
	require.NoError(t, err)
	fresh, err := env.folders().Create(env.ctx, owner.ID, "fresh", folder.RoleNone, false)
	require.NoError(t, err)
	for _, target := range []*folder.Folder{otherInbox, fresh} {
		uids, err := env.container.IMAPFolder().NextUID(env.ctx, target.ID, 1)
		require.NoError(t, err)
		require.NoError(t, env.container.Folder().CreateEntry(env.ctx, folder.NewEntry(target.ID, msg.ID, uids[0], msg.ModSeq, time.Now())))
	}
	_, err = uc.DeleteByIDs(env.ctx, owner.ID, source.ID, []uuid.UUID{msg.ID})
	require.NoError(t, err)
	expireEntry(t, env, source.ID, msg.ID)
	_, err = uc.DeleteByIDs(env.ctx, owner.ID, fresh.ID, []uuid.UUID{msg.ID})
	require.NoError(t, err)
	require.NoError(t, uc.CleanDeleted(env.ctx, owner.ID, source.ID))
	require.NoError(t, uc.CleanDeleted(env.ctx, owner.ID, source.ID))
	processed, err := env.container.Folder().DeletedEntries(env.ctx, source.ID, time.Now(), 100)
	require.NoError(t, err)
	require.Empty(t, processed, "expired entry must make progress")
	freshEntries, err := env.container.Folder().DeletedEntries(env.ctx, fresh.ID, time.Now().Add(time.Hour), 100)
	require.NoError(t, err)
	require.Len(t, freshEntries, 1, "unexpired deletion must stay attached")
	require.Equal(t, msg.ID, freshEntries[0].MsgID)
	require.NotEmpty(t, readBlob(t, env.blobs, id))
	retained := reloadMessage(t, uc, msg.ID)
	require.Contains(t, writePartBody(t, uc, retained, externalPart(t, retained).Path), body,
		"the retained message's parts must stay intact while an unexpired entry references it")

	_, err = uc.DeleteByIDs(env.ctx, other.ID, otherInbox.ID, []uuid.UUID{msg.ID})
	require.NoError(t, err)
	expireEntry(t, env, otherInbox.ID, msg.ID)
	require.NoError(t, uc.CleanDeleted(env.ctx, other.ID, otherInbox.ID))
	require.NotEmpty(t, readBlob(t, env.blobs, id), "unexpired deleted entry still retains the message")

	expireEntry(t, env, fresh.ID, msg.ID)
	require.NoError(t, uc.CleanDeleted(env.ctx, owner.ID, fresh.ID))
	_, err = env.blobs.Open(env.ctx, id)
	require.ErrorIs(t, err, blob.ErrNotFound, "the final expired reference releases the blob")
}

// TestCleanDeletedPurgesEntryWithNulledMessage covers the pre-existing cascade
// damage: deleting a message while a folder entry still references it sets
// folder_entries.message_id to NULL. Such expired rows must still be purged,
// otherwise DeletedEntries returns them forever and the sweep never progresses.
func TestCleanDeletedPurgesEntryWithNulledMessage(t *testing.T) {
	env := newDedupEnv(t)
	uc := env.usecase(dedup.DefaultConfig(false))
	acct := env.newAccount("nulled_entry")
	body := strings.Repeat("n", 20000)
	msg := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
	inbox, err := env.container.Folder().GetByPath(env.ctx, acct.ID, folder.FolderINBOX)
	require.NoError(t, err)
	ents, err := env.container.Folder().GetEntryByIDs(env.ctx, inbox.ID, []uuid.UUID{msg.ID})
	require.NoError(t, err)
	require.Len(t, ents, 1)
	_, err = uc.DeleteByIDs(env.ctx, acct.ID, inbox.ID, []uuid.UUID{msg.ID})
	require.NoError(t, err)

	// Reproduce the pre-existing damage directly: the ON DELETE SET NULL foreign
	// key clears message_id while the entry survives.
	_, err = env.db.Exec(env.ctx, table.Messages.DELETE().
		WHERE(table.Messages.ID.EQ(sqlite.ULID(msg.ID))))
	require.NoError(t, err)
	got, err := env.container.Folder().GetEntryByIDs(env.ctx, inbox.ID, []uuid.UUID{msg.ID})
	require.NoError(t, err)
	require.Empty(t, got, "precondition: the entry no longer has a message")

	_, err = env.db.Exec(env.ctx, table.FolderEntries.UPDATE().
		SET(table.FolderEntries.DeletedAt.SET(j.Int64(time.Now().Add(-2*time.Hour).UnixMilli()))).
		WHERE(table.FolderEntries.FolderID.EQ(sqlite.ULID(inbox.ID)).
			AND(table.FolderEntries.UID.EQ(j.Int(int64(ents[0].IMAPUID))))))
	require.NoError(t, err)
	requireEntryExpiredWithoutMessage(t, env, inbox.ID)

	require.NoError(t, uc.CleanDeleted(env.ctx, acct.ID, inbox.ID))

	for i := 0; i < 2; i++ {
		left, err := env.container.Folder().DeletedEntries(env.ctx, inbox.ID, time.Now(), 100)
		require.NoError(t, err)
		require.Empty(t, left, "a permanently deleted entry must not be selected again")
		require.NoError(t, uc.CleanDeleted(env.ctx, acct.ID, inbox.ID))
	}
}

// requireEntryExpiredWithoutMessage is requireEntryExpired for an entry whose
// message reference was already cleared, so only its folder and UID remain.
func requireEntryExpiredWithoutMessage(t *testing.T, env *dedupEnv, folderID uuid.UUID) {
	t.Helper()

	ents, err := env.container.Folder().DeletedEntries(env.ctx, folderID, time.Now().Add(-time.Hour), 100)
	require.NoError(t, err)
	require.Len(t, ents, 1, "precondition: the backdated entry must be past the retention period")
	require.Equal(t, uuid.UUID{}, ents[0].MsgID)
}

// purgeUIDProbe records the exact UID list CleanDeleted passes to
// PurgeDeletedEntries, so a wrong-length or padded argument list cannot pass
// unnoticed: uid 0 matches nothing thanks to CHECK(uid > 0), which would hide
// such a bug from any behavioural assertion.
type purgeUIDProbe struct {
	repos.Container
	calls *[][]uint32
}

func (r purgeUIDProbe) Tx(ctx context.Context, opts *repos.TxOptions, f func(context.Context, repos.Repos) error) error {
	return r.Container.Tx(ctx, opts, func(ctx context.Context, tx repos.Repos) error {
		return f(ctx, purgeUIDProbeTx{Repos: tx, calls: r.calls})
	})
}

type purgeUIDProbeTx struct {
	repos.Repos
	calls *[][]uint32
}

func (r purgeUIDProbeTx) Folder() folder.Repo {
	return purgeUIDProbeFolder{Repo: r.Repos.Folder(), calls: r.calls}
}

type purgeUIDProbeFolder struct {
	folder.Repo
	calls *[][]uint32
}

func (r purgeUIDProbeFolder) PurgeDeletedEntries(ctx context.Context, folderID uuid.UUID, uids []uint32, deletedLt time.Time) ([]folder.Entry, error) {
	*r.calls = append(*r.calls, slices.Clone(uids))
	return r.Repo.PurgeDeletedEntries(ctx, folderID, uids, deletedLt)
}

// TestCleanDeletedPurgesExactlyInspectedUIDs pins the UID argument CleanDeleted
// builds from the inspected entries. A slice sized with len(ents) and then
// appended to doubles its length with leading zeros; uid 0 matches no row, so
// the sweep still works and only the argument list reveals the bug.
func TestCleanDeletedPurgesExactlyInspectedUIDs(t *testing.T) {
	env := newDedupEnv(t)
	uc := env.usecase(dedup.DefaultConfig(false))
	acct := env.newAccount("purge_uids")
	inbox, err := env.container.Folder().GetByPath(env.ctx, acct.ID, folder.FolderINBOX)
	require.NoError(t, err)

	var want []uint32
	for _, value := range []string{"a", "b"} {
		msg := createTestMessageWithAttachment(t, uc, acct, "a.txt", strings.Repeat(value, 20000))
		ents, err := env.container.Folder().GetEntryByIDs(env.ctx, inbox.ID, []uuid.UUID{msg.ID})
		require.NoError(t, err)
		require.Len(t, ents, 1)
		want = append(want, ents[0].IMAPUID)

		_, err = uc.DeleteByIDs(env.ctx, acct.ID, inbox.ID, []uuid.UUID{msg.ID})
		require.NoError(t, err)
		expireEntry(t, env, inbox.ID, msg.ID)
	}
	slices.Sort(want)

	var calls [][]uint32
	uc.repos = purgeUIDProbe{Container: env.container, calls: &calls}

	require.NoError(t, uc.CleanDeleted(env.ctx, acct.ID, inbox.ID))

	require.Len(t, calls, 1, "one sweep must issue exactly one purge")
	got := slices.Clone(calls[0])
	slices.Sort(got)
	require.Equal(t, want, got, "the purge must receive exactly the inspected UIDs, with no padding")
}

// adoptAfterSelection wraps the container and inserts a real folder entry for
// msgID after DanglingMsgIDs has already selected the message, so the delete
// that follows must re-check the reference rather than trust the selection.
type adoptAfterSelection struct {
	repos.Container
	entry folder.Entry
	once  bool
}

func (r *adoptAfterSelection) Message() message.Repo {
	return adoptAfterSelectionMessage{Repo: r.Container.Message(), outer: r}
}

type adoptAfterSelectionMessage struct {
	message.Repo
	outer *adoptAfterSelection
}

func (r adoptAfterSelectionMessage) DanglingMsgIDs(ctx context.Context, limit int) ([]uuid.UUID, error) {
	ids, err := r.Repo.DanglingMsgIDs(ctx, limit)
	if err != nil {
		return nil, err
	}
	if !r.outer.once {
		r.outer.once = true
		if err := r.outer.Container.Folder().CreateEntry(ctx, r.outer.entry); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// TestCleanDanglingMessagesOnlyDeletesUnreferenced covers the dangling cleanup
// entry point: a message with no folder entry is removed with its blob, while a
// message that gained an entry after selection survives with its blob.
func TestCleanDanglingMessagesOnlyDeletesUnreferenced(t *testing.T) {
	env := newDedupEnv(t)
	uc := env.usecase(dedup.DefaultConfig(false))
	acct := env.newAccount("dangling_conditional")
	inbox, err := env.container.Folder().GetByPath(env.ctx, acct.ID, folder.FolderINBOX)
	require.NoError(t, err)

	dangling := prepareDanglingMessage(t, uc, acct, attachmentMessageRaw("a.txt", strings.Repeat("d", 20000)))
	danglingID := externalPart(t, dangling).ExternalBlobID
	adopted := prepareDanglingMessage(t, uc, acct, attachmentMessageRaw("b.txt", strings.Repeat("e", 20000)))
	adoptedID := externalPart(t, adopted).ExternalBlobID
	uids, err := env.container.IMAPFolder().NextUID(env.ctx, inbox.ID, 1)
	require.NoError(t, err)
	uc.repos = &adoptAfterSelection{
		Container: env.container,
		entry:     folder.NewEntry(inbox.ID, adopted.ID, uids[0], adopted.ModSeq, time.Now()),
	}

	require.NoError(t, uc.CleanDanglingMessages(env.ctx))

	requireMessageGone(t, env, dangling.ID)
	_, err = env.blobs.Open(env.ctx, danglingID)
	require.ErrorIs(t, err, blob.ErrNotFound, "a dangling message's blob must be released")
	require.Contains(t, writePartBody(t, uc, reloadMessage(t, uc, adopted.ID), externalPart(t, adopted).Path),
		strings.Repeat("e", 20000), "a message that gained an entry must survive")
	_, err = env.blobs.Open(env.ctx, adoptedID)
	require.NoError(t, err, "a referenced message's blob must survive")
}
