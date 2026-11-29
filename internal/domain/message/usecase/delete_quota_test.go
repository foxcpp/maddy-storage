package messageusecase_test

import (
	"testing"
	"time"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/stretchr/testify/require"
)

func TestDeleteByIDsReleasesUsage(t *testing.T) {
	f := newQuotaFixture(t, messageusecase.Config{})

	kept := f.mustAppend(2000)
	gone := f.mustAppend(3000)

	usage := f.usage()
	require.Equal(t, uint32(2), usage.MessagesCount)
	require.Equal(t, uint64(kept.TotalSize+gone.TotalSize), usage.StorageBytes)

	deleted, err := f.uc.DeleteByIDs(f.ctx, f.acct.ID, f.inboxID(), []uuid.UUID{gone.ID})
	require.NoError(t, err)
	require.Len(t, deleted, 1)

	usage = f.usage()
	require.Equal(t, uint32(1), usage.MessagesCount)
	require.Equal(t, uint64(kept.TotalSize), usage.StorageBytes)
}

func TestDeleteByIDsReleasesOnlyActuallyDeleted(t *testing.T) {
	f := newQuotaFixture(t, messageusecase.Config{})

	msg := f.mustAppend(2000)

	first, err := f.uc.DeleteByIDs(f.ctx, f.acct.ID, f.inboxID(), []uuid.UUID{msg.ID})
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Equal(t, uint32(0), f.usage().MessagesCount)

	// The entry is already soft-deleted, so nothing is released again.
	second, err := f.uc.DeleteByIDs(f.ctx, f.acct.ID, f.inboxID(), []uuid.UUID{msg.ID})
	require.NoError(t, err)
	require.Empty(t, second)

	require.Equal(t, uint32(0), f.usage().MessagesCount)
	require.Equal(t, uint64(0), f.usage().StorageBytes)
}

func TestDeleteUsesExpungeToRelease(t *testing.T) {
	f := newQuotaFixture(t, messageusecase.Config{})

	first := f.mustAppend(2000)
	f.mustAppend(2000)

	uid := f.entryUID(first.ID)
	_, err := f.uc.Delete(f.ctx, f.acct.ID, f.inboxID(), false,
		folder.Range{Values: []uint32{uid}}, false)
	require.NoError(t, err)

	require.Equal(t, uint32(1), f.usage().MessagesCount)
}

func TestCleanDeletedDoesNotReleaseAgain(t *testing.T) {
	f := newQuotaFixture(t, messageusecase.Config{})

	msg := f.mustAppend(2000)
	_, err := f.uc.DeleteByIDs(f.ctx, f.acct.ID, f.inboxID(), []uuid.UUID{msg.ID})
	require.NoError(t, err)
	require.Equal(t, uint32(0), f.usage().MessagesCount)

	// CleanDeleted only looks at entries soft-deleted more than an hour ago.
	f.setEntryDeletedAt(msg.ID, time.Now().Add(-2*time.Hour))

	require.NoError(t, f.uc.CleanDeleted(f.ctx, f.acct.ID, f.inboxID()))

	usage := f.usage()
	require.Equal(t, uint32(0), usage.MessagesCount, "cleanup must not release usage a second time")
	require.Equal(t, uint64(0), usage.StorageBytes)
}

// Storing the \Deleted flag is not an expunge: the entry stays live and keeps
// counting against the quota until the message is actually removed.
func TestStoreDeletedFlagDoesNotRelease(t *testing.T) {
	f := newQuotaFixture(t, messageusecase.Config{})

	msg := f.mustAppend(2000)
	uid := f.entryUID(msg.ID)

	_, err := f.uc.AddFlags(f.ctx, f.acct.ID, f.inboxID(),
		folder.Range{Values: []uint32{uid}}, []string{"\\Deleted"}, nil, false)
	require.NoError(t, err)

	usage := f.usage()
	require.Equal(t, uint32(1), usage.MessagesCount)
	require.Equal(t, uint64(msg.TotalSize), usage.StorageBytes)
}
