package messageusecase_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	searchersqlite "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// quotaBody returns a message of exactly n octets with CRLF line endings, so
// that tests can compare the size limit against TotalSize without guessing how
// the parser splits a header from a body.
func quotaBody(n int) string {
	const header = "Subject: quota test\r\n\r\n"
	if n <= len(header) {
		n = len(header)
	}
	return header + strings.Repeat("x", n-len(header))
}

type quotaFixture struct {
	t        *testing.T
	ctx      context.Context
	uc       messageusecase.Usecase
	blobs    *storememory.Store
	acct     *account.Account
	db       sqlite.DB
	repos    repos.Container
	searcher searcher.Searcher
}

func newQuotaFixture(t *testing.T, cfg messageusecase.Config) *quotaFixture {
	t.Helper()

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	blobs := storememory.New()
	db, rs := testrepos.Sqlite(t)
	srch := searchersqlite.New(db, searchersqlite.Cfg{})

	acctUC := accountusecase.NewAccount(accountusecase.Cfg{}, rs, accountusecase.StubAuth{})
	acct, err := acctUC.Create(ctx, "quota-test")
	require.NoError(t, err)

	msgUC, err := messageusecase.New(
		cfg,
		rs,
		searchersqlite.New(db, searchersqlite.Cfg{}),
		blobs, blobs,
		lockmemory.New(),
	)
	require.NoError(t, err)

	return &quotaFixture{
		t:        t,
		ctx:      ctx,
		uc:       msgUC,
		blobs:    blobs,
		acct:     acct,
		db:       db,
		repos:    rs,
		searcher: srch,
	}
}

// appendBody stores a message of exactly n octets in INBOX.
func (f *quotaFixture) appendBody(n int) (*messageusecase.CreateData, error) {
	f.t.Helper()

	body := quotaBody(n)
	return f.uc.CreateMessage(f.ctx, f.acct.ID, "INBOX", time.Now(), nil,
		int64(len(body)), strings.NewReader(body))
}

func (f *quotaFixture) mustAppend(n int) *message.Msg {
	f.t.Helper()

	data, err := f.appendBody(n)
	require.NoError(f.t, err)
	return data.Msg
}

func (f *quotaFixture) usage() *quota.Usage {
	f.t.Helper()

	usage, err := f.repos.Quota().GetUsage(f.ctx, f.acct.ID)
	require.NoError(f.t, err)
	return usage
}

// inboxID resolves the INBOX folder of the fixture account.
func (f *quotaFixture) inboxID() uuid.UUID {
	f.t.Helper()

	inbox, err := f.repos.Folder().GetByPath(f.ctx, f.acct.ID, "INBOX")
	require.NoError(f.t, err)
	return inbox.ID
}

// entryUID reports the IMAP UID the message has in INBOX.
func (f *quotaFixture) entryUID(msgID uuid.UUID) uint32 {
	f.t.Helper()

	ents, err := f.repos.Folder().GetEntryByIDs(f.ctx, f.inboxID(), []uuid.UUID{msgID})
	require.NoError(f.t, err)
	require.Len(f.t, ents, 1)
	return ents[0].IMAPUID
}

// setEntryDeletedAt pretends the entry was soft-deleted long enough ago for
// CleanDeleted to pick it up.
func (f *quotaFixture) setEntryDeletedAt(msgID uuid.UUID, at time.Time) {
	f.t.Helper()

	stmt := table.FolderEntries.UPDATE(table.FolderEntries.DeletedAt).
		SET(table.FolderEntries.DeletedAt.SET(j.Int64(at.UnixMilli()))).
		WHERE(table.FolderEntries.MessageID.EQ(sqlite.ULID(msgID)))
	_, err := f.db.Exec(f.ctx, stmt)
	require.NoError(f.t, err)
}

// inboxTotals reports what the folder actually contains, independently of the
// usage counter, so a rejection can be shown to leave no entry behind.
func (f *quotaFixture) inboxTotals() (uint32, uint64) {
	f.t.Helper()

	inbox, err := f.repos.Folder().GetByPath(f.ctx, f.acct.ID, "INBOX")
	require.NoError(f.t, err)

	count, size, err := f.repos.Folder().EntryTotals(f.ctx, []uuid.UUID{inbox.ID})
	require.NoError(f.t, err)
	return count, size
}

