package messageusecase_test

import (
	"context"
	"testing"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"github.com/stretchr/testify/require"
)

// createFolder adds a folder to the fixture's account. It goes through the
// folder use case because a folder needs its IMAP counters row, and Copy reads
// it for the target folder.
func (f *quotaFixture) createFolder(name string) *folder.Folder {
	f.t.Helper()

	folders := folderusecase.New(f.repos, f.searcher)
	fld, err := folders.Create(f.ctx, f.acct.ID, name, folder.RoleNone, false)
	require.NoError(f.t, err)

	return fld
}

// copyMsg copies one message by its UID from INBOX to targetPath.
func (f *quotaFixture) copyMsg(msg *message.Msg, targetPath string) error {
	f.t.Helper()

	inbox, err := f.repos.Folder().GetByPath(f.ctx, f.acct.ID, "INBOX")
	require.NoError(f.t, err)

	entry, err := f.repos.Folder().GetEntryByIDs(f.ctx, inbox.ID, []uuid.UUID{msg.ID})
	require.NoError(f.t, err)
	require.Len(f.t, entry, 1)

	_, err = f.uc.Copy(f.ctx, f.acct.ID,
		folder.Range{Values: []uint32{entry[0].IMAPUID}},
		inbox.ID, targetPath)
	return err
}

func TestCopyCountsUsageOnceMore(t *testing.T) {
	f := newQuotaFixture(t, messageusecase.Config{})
	f.createFolder("Archive")

	msg := f.mustAppend(2000)
	require.Equal(t, uint32(1), f.usage().MessagesCount)

	require.NoError(t, f.copyMsg(msg, "Archive"))

	// A copy is a second folder entry for the same content, so the account is
	// charged for it twice: logical usage, not deduplicated storage.
	usage := f.usage()
	require.Equal(t, uint32(2), usage.MessagesCount)
	require.Equal(t, uint64(2*msg.TotalSize), usage.StorageBytes)
}

func TestCopyRejectedByCountLimit(t *testing.T) {
	f := newQuotaFixture(t, messageusecase.Config{
		DefaultQuotas: quota.EffectiveQuota{MaxMessagesCount: 1},
	})
	archive := f.createFolder("Archive")

	msg := f.mustAppend(2000)

	err := f.copyMsg(msg, "Archive")
	require.ErrorIs(t, err, messageusecase.ErrQuotaExceeded)

	require.Equal(t, uint32(1), f.usage().MessagesCount)

	total, _, terr := f.repos.Folder().EntryTotals(f.ctx, []uuid.UUID{archive.ID})
	require.NoError(t, terr)
	require.Equal(t, uint32(0), total, "rejected copy must not create an entry")
}

func TestCopyRejectedBySizeLimit(t *testing.T) {
	const size = 2000

	f := newQuotaFixture(t, messageusecase.Config{
		DefaultQuotas: quota.EffectiveQuota{MaxStorageBytes: 2*size - 1},
	})
	archive := f.createFolder("Archive")

	msg := f.mustAppend(size)

	err := f.copyMsg(msg, "Archive")
	require.ErrorIs(t, err, messageusecase.ErrQuotaExceeded)

	require.Equal(t, uint64(size), f.usage().StorageBytes)

	total, _, terr := f.repos.Folder().EntryTotals(f.ctx, []uuid.UUID{archive.ID})
	require.NoError(t, terr)
	require.Equal(t, uint32(0), total)
}

func TestCopyRejectsOversizeMessage(t *testing.T) {
	const size = 2000

	f := newQuotaFixture(t, messageusecase.Config{})
	archive := f.createFolder("Archive")

	// Stored while the cap was unlimited, then the cap is lowered: an existing
	// message may still be larger than the account's current per-message limit.
	msg := f.mustAppend(size)
	require.NoError(t, f.repos.Tx(f.ctx, nil, func(ctx context.Context, r repos.Repos) error {
		override := uint32(size - 1)
		return r.Quota().UpdateAccountQuota(ctx, f.acct.ID, &quota.Quota{MaxMessageSize: &override})
	}))

	err := f.copyMsg(msg, "Archive")
	require.ErrorIs(t, err, messageusecase.ErrMessageTooLarge)
	require.NotErrorIs(t, err, messageusecase.ErrQuotaExceeded)

	total, _, terr := f.repos.Folder().EntryTotals(f.ctx, []uuid.UUID{archive.ID})
	require.NoError(t, terr)
	require.Equal(t, uint32(0), total)
}

func TestMoveDoesNotChangeUsage(t *testing.T) {
	f := newQuotaFixture(t, messageusecase.Config{})
	f.createFolder("Archive")

	msg := f.mustAppend(2000)
	before := f.usage()

	inbox, err := f.repos.Folder().GetByPath(f.ctx, f.acct.ID, "INBOX")
	require.NoError(t, err)

	_, err = f.uc.Move(f.ctx, f.acct.ID, folder.Range{Values: []uint32{1}}, inbox.ID, "Archive", false)
	require.NoError(t, err)

	// A move reuses the rows: one live entry before, one after.
	after := f.usage()
	require.Equal(t, before.MessagesCount, after.MessagesCount)
	require.Equal(t, before.StorageBytes, after.StorageBytes)
	require.Equal(t, uint64(msg.TotalSize), after.StorageBytes)
}
