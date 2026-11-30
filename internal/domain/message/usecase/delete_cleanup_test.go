package messageusecase

import (
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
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
