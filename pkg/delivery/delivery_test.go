package delivery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	searchersqlcommon "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
)

var testMessageNoCT = utils.CRLF(`From: User4 <user4@domain.org>
Date: Sat, 24 Mar 2007 23:00:00 +0200
Subject: s4444

body4444
`)

func initTestContainer(t *testing.T) (*Container, *storememory.Store) {
	blobStore := storememory.New()
	db, repos := testrepos.Sqlite(t)

	acctUC := accountusecase.NewAccount(
		accountusecase.Cfg{},
		repos,
		accountusecase.StubAuth{},
	)

	searcher := searchersqlcommon.New(db, searchersqlcommon.Cfg{})

	msgUC, err := messageusecase.New(
		messageusecase.Config{},
		repos,
		searcher,
		blobStore, blobStore,
		lockmemory.New(),
	)
	if err != nil {
		t.Fatalf("create message use case: %v", err)
	}

	foldUC := folderusecase.New(
		repos, searcher,
	)

	c := NewContainer(
		Config{},
		zaptest.NewLogger(t),
		acctUC,
		foldUC,
		msgUC,
	)

	return c, blobStore
}

var errTestUnlock = errors.New("test lock release failed")

type failingReleaseLocker struct {
	inner    *lockmemory.Locker
	released []string
}

func (l *failingReleaseLocker) Lock(ctx context.Context, name string) (func() error, error) {
	release, err := l.inner.Lock(ctx, name)
	if err != nil {
		return nil, err
	}
	return func() error {
		l.released = append(l.released, name)
		return errors.Join(release(), errTestUnlock)
	}, nil
}

func TestDelivery_ReleaseFailureAfterCommit(t *testing.T) {
	ctx := context.Background()
	blobs, temp := storememory.New(), storememory.New()
	locks := &failingReleaseLocker{inner: lockmemory.New()}
	db, repos := testrepos.Sqlite(t)
	searcher := searchersqlcommon.New(db, searchersqlcommon.Cfg{})
	accounts := accountusecase.NewAccount(accountusecase.Cfg{}, repos, accountusecase.StubAuth{})
	msg, err := messageusecase.New(messageusecase.Config{Deduplicate: dedup.DefaultConfig(true)}, repos, searcher, blobs, temp, locks)
	require.NoError(t, err)
	core, logs := observer.New(zap.ErrorLevel)
	c := NewContainer(Config{}, zap.New(core), accounts, folderusecase.New(repos, searcher), msg)
	acct, err := accounts.Create(ctx, "recipient")
	require.NoError(t, err)
	d, err := c.StartDelivery(ctx, "release-failure")
	require.NoError(t, err)
	require.NoError(t, d.AddRcpt(ctx, "recipient", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))
	raw := "Content-Type: multipart/mixed; boundary=x\r\n\r\n" +
		"--x\r\nContent-Disposition: attachment\r\n\r\n" + strings.Repeat("a", 20000) + "\r\n" +
		"--x\r\nContent-Disposition: attachment\r\n\r\n" + strings.Repeat("b", 20000) + "\r\n--x--\r\n"
	require.NoError(t, d.PrepareBody(ctx, int64(len(raw)), strings.NewReader(raw)))
	messageID := d.msg.Message.ID
	commitErr := d.Commit(ctx)
	info, err := c.msg.FetchFolderInfo(ctx, acct.ID, folder.FolderINBOX, messageusecase.InfoOpts{ReturnMaxUID: true, CountMsgs: true})
	require.NoError(t, err)
	require.EqualValues(t, 1, info.Msgs, "the message was already durably delivered")
	fetched, err := c.msg.Fetch(ctx, acct.ID, info.Folder.ID, folder.Range{Values: []uint32{info.MaxUID}}, 0, false, message.PartialMsgFull)
	require.NoError(t, err)
	require.Len(t, fetched, 1)
	require.Equal(t, messageID, fetched[0].Msg.ID)
	require.Len(t, locks.released, 2, "all acquired locks must be released")
	require.NoError(t, commitErr, "a release failure after commit must not cause a retry")
	require.NoError(t, d.Close(ctx))
	entries := logs.FilterMessage("failed to release blob locks after commit").All()
	require.Len(t, entries, 1)
	require.Contains(t, fmt.Sprint(entries[0].ContextMap()["error"]), errTestUnlock.Error())
	require.Equal(t, messageID.String(), entries[0].ContextMap()["message_id"])
	require.Equal(t, "release-failure", entries[0].ContextMap()["delivery_id"])

	aborted, err := c.StartDelivery(ctx, "abort-release-failure")
	require.NoError(t, err)
	require.NoError(t, aborted.AddRcpt(ctx, "recipient", RcptOpts{}))
	require.NoError(t, aborted.PrepareBody(ctx, int64(len(raw)), strings.NewReader(raw)))
	require.ErrorIs(t, aborted.Close(ctx), errTestUnlock, "abort cleanup must still report release failure")
	require.Len(t, locks.released, 4, "abort must attempt every release")
	require.NoError(t, aborted.Close(ctx))
}

