package messageusecase

import (
	"context"
	"errors"
	"io"
	"testing"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	searchersqlite "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	"github.com/foxcpp/maddy-storage/internal/domain/metadata"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// initDeleteTestUsecase is initMessageTestUsecase plus the repositories, which
// the cleanup paths write test state through.
func initDeleteTestUsecase(t *testing.T) (Usecase, *storememory.Store, repos.Repos, *account.Account) {
	t.Helper()

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	blobStore := storememory.New()
	db, repoContainer := testrepos.Sqlite(t)

	acctUC := accountusecase.NewAccount(
		accountusecase.Cfg{},
		repoContainer,
		accountusecase.StubAuth{},
	)
	acct, err := acctUC.Create(ctx, "test_account")
	require.NoError(t, err)

	uc, err := New(
		Config{},
		repoContainer,
		searchersqlite.New(db, searchersqlite.Cfg{}),
		blobStore, blobStore,
		lockmemory.New(),
	)
	require.NoError(t, err)

	return uc, blobStore, repoContainer, acct
}

// storeDanglingMessage persists a message with one external part but no folder
// entry, so CleanDanglingMessages picks it up.
func storeDanglingMessage(t *testing.T, ctx context.Context, r repos.Repos, blobs *storememory.Store, extID string) uuid.UUID {
	t.Helper()

	w, err := blobs.Create(ctx, extID)
	require.NoError(t, err)
	_, err = io.WriteString(w, "attachment body")
	require.NoError(t, err)
	require.NoError(t, w.Close())

	m, err := message.New(&message.NewMsg{
		ID:     uuid.NewV7(),
		ModSeq: 1,
		Flags:  nil,
		Content: &message.ContentData{
			Envelope: &message.ContentEnvelope{Subject: "t"},
		},
		Parts: []message.NewPart{{
			ID:         uuid.NewV7(),
			Order:      0,
			Path:       message.Path{1},
			Content:    &message.ContentPartData{Type: "application/octet-stream", ContentSize: 15},
			ExternalID: extID,
		}},
	}, metadata.New())
	require.NoError(t, err)

	require.NoError(t, r.Message().Create(ctx, *m))
	return m.ID
}

func TestMessage_CleanDanglingMessagesClaimsBlobAfterDelete(t *testing.T) {
	uc, blobs, r, _ := initDeleteTestUsecase(t)
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	const extID = "acct_msg_part"
	storeDanglingMessage(t, ctx, r, blobs, extID)
	require.NotZero(t, blobs.Len())

	require.NoError(t, uc.CleanDanglingMessages(ctx))

	// The claim only sees a zero counter once the part rows are gone, so this
	// fails if the claim runs before the deletion.
	_, err := blobs.Open(ctx, extID)
	require.ErrorIs(t, err, blob.ErrNotFound, "blob of the cleaned-up message must be released")
}

// failDeleteStore delegates to a memory store but refuses to delete one id.
type failDeleteStore struct {
	*storememory.Store
	failID string
}

func (s failDeleteStore) Delete(ctx context.Context, path string) error {
	if path == s.failID {
		return errors.New("simulated unlink failure")
	}
	return s.Store.Delete(ctx, path)
}

func TestMessage_CleanDanglingMessagesAttemptsEveryClaimedBlob(t *testing.T) {
	uc, blobs, r, _ := initDeleteTestUsecase(t)
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	// Both messages are dangling, so both ids are claimed in the same call.
	storeDanglingMessage(t, ctx, r, blobs, "msg-one-part")
	storeDanglingMessage(t, ctx, r, blobs, "msg-two-part")

	uc.blobStore = failDeleteStore{Store: blobs, failID: "msg-one-part"}

	err := uc.CleanDanglingMessages(ctx)
	require.Error(t, err, "a failed unlink must be reported")

	// The counter rows are gone by now, so a skipped id has no row left to ever
	// find it again. Every claimed file must therefore be attempted regardless of
	// earlier failures.
	_, openErr := blobs.Open(ctx, "msg-two-part")
	require.ErrorIs(t, openErr, blob.ErrNotFound, "the other claimed blob must still be removed")
}