func TestAddMessageToFolderCountsUsage(t *testing.T) {
	f := newQuotaFixture(t, messageusecase.Config{})

	// Bodies larger than the inline part size land in the blob store, so this
	// also proves usage is charged for externally stored parts.
	msg := f.mustAppend(16384 + 100)
	require.Equal(t, 16384+100, int(msg.TotalSize), "body size assumption is wrong")

	usage := f.usage()
	require.Equal(t, uint32(1), usage.MessagesCount)
	require.Equal(t, uint64(msg.TotalSize), usage.StorageBytes)
}

func TestAddMessageToFolderMaxMessageSizeAcceptsExactlyAtLimit(t *testing.T) {
	const size = 2000

	f := newQuotaFixture(t, messageusecase.Config{
		DefaultQuotas: quota.EffectiveQuota{MaxMessageSize: size},
	})

	msg, err := f.appendBody(size)
	require.NoError(t, err, "a message exactly at the size limit must be accepted")
	require.Equal(t, size, int(msg.Msg.TotalSize))
}

func TestAddMessageToFolderRejectsOversizeMessage(t *testing.T) {
	const size = 2000

	f := newQuotaFixture(t, messageusecase.Config{
		DefaultQuotas: quota.EffectiveQuota{MaxMessageSize: size - 1},
	})

	_, err := f.appendBody(size)
	require.ErrorIs(t, err, messageusecase.ErrMessageTooLarge)
	require.NotErrorIs(t, err, messageusecase.ErrQuotaExceeded)

	usage := f.usage()
	require.Equal(t, uint32(0), usage.MessagesCount, "rejected message must not be charged")
	require.Equal(t, uint64(0), usage.StorageBytes)

	count, total := f.inboxTotals()
	require.Equal(t, uint32(0), count, "rejected message must not be stored")
	require.Equal(t, uint64(0), total)
}

func TestAddMessageToFolderRejectsOnMessageCount(t *testing.T) {
	f := newQuotaFixture(t, messageusecase.Config{
		DefaultQuotas: quota.EffectiveQuota{MaxMessagesCount: 2},
	})

	f.mustAppend(2000)
	f.mustAppend(2000)

	_, err := f.appendBody(2000)
	require.ErrorIs(t, err, messageusecase.ErrQuotaExceeded)
	require.NotErrorIs(t, err, messageusecase.ErrMessageTooLarge)

	require.Equal(t, uint32(2), f.usage().MessagesCount)
	count, _ := f.inboxTotals()
	require.Equal(t, uint32(2), count)
}

func TestAddMessageToFolderRejectsOnTotalSize(t *testing.T) {
	const size = 2000

	f := newQuotaFixture(t, messageusecase.Config{
		DefaultQuotas: quota.EffectiveQuota{MaxStorageBytes: 2 * size},
	})

	f.mustAppend(size)
	f.mustAppend(size)

	_, err := f.appendBody(size)
	require.ErrorIs(t, err, messageusecase.ErrQuotaExceeded)

	require.Equal(t, uint64(2*size), f.usage().StorageBytes)
	count, total := f.inboxTotals()
	require.Equal(t, uint32(2), count)
	require.Equal(t, uint64(2*size), total)
}

func TestAddMessageToFolderLeavesNoBlobsOnRejection(t *testing.T) {
	f := newQuotaFixture(t, messageusecase.Config{
		DefaultQuotas: quota.EffectiveQuota{MaxMessageSize: 500},
	})

	// Larger than the inline part size, so the rejected message pushed its body
	// into the blob store before the quota check ran.
	body := quotaBody(16384)
	_, err := f.uc.CreateMessage(f.ctx, f.acct.ID, "INBOX", time.Now(), nil,
		int64(len(body)), strings.NewReader(body))
	require.ErrorIs(t, err, messageusecase.ErrMessageTooLarge)

	require.Equal(t, 0, f.blobs.Len(), "rejected message must not leave blobs behind")
}

func TestAddMessageToFolderUsesAccountOverride(t *testing.T) {
	f := newQuotaFixture(t, messageusecase.Config{
		DefaultQuotas: quota.EffectiveQuota{MaxMessagesCount: 5},
	})

	override := uint32(1)
	require.NoError(t, f.repos.Quota().UpdateAccountQuota(f.ctx, f.acct.ID, &quota.Quota{
		AccountID:        f.acct.ID,
		MaxMessagesCount: &override,
	}))

	f.mustAppend(2000)

	_, err := f.appendBody(2000)
	require.ErrorIs(t, err, messageusecase.ErrQuotaExceeded)
	require.Equal(t, uint32(1), f.usage().MessagesCount)
}