func TestDelivery_PreparedGuardSurvivesPartialCommit(t *testing.T) {
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	blobs, temp := storememory.New(), storememory.New()
	locks := lockmemory.New()
	db, repos := testrepos.Sqlite(t)
	searcher := searchersqlcommon.New(db, searchersqlcommon.Cfg{})
	accounts := accountusecase.NewAccount(accountusecase.Cfg{}, repos, accountusecase.StubAuth{})
	msg, err := messageusecase.New(messageusecase.Config{Deduplicate: dedup.DefaultConfig(true)}, repos, searcher, blobs, temp, locks)
	require.NoError(t, err)
	c := NewContainer(Config{}, zaptest.NewLogger(t), accounts, folderusecase.New(repos, searcher), msg)
	first, err := accounts.Create(ctx, "first")
	require.NoError(t, err)
	_, err = accounts.Create(ctx, "second")
	require.NoError(t, err)
	d, err := c.StartDelivery(ctx, "partial")
	require.NoError(t, err)
	require.NoError(t, d.AddRcpt(ctx, "first", RcptOpts{}))
	require.NoError(t, d.AddRcpt(ctx, "second", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))

	raw := "Content-Type: multipart/mixed; boundary=x\r\n\r\n" +
		"--x\r\nContent-Type: text/plain\r\n\r\n" + strings.Repeat("u", 20000) + "\r\n" +
		"--x\r\nContent-Disposition: attachment\r\n\r\n" + strings.Repeat("d", 20000) + "\r\n--x--\r\n"
	require.NoError(t, d.PrepareBody(ctx, int64(len(raw)), strings.NewReader(raw)))
	var uniqueID, sharedID string
	for _, part := range d.msg.Message.Parts {
		if part.ExternalID != "" && part.Deduped {
			sharedID = part.ExternalID
		} else if part.ExternalID != "" {
			uniqueID = part.ExternalID
		}
	}
	require.NotEmpty(t, uniqueID)
	require.NotEmpty(t, sharedID)
	wait, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	_, err = locks.Lock(wait, sharedID)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	d.rcpts[1].folder = &folder.Folder{ID: uuid.NewV7()}
	require.Error(t, d.Commit(ctx))
	require.NoError(t, d.Close(ctx))
	info, err := c.msg.FetchFolderInfo(ctx, first.ID, folder.FolderINBOX, messageusecase.InfoOpts{ReturnMaxUID: true})
	require.NoError(t, err)
	fetched, err := c.msg.Fetch(ctx, first.ID, info.Folder.ID, folder.Range{Values: []uint32{info.MaxUID}}, 0, false, message.PartialMsgFull)
	require.NoError(t, err)
	require.Len(t, fetched, 1)
	var contents string
	for _, part := range fetched[0].Msg.Parts {
		if part.ExternalBlobID == "" {
			continue
		}
		var data bytes.Buffer
		require.NoError(t, c.msg.WritePart(ctx, &fetched[0].Msg, part.Path, &data, messageusecase.WriteOptions{Specifier: messageusecase.PartMIME | messageusecase.PartBody}))
		contents += data.String()
	}
	require.Contains(t, contents, strings.Repeat("u", 20000))
	require.Contains(t, contents, strings.Repeat("d", 20000))
	for _, id := range []string{uniqueID, sharedID} {
		r, err := blobs.Open(ctx, id)
		require.NoError(t, err)
		require.NoError(t, r.Close())
	}
	release, err := locks.Lock(ctx, sharedID)
	require.NoError(t, err)
	require.NoError(t, release())

	aborted, err := c.StartDelivery(ctx, "aborted")
	require.NoError(t, err)
	require.NoError(t, aborted.AddRcpt(ctx, "first", RcptOpts{}))
	require.NoError(t, aborted.PrepareBody(ctx, int64(len(raw)), strings.NewReader(raw)))
	var abortedUnique string
	for _, part := range aborted.msg.Message.Parts {
		if part.ExternalID != "" && !part.Deduped {
			abortedUnique = part.ExternalID
		}
	}
	require.NotEmpty(t, abortedUnique)
	require.NoError(t, aborted.Close(ctx))
	_, err = blobs.Open(ctx, abortedUnique)
	require.Error(t, err)
	reader, err := blobs.Open(ctx, sharedID)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	release, err = locks.Lock(ctx, sharedID)
	require.NoError(t, err)
	require.NoError(t, release())
}

