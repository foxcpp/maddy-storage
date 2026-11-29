package folderusecase_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	searchersqlite "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// quotaBody returns a message of exactly n octets with CRLF line endings.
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
	folders  folderusecase.Folder
	messages messageusecase.Usecase
	acct     *account.Account
	repos    repos.Container
}

func newQuotaFixture(t *testing.T) *quotaFixture {
	t.Helper()

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	blobs := storememory.New()
	db, rs := testrepos.Sqlite(t)
	srch := searchersqlite.New(db, searchersqlite.Cfg{})

	acctUC := accountusecase.NewAccount(accountusecase.Cfg{}, rs, accountusecase.StubAuth{})
	acct, err := acctUC.Create(ctx, "quota-test")
	require.NoError(t, err)

	var blobStore blob.Store = blobs

	msgUC, err := messageusecase.New(
		messageusecase.Config{},
		rs,
		srch,
		blobStore, blobs,
		lockmemory.New(),
	)
	require.NoError(t, err)

	return &quotaFixture{
		t:        t,
		ctx:      ctx,
		folders:  folderusecase.New(rs, srch),
		messages: msgUC,
		acct:     acct,
		repos:    rs,
	}
}

func (f *quotaFixture) createFolder(name string) *folder.Folder {
	f.t.Helper()

	fld, err := f.folders.Create(f.ctx, f.acct.ID, name, folder.RoleNone, false)
	require.NoError(f.t, err)
	return fld
}

// appendTo stores a message of exactly n octets into the given folder path.
func (f *quotaFixture) appendTo(path string, n int) *message.Msg {
	f.t.Helper()

	body := quotaBody(n)
	data, err := f.messages.CreateMessage(f.ctx, f.acct.ID, path, time.Now(), nil,
		int64(len(body)), strings.NewReader(body))
	require.NoError(f.t, err)
	return data.Msg
}

func (f *quotaFixture) usage() *quota.Usage {
	f.t.Helper()

	usage, err := f.repos.Quota().GetUsage(f.ctx, f.acct.ID)
	require.NoError(f.t, err)
	return usage
}

func TestDeleteFolderReleasesUsage(t *testing.T) {
	f := newQuotaFixture(t)

	f.appendTo("INBOX", 2000)
	f.appendTo("INBOX", 2000)

	f.createFolder("Archive")
	archived := f.appendTo("Archive", 3000)

	require.Equal(t, uint32(3), f.usage().MessagesCount)

	_, err := f.folders.Delete(f.ctx, f.acct.ID, false, "Archive")
	require.NoError(t, err)

	usage := f.usage()
	require.Equal(t, uint32(2), usage.MessagesCount)
	require.Equal(t, uint64(4000), usage.StorageBytes)
	require.Equal(t, 3000, int(archived.TotalSize))
}

func TestDeleteTreeReleasesUsage(t *testing.T) {
	f := newQuotaFixture(t)

	parent := f.createFolder("Parent")
	f.appendTo(parent.Path, 2000)

	child := f.createFolder("Parent/Child")
	f.appendTo(child.Path, 3000)

	f.appendTo("INBOX", 4000)

	require.Equal(t, uint32(3), f.usage().MessagesCount)
	require.Equal(t, uint64(9000), f.usage().StorageBytes)

	_, err := f.folders.Delete(f.ctx, f.acct.ID, true, "Parent")
	require.NoError(t, err)

	usage := f.usage()
	require.Equal(t, uint32(1), usage.MessagesCount, "recursive delete must release the whole subtree")
	require.Equal(t, uint64(4000), usage.StorageBytes)
}

func TestDeleteFolderFailureKeepsUsage(t *testing.T) {
	f := newQuotaFixture(t)

	f.createFolder("Parent")
	f.appendTo("Parent", 2000)
	child := f.createFolder("Parent/Child")
	f.appendTo(child.Path, 3000)

	require.Equal(t, uint32(2), f.usage().MessagesCount)

	// Non-recursive delete of a folder with a child must fail and must not
	// release the usage of either folder.
	_, err := f.folders.Delete(f.ctx, f.acct.ID, false, "Parent")
	require.ErrorIs(t, err, folder.ErrHasChildren)

	usage := f.usage()
	require.Equal(t, uint32(2), usage.MessagesCount)
	require.Equal(t, uint64(5000), usage.StorageBytes)
}

func TestDeleteFolderKeepsConcurrentAppend(t *testing.T) {
	f := newQuotaFixture(t)

	f.createFolder("Archive")
	f.appendTo("Archive", 3000)

	// A message arriving in a different folder between the delete and the
	// usage read must survive: the release only subtracts what the deleted
	// folders held.
	_, err := f.folders.Delete(f.ctx, f.acct.ID, false, "Archive")
	require.NoError(t, err)

	f.appendTo("INBOX", 2000)

	usage := f.usage()
	require.Equal(t, uint32(1), usage.MessagesCount)
	require.Equal(t, uint64(2000), usage.StorageBytes)
}
