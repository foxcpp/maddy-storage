package delivery

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/stretchr/testify/require"
)

// deliverOnce runs one complete delivery of the test message to a single
// recipient, so later deliveries to that account meet its limit.
func deliverOnce(t *testing.T, c *Container, ctx context.Context, name string) {
	t.Helper()

	d, err := c.StartDelivery(ctx, "FILL_DELIVERY")
	require.NoError(t, err)
	require.NoError(t, d.AddRcpt(ctx, name, RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))
	require.NoError(t, d.Commit(ctx))
	require.NoError(t, d.Close(ctx))
}

// deliveredTo reports how many messages the account's INBOX holds.
func deliveredTo(t *testing.T, c *Container, ctx context.Context, name string) uint32 {
	t.Helper()

	acct, err := c.acct.GetByName(ctx, name)
	require.NoError(t, err)

	info, err := c.msg.FetchFolderInfo(ctx, acct.ID, folder.FolderINBOX, messageusecase.InfoOpts{CountMsgs: true})
	require.NoError(t, err)
	return info.Msgs
}

func TestDeliveryReportsQuotaExceededPerRecipient(t *testing.T) {
	ctx := context.Background()

	c, _, _ := initTestContainerCfg(t, messageusecase.Config{
		DefaultQuotas: quota.EffectiveQuota{MaxMessagesCount: 1},
	})

	_, err := c.acct.Create(ctx, "first")
	require.NoError(t, err)
	_, err = c.acct.Create(ctx, "second")
	require.NoError(t, err)

	// The second account is already at its single allowed message.
	deliverOnce(t, c, ctx, "second")
	require.EqualValues(t, 1, deliveredTo(t, c, ctx, "second"))

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err)

	require.NoError(t, d.AddRcpt(ctx, "first", RcptOpts{}))
	require.NoError(t, d.AddRcpt(ctx, "second", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))

	err = d.Commit(ctx)
	require.ErrorIs(t, err, ErrQuotaExceeded)
	require.NotErrorIs(t, err, ErrMessageTooLarge, "a full account is retryable, not permanent")
	require.ErrorContains(t, err, "second", "the error must name the recipient that failed")

	// The first recipient keeps the message; the second is unchanged.
	require.EqualValues(t, 1, deliveredTo(t, c, ctx, "first"))
	require.EqualValues(t, 1, deliveredTo(t, c, ctx, "second"))
}

func TestDeliveryToFullAccountStoresNothing(t *testing.T) {
	ctx := context.Background()

	c, _, _ := initTestContainerCfg(t, messageusecase.Config{
		DefaultQuotas: quota.EffectiveQuota{MaxMessagesCount: 1},
	})

	_, err := c.acct.Create(ctx, "full")
	require.NoError(t, err)
	deliverOnce(t, c, ctx, "full")

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err)
	require.NoError(t, d.AddRcpt(ctx, "full", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))

	require.ErrorIs(t, d.Commit(ctx), ErrQuotaExceeded)
	require.EqualValues(t, 1, deliveredTo(t, c, ctx, "full"), "the rejected delivery must not be stored")

	// Nothing new was stored, so Close may drop the prepared parts.
	require.NoError(t, d.Close(ctx))
}

func TestDeliveryCloseKeepsStoredMessageParts(t *testing.T) {
	ctx := context.Background()

	c, _, _ := initTestContainerCfg(t, messageusecase.Config{
		DefaultQuotas: quota.EffectiveQuota{MaxMessagesCount: 1},
	})

	_, err := c.acct.Create(ctx, "stored")
	require.NoError(t, err)
	_, err = c.acct.Create(ctx, "rejected")
	require.NoError(t, err)

	deliverOnce(t, c, ctx, "rejected")

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err)
	require.NoError(t, d.AddRcpt(ctx, "stored", RcptOpts{}))
	require.NoError(t, d.AddRcpt(ctx, "rejected", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))

	require.ErrorIs(t, d.Commit(ctx), ErrQuotaExceeded)
	require.NoError(t, d.Close(ctx))

	// Close must not remove the parts the stored message references.
	stored, err := c.acct.GetByName(ctx, "stored")
	require.NoError(t, err)

	info, err := c.msg.FetchFolderInfo(ctx, stored.ID, folder.FolderINBOX,
		messageusecase.InfoOpts{ReturnMaxUID: true})
	require.NoError(t, err)

	msgs, err := c.msg.Fetch(ctx, stored.ID, info.Folder.ID,
		folder.Range{Values: []uint32{info.MaxUID}}, folder.ModSeq(0), false, message.PartialMsgFull)
	require.NoError(t, err)
	require.Len(t, msgs, 1)

	var buf bytes.Buffer
	require.NoError(t, c.msg.WritePart(ctx, &msgs[0].Msg, msgs[0].Msg.Parts[0].Path, &buf,
		messageusecase.WriteOptions{Specifier: messageusecase.PartDefault}))
	require.Contains(t, buf.String(), "body4444", "the stored message must stay readable after Close")
}

func TestDeliveryReportsMessageTooLarge(t *testing.T) {
	ctx := context.Background()

	c, _, _ := initTestContainerCfg(t, messageusecase.Config{
		DefaultQuotas: quota.EffectiveQuota{MaxMessageSize: 50},
	})

	_, err := c.acct.Create(ctx, "small")
	require.NoError(t, err)

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err)
	require.NoError(t, d.AddRcpt(ctx, "small", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))

	err = d.Commit(ctx)
	require.ErrorIs(t, err, ErrMessageTooLarge)
	require.NotErrorIs(t, err, ErrQuotaExceeded, "an oversize message is permanent, not retryable")

	require.EqualValues(t, 0, deliveredTo(t, c, ctx, "small"))
}