func TestDelivery_PrepareAfterCloseRejected(t *testing.T) {
	ctx := context.Background()
	c, _ := initTestContainer(t)
	_, err := c.acct.Create(ctx, "closed")
	require.NoError(t, err)
	d, err := c.StartDelivery(ctx, "closed")
	require.NoError(t, err)
	require.NoError(t, d.AddRcpt(ctx, "closed", RcptOpts{}))
	require.NoError(t, d.Close(ctx))
	require.Error(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))
}

func TestDeliverySimple(t *testing.T) {
	ctx := context.Background()

	c, _ := initTestContainer(t)

	acct1, err := c.acct.Create(ctx, "test_account1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.folder.Create(ctx, acct1.ID, "Spam", folder.RoleJunk, false)
	if err != nil {
		t.Fatal(err)
	}

	acct2, err := c.acct.Create(ctx, "test_account2")
	if err != nil {
		t.Fatal(err)
	}

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err, "StartDelivery failed")

	d.SetFlags([]string{"custom_flag"})
	require.NoError(t, d.AddRcpt(ctx, "test_account1", RcptOpts{}))
	require.NoError(t, d.AddRcpt(ctx, "test_account2", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))
	require.NoError(t, d.Commit(ctx))

	require.NoError(t, d.Close(ctx), "Close after Commit must not fail")

	for _, acct := range []*account.Account{acct1, acct2} {
		foldData, err := c.msg.FetchFolderInfo(ctx, acct.ID, folder.FolderINBOX, messageusecase.InfoOpts{
			ReturnMaxUID: true,
			CountMsgs:    true,
		})
		require.NoError(t, err)
		require.EqualValues(t, foldData.Msgs, 1)

		msg, err := c.msg.Fetch(ctx, acct.ID, foldData.Folder.ID, folder.Range{
			Values: []uint32{foldData.MaxUID},
		}, folder.ModSeq(0), false, message.PartialMsgFull)
		assert.NoError(t, err)
		assert.NotNil(t, msg)
		require.Len(t, msg, 1)

		assert.Equal(t, msg[0].Msg.Flags, []string{"custom_flag"})
		assert.Equal(t, msg[0].Msg.Meta["delivery_id"], "DELIVERY_ID")

		var buf bytes.Buffer
		require.NoError(t, c.msg.WritePart(
			ctx, &msg[0].Msg, msg[0].Msg.Parts[0].Path,
			&buf, messageusecase.WriteOptions{
				Specifier: messageusecase.PartDefault,
			},
		))
		assert.Equal(t, buf.String(), testMessageNoCT)
	}
}

func TestDeliveryRole(t *testing.T) {
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	c, _ := initTestContainer(t)

	acct1, err := c.acct.Create(ctx, "test_account1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.folder.Create(ctx, acct1.ID, "Spam", folder.RoleJunk, false)
	if err != nil {
		t.Fatal(err)
	}

	acct2, err := c.acct.Create(ctx, "test_account2")
	if err != nil {
		t.Fatal(err)
	}

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err, "StartDelivery failed")

	d.SetFlags([]string{"custom_flag"})
	require.NoError(t, d.AddRcpt(ctx, "test_account1", RcptOpts{}))
	require.NoError(t, d.AddRcpt(ctx, "test_account2", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleJunk, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))
	require.NoError(t, d.Commit(ctx))

	assert.NoError(t, d.Close(ctx), "Close after Commit must not fail")

	checkMsg := func(acct *account.Account, foldData *messageusecase.FolderInfo) {
		msg, err := c.msg.Fetch(ctx, acct.ID, foldData.Folder.ID, folder.Range{
			Values: []uint32{foldData.MaxUID},
		}, folder.ModSeq(0), false, message.PartialMsgFull)
		require.NoError(t, err)
		assert.NotNil(t, msg)
		assert.Len(t, msg, 1)

		assert.Equal(t, msg[0].Msg.Flags, []string{"custom_flag"})
		assert.Equal(t, msg[0].Msg.Meta["delivery_id"], "DELIVERY_ID")

		var buf bytes.Buffer
		require.NoError(t, c.msg.WritePart(
			ctx, &msg[0].Msg, msg[0].Msg.Parts[0].Path,
			&buf, messageusecase.WriteOptions{
				Specifier: messageusecase.PartDefault,
			},
		))
		assert.Equal(t, buf.String(), testMessageNoCT)
	}

	fold1Data, err := c.msg.FetchFolderInfo(ctx, acct1.ID, "Spam", messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, fold1Data.Msgs, 1)
	checkMsg(acct1, &fold1Data)

	// No RoleJunk folder available, fallback to Inbox.
	fold2Data, err := c.msg.FetchFolderInfo(ctx, acct2.ID, folder.FolderINBOX, messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, fold2Data.Msgs, 1)
	checkMsg(acct2, &fold2Data)
}

