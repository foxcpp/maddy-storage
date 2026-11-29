package messageusecase

import (
	"context"
	"strings"
	"testing"
	"time"

	"uuid"

	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// createTestMessage stores text in the account's INBOX, so that the flag
// use case can be addressed with the returned folder, UID and seqnum.
func createTestMessage(t *testing.T, uc *Usecase, blobs *storememory.Store, ctx context.Context, acctID uuid.UUID, text string, flags []string) *CreateData {
	t.Helper()

	crlfText := strings.ReplaceAll(text, "\n", "\r\n")
	created, err := uc.CreateMessage(ctx, acctID, "INBOX",
		time.Now().In(time.UTC), flags, int64(len(crlfText)), strings.NewReader(crlfText))
	require.NoError(t, err)

	return created
}

// flagsOf reads the message back through the repository, so that assertions
// observe stored state instead of the value that was written.
func flagsOf(t *testing.T, uc *Usecase, ctx context.Context, acctID uuid.UUID, created *CreateData) []string {
	t.Helper()

	msgs, err := uc.repos.Message().GetByIDs(ctx, 0, message.PartialMsgFlags, created.Msg.ID)
	require.NoError(t, err)
	require.Len(t, msgs, 1)

	return msgs[0].Flags
}

// rangeOf addresses the created message by UID. At must be set for the
// repository to join sequence numbers, which the tests need for Rejected.Seq.
func rangeOf(t *testing.T, uc *Usecase, ctx context.Context, created *CreateData) folder.Range {
	t.Helper()

	at, err := uc.repos.Folder().CurrentModSeq(ctx, created.Folder.ID)
	require.NoError(t, err)

	return folder.Range{Values: []uint32{created.Entry.IMAPUID}, At: &at}
}

func TestFlags_ZeroGuardRejectsExisting(t *testing.T) {
	uc, blobs, acct := initMessageTestUsecase(t)
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	created := createTestMessage(t, &uc, blobs, ctx, acct.ID, `From: a@b
Subject: s

body
`, nil)

	guard := folder.ModSeq(0)
	res, err := uc.AddFlags(ctx, acct.ID, created.Folder.ID, rangeOf(t, &uc, ctx, created), []string{"$testFlag"}, &guard, true)
	require.NoError(t, err)

	require.Empty(t, res.Updated)
	require.Len(t, res.Rejected, 1)
	require.Equal(t, created.Entry.IMAPUID, res.Rejected[0].UID)
	require.Equal(t, uint32(1), res.Rejected[0].Seq)
	require.Empty(t, flagsOf(t, &uc, ctx, acct.ID, created), "flags must be untouched")
}

func TestFlags_NilGuardAppliesChange(t *testing.T) {
	uc, blobs, acct := initMessageTestUsecase(t)
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	created := createTestMessage(t, &uc, blobs, ctx, acct.ID, `From: a@b
Subject: s

body
`, nil)

	res, err := uc.AddFlags(ctx, acct.ID, created.Folder.ID, rangeOf(t, &uc, ctx, created), []string{"$added"}, nil, true)
	require.NoError(t, err)

	require.Len(t, res.Updated, 1)
	require.Empty(t, res.Rejected)
	require.Equal(t, created.Entry.IMAPUID, res.Updated[0].UID)
	require.ElementsMatch(t, []string{"$added"}, flagsOf(t, &uc, ctx, acct.ID, created))
}