func TestDeliveryRcptOverride(t *testing.T) {
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	c, _ := initTestContainer(t)

	acct1, err := c.acct.Create(ctx, "test_account1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.folder.Create(ctx, acct1.ID, "Spam", folder.RoleJunk, false)
	if err != nil {
		t.Fatal(err)
	}

	acct2, err := c.acct.Create(ctx, "test_account2")
	if err != nil {
		t.Fatal(err)
	}

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err, "StartDelivery failed")

	d.SetFlags([]string{"custom_flag"})
	require.NoError(t, d.AddRcpt(ctx, "test_account1", RcptOpts{}))
	require.NoError(t, d.AddRcpt(ctx, "test_account2", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleJunk, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))
	require.NoError(t, d.Commit(ctx))

	assert.NoError(t, d.Close(ctx), "Close after Commit must not fail")

	checkMsg := func(acct *account.Account, foldData *messageusecase.FolderInfo) {
		msg, err := c.msg.Fetch(ctx, acct.ID, foldData.Folder.ID, folder.Range{
			Values: []uint32{foldData.MaxUID},
		}, folder.ModSeq(0), false, message.PartialMsgFull)
		require.NoError(t, err)
		assert.NotNil(t, msg)
		assert.Len(t, msg, 1)

		assert.Equal(t, msg[0].Msg.Flags, []string{"custom_flag"})
		assert.Equal(t, msg[0].Msg.Meta["delivery_id"], "DELIVERY_ID")

		var buf bytes.Buffer
		require.NoError(t, c.msg.WritePart(
			ctx, &msg[0].Msg, msg[0].Msg.Parts[0].Path,
			&buf, messageusecase.WriteOptions{
				Specifier: messageusecase.PartDefault,
			},
		))
		assert.Equal(t, buf.String(), testMessageNoCT)
	}

	fold1Data, err := c.msg.FetchFolderInfo(ctx, acct1.ID, "Spam", messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, fold1Data.Msgs, 1)
	checkMsg(acct1, &fold1Data)

	// No RoleJunk folder available, fallback to Inbox.
	fold2Data, err := c.msg.FetchFolderInfo(ctx, acct2.ID, folder.FolderINBOX, messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, fold2Data.Msgs, 1)
	checkMsg(acct2, &fold2Data)
}

func TestDeliveryAdditionalPremable(t *testing.T) {
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	c, _ := initTestContainer(t)

	acct1, err := c.acct.Create(ctx, "test_account1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.folder.Create(ctx, acct1.ID, "Spam", folder.RoleJunk, false)
	if err != nil {
		t.Fatal(err)
	}

	acct2, err := c.acct.Create(ctx, "test_account2")
	if err != nil {
		t.Fatal(err)
	}

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err, "StartDelivery failed")

	d.SetFlags([]string{"custom_flag"})
	require.NoError(t, d.AddRcpt(ctx, "test_account1", RcptOpts{
		AdditionalPremable: []byte("X-Delivered-To: test_account1\r\n"),
	}))
	require.NoError(t, d.AddRcpt(ctx, "test_account2", RcptOpts{
		AdditionalPremable: []byte("X-Delivered-To: test_account2\r\n"),
	}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleJunk, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))
	require.NoError(t, d.Commit(ctx))

	checkMsg := func(acct *account.Account, foldData *messageusecase.FolderInfo) {
		t.Helper()

		msg, err := c.msg.Fetch(ctx, acct.ID, foldData.Folder.ID, folder.Range{
			Values: []uint32{foldData.MaxUID},
		}, folder.ModSeq(0), false, message.PartialMsgFull)
		require.NoError(t, err)
		assert.NotNil(t, msg)
		assert.Len(t, msg, 1)

		assert.Equal(t, msg[0].Msg.Flags, []string{"custom_flag"})
		assert.Equal(t, msg[0].Msg.Meta["delivery_id"], "DELIVERY_ID")

		var buf bytes.Buffer
		require.NoError(t, c.msg.WritePart(
			ctx, &msg[0].Msg, msg[0].Msg.Parts[0].Path,
			&buf, messageusecase.WriteOptions{
				Specifier: messageusecase.PartDefault,
			},
		))
		assert.Equal(t, buf.String(), "X-Delivered-To: "+acct.Name+"\r\n"+testMessageNoCT)
	}

	fold1Data, err := c.msg.FetchFolderInfo(ctx, acct1.ID, "Spam", messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, fold1Data.Msgs, 1)
	checkMsg(acct1, &fold1Data)

	// No RoleJunk folder available, fallback to Inbox.
	fold2Data, err := c.msg.FetchFolderInfo(ctx, acct2.ID, folder.FolderINBOX, messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, fold2Data.Msgs, 1)
	checkMsg(acct2, &fold2Data)
}
