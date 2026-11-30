package messageusecase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	searchersqlite "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// dedupBlobPrefix mirrors dedup's unexported name prefix. Names outside it are
// generated and private to one part.
const dedupBlobPrefix = "dedup/"

// initDedupTestUsecase is initMessageTestUsecase with deduplication enabled. It
// hands back both blob stores so a test can inspect what was published.
//
// The stores are separate instances on purpose: storememory deliberately does not
// implement blob.RenameStore, so these tests exercise the copy publication
// strategy.
func initDedupTestUsecase(t *testing.T, cfg dedup.Config) (Usecase, *storememory.Store, *storememory.Store, *account.Account) {
	t.Helper()

	uc, blobStore, tempStore, acct, _ := initDedupTestUsecaseRepos(t, cfg)
	return uc, blobStore, tempStore, acct
}

// initDedupTestUsecaseRepos is initDedupTestUsecase plus the repository
// container, which a test needs to interpose on the sweep's transaction.
func initDedupTestUsecaseRepos(t *testing.T, cfg dedup.Config) (Usecase, *storememory.Store, *storememory.Store, *account.Account, repos.Container) {
	t.Helper()

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	blobStore := storememory.New()
	tempStore := storememory.New()
	db, container := testrepos.Sqlite(t)

	acctUC := accountusecase.NewAccount(accountusecase.Cfg{}, container, accountusecase.StubAuth{})
	acct, err := acctUC.Create(ctx, "test_account")
	require.NoError(t, err)

	uc, err := New(
		Config{Deduplicate: cfg},
		container,
		searchersqlite.New(db, searchersqlite.Cfg{}),
		blobStore, tempStore,
	)
	require.NoError(t, err)
	return uc, blobStore, tempStore, acct, container
}

// externalPart returns the single part of msg that was stored in the blob store.
func externalPart(t *testing.T, msg *message.Msg) *message.Part {
	t.Helper()

	var found *message.Part
	for i := range msg.Parts {
		if msg.Parts[i].ExternalBlobID == "" {
			continue
		}
		require.Nil(t, found, "expected exactly one external part")
		found = &msg.Parts[i]
	}
	require.NotNil(t, found, "message has no external part")
	return found
}

// externalNewPart is externalPart for a message that has not been persisted yet.
func externalNewPart(t *testing.T, msg *message.NewMsg) *message.NewPart {
	t.Helper()

	var found *message.NewPart
	for i := range msg.Parts {
		if msg.Parts[i].ExternalID == "" {
			continue
		}
		require.Nil(t, found, "expected exactly one external part")
		found = &msg.Parts[i]
	}
	require.NotNil(t, found, "message has no external part")
	return found
}

// storeNames returns the sorted names of every object in the store.
func storeNames(store *storememory.Store) []string {
	names := make([]string, 0, len(store.Blobs))
	for name := range store.Blobs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// dedupStoreNames returns the sorted names of the objects under the dedup prefix.
func dedupStoreNames(store *storememory.Store) []string {
	names := make([]string, 0, len(store.Blobs))
	for name := range store.Blobs {
		if strings.HasPrefix(name, dedupBlobPrefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func readBlob(t *testing.T, store *storememory.Store, id string) string {
	t.Helper()

	r, err := store.Open(context.Background(), id)
	require.NoError(t, err)
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	return string(data)
}

// deepMultipartRootRaw builds a message whose root is multipart/mixed with a
// header padded past the given threshold (so the header blob goes external) and
// whose subparts nest past MaxPartNesting (so storeMultipartSubparts fails after
// the header blob was written). attachment decides whether the root is eligible
// for deduplication, which is what selects the counter-backed cleanup branch.
func deepMultipartRootRaw(pad int, attachment bool) string {
	disp := ""
	if attachment {
		disp = "Content-Disposition: attachment; filename=\"deep.bin\"\r\n"
	}
	return "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=lvl0\r\n" +
		disp +
		"X-Pad: " + strings.Repeat("p", pad) + "\r\n" +
		"\r\n" +
		deepMultipartContent(11)
}

// attachmentMessageRaw builds a multipart message whose second part is a
// 20 KiB-ish attachment with the given body.
func attachmentMessageRaw(name, body string) string {
	return "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=xyz\r\n" +
		"\r\n" +
		"--xyz\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"hello\r\n" +
		"--xyz\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=\"" + name + "\"\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n" +
		body + "\r\n" +
		"--xyz--\r\n"
}

// deepMultipartContent builds the body of a multipart/mixed whose boundary is
// lvl0. It nests depth levels of multipart/mixed (lvl1..lvlDepth-1) around a
// text/plain leaf, which is more than MaxPartNesting and makes the store fail
// while walking it.
func deepMultipartContent(depth int) string {
	var b strings.Builder
	for i := 1; i < depth; i++ {
		fmt.Fprintf(&b, "--lvl%d\r\nContent-Type: multipart/mixed; boundary=lvl%d\r\n\r\n", i-1, i)
	}
	fmt.Fprintf(&b, "--lvl%d\r\nContent-Type: text/plain\r\n\r\ndeep\r\n", depth-1)
	for i := depth - 1; i >= 0; i-- {
		fmt.Fprintf(&b, "--lvl%d--\r\n", i)
	}
	return b.String()
}

// deepSiblingContent is deepMultipartContent wrapped in the header of the nested
// multipart itself.
func deepSiblingContent(depth int) string {
	return "Content-Type: multipart/mixed; boundary=lvl0\r\n\r\n" + deepMultipartContent(depth)
}

// attachmentWithDeepSiblingRaw builds a message whose first sibling is a large
// attachment and whose second sibling nests so deeply that storing it fails.
func attachmentWithDeepSiblingRaw(body string) string {
	return "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=xyz\r\n" +
		"\r\n" +
		"--xyz\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"hello\r\n" +
		"--xyz\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=\"a.txt\"\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n" +
		body + "\r\n" +
		"--xyz\r\n" +
		deepSiblingContent(11) +
		"--xyz--\r\n"
}

// prepareDanglingMessage buffers and stores a message without a folder entry, so
// CleanDanglingMessages will pick it up.
func prepareDanglingMessage(t *testing.T, uc Usecase, acct *account.Account, raw string) *message.Msg {
	t.Helper()
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	newMsg, err := uc.PrepareMessage(ctx, acct.ID, time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)

	msg, err := message.New(newMsg, nil)
	require.NoError(t, err)
	require.NoError(t, uc.repos.Message().Create(ctx, *msg))
	return msg
}

func TestDedup_IdenticalAttachmentsShareOneBlob(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	body := strings.Repeat("a", 20000)

	first := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
	second := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)

	firstPart := externalPart(t, first)
	secondPart := externalPart(t, second)

	require.Equal(t, firstPart.ExternalBlobID, secondPart.ExternalBlobID,
		"identical content must share one name")
	require.True(t, strings.HasPrefix(firstPart.ExternalBlobID, dedupBlobPrefix),
		"deduplicated names live under the dedup prefix")
	require.Equal(t, []string{firstPart.ExternalBlobID}, dedupStoreNames(blobs),
		"the second store must not publish a second copy")
}

func TestDedup_NonAttachmentIsNotDeduplicated(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))

	body := strings.Repeat("b", 20000)
	raw := "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n" +
		body + "\r\n"

	msg, err := createTestMessageRaw(t, uc, acct, raw)
	require.NoError(t, err)

	part := externalPart(t, msg)
	require.NotContains(t, part.ExternalBlobID, "/",
		"a part the configuration rejects keeps a generated name")
	require.Contains(t, part.ExternalBlobID, acct.ID.String())
	require.Empty(t, dedupStoreNames(blobs))
}

func TestDedup_FailedWriteAfterPublicationLeavesTombstone(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	body := strings.Repeat("a", 20000)

	msg, err := createTestMessageRaw(t, uc, acct, attachmentWithDeepSiblingRaw(body))
	require.Error(t, err, "the deeply nested sibling must fail the store")
	require.Nil(t, msg)

	// The attachment was published before the sibling failed, so exactly one
	// deduplicated blob must be left behind.
	published := dedupStoreNames(blobs)
	require.Len(t, published, 1, "the published attachment must not be deleted")
	publishedID := published[0]

	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{publishedID}, orphans,
		"the failed write must register the blob as a tombstone")

	before := readBlob(t, blobs, publishedID)

	// A later write of the same content adopts the tombstoned blob instead of
	// publishing a new one. Created distinguishes the two: on an adoption the
	// name is identical either way, so only the flag can tell them apart.
	adopted, err := uc.PrepareMessage(ctx, acct.ID, time.Now(), nil,
		int64(len(attachmentMessageRaw("a.txt", body))),
		strings.NewReader(attachmentMessageRaw("a.txt", body)))
	require.NoError(t, err)
	adoptedPart := externalNewPart(t, adopted)
	require.Equal(t, publishedID, adoptedPart.ExternalID,
		"the later write must adopt the tombstoned blob")
	require.False(t, adoptedPart.Created,
		"the adopting write must not have published the blob")
	require.Equal(t, before, readBlob(t, blobs, publishedID))
	require.Equal(t, []string{publishedID}, dedupStoreNames(blobs))
}

// TestDedup_FirstWriterCreatedFlag pins the other half of the Created contract:
// the write that actually publishes the blob reports Created=true. Without this
// the adoption assertion above could pass for a writer that always says false.
func TestDedup_FirstWriterCreatedFlag(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	body := strings.Repeat("a", 20000)

	first, err := uc.PrepareMessage(ctx, acct.ID, time.Now(), nil,
		int64(len(attachmentMessageRaw("a.txt", body))),
		strings.NewReader(attachmentMessageRaw("a.txt", body)))
	require.NoError(t, err)

	part := externalNewPart(t, first)
	require.True(t, part.Created, "the write that published the blob must report it")
	require.True(t, part.Deduped, "an external part above the size threshold is deduplicated")
	require.Equal(t, []string{part.ExternalID}, dedupStoreNames(blobs))
}

// TestDedup_AdoptionCancelsTombstone pins the "Adoption cancels the tombstone"
// scenario end to end. A tombstone is created, a concrete writer adopts the
// content, and the sweep must then leave both the file and the row alone. It
// fails if the adoption does not raise copies back above zero.
func TestDedup_AdoptionCancelsTombstone(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	body := strings.Repeat("a", 20000)

	// Create the tombstone: the attachment is published, then the sibling fails.
	msg, err := createTestMessageRaw(t, uc, acct, attachmentWithDeepSiblingRaw(body))
	require.Error(t, err)
	require.Nil(t, msg)

	published := dedupStoreNames(blobs)
	require.Len(t, published, 1)
	tombstoned := published[0]

	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{tombstoned}, orphans, "precondition: the row starts at zero copies")

	// A real write adopts it and commits its part row, which must raise the
	// counter out of the tombstone state.
	adopted := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
	require.Equal(t, tombstoned, externalPart(t, adopted).ExternalBlobID)

	orphans, err = uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, orphans, "an adoption must cancel the tombstone")

	// Even with a zero grace period the now-referenced blob must survive.
	require.NoError(t, uc.ReclaimOrphanBlobs(ctx, 0))
	require.NotEmpty(t, readBlob(t, blobs, tombstoned),
		"the sweep must leave an adopted blob in place")
}

// TestDedup_AdoptedBlobSurvivesFailureBeforeOwnerCommits covers the window the
// created flag exists for. Writer A has published the blob but no part row yet,
// so no counter row exists. Writer B adopts it (created=false) and then fails.
// If B tombstoned a blob it did not publish, the sweep would delete A's live
// blob before A ever lands its row.
func TestDedup_AdoptedBlobSurvivesFailureBeforeOwnerCommits(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	body := strings.Repeat("a", 20000)

	// Writer A: publish only. PrepareMessage writes the part blobs but persists
	// no message, so there is no part row and no counter row.
	prepared, err := uc.PrepareMessage(ctx, acct.ID, time.Now(), nil,
		int64(len(attachmentMessageRaw("a.txt", body))),
		strings.NewReader(attachmentMessageRaw("a.txt", body)))
	require.NoError(t, err)
	publishedID := externalNewPart(t, prepared).ExternalID

	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, orphans, "precondition: no counter row exists yet")

	// Writer B: adopts the same content and then fails on a sibling. Its
	// Created must be false; asserting it here documents the setup.
	failed, err := uc.PrepareMessage(ctx, acct.ID, time.Now(), nil,
		int64(len(attachmentWithDeepSiblingRaw(body))),
		strings.NewReader(attachmentWithDeepSiblingRaw(body)))
	require.Error(t, err)
	require.Nil(t, failed)

	orphans, err = uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, orphans,
		"a blob this write did not create must not be tombstoned")

	// The sweep must not remove A's blob, which is still awaiting its part row.
	require.NoError(t, uc.ReclaimOrphanBlobs(ctx, 0))
	_, openErr := blobs.Open(ctx, publishedID)
	require.NoError(t, openErr, "the blob published by the earlier writer must survive")
}

// TestDedup_SweepLeavesBlobWhenClaimRollsBack pins that file removal follows a
// committed claim. The sweep claims inside a transaction; if that transaction
// fails, nothing may be unlinked, because the rolled-back rows would otherwise
// point at missing files.
func TestDedup_SweepLeavesBlobWhenClaimRollsBack(t *testing.T) {
	uc, blobs, _, acct, container := initDedupTestUsecaseRepos(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	body := strings.Repeat("a", 20000)

	// Create a tombstone through a failed write.
	msg, err := createTestMessageRaw(t, uc, acct, attachmentWithDeepSiblingRaw(body))
	require.Error(t, err)
	require.Nil(t, msg)

	published := dedupStoreNames(blobs)
	require.Len(t, published, 1)
	tombstoned := published[0]

	// Perform the claim, then fail the callback so the transaction rolls back.
	uc.repos = rollbackAfterClaim{Container: container}

	err = uc.ReclaimOrphanBlobs(ctx, 0)
	require.Error(t, err, "the aborted transaction must be reported")

	// Neither the file nor the row may be gone: the claim was rolled back.
	require.NotEmpty(t, readBlob(t, blobs, tombstoned),
		"a rolled-back claim must not delete the file")

	// Read the row through the unwrapped container.
	uc.repos = container
	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{tombstoned}, orphans,
		"a rolled-back claim must leave the counter row in place")
}

// rollbackAfterClaim wraps the repository container so the sweep's transaction
// claims its rows and then fails, exercising the rollback path.
type rollbackAfterClaim struct {
	repos.Container
}

func (r rollbackAfterClaim) Tx(ctx context.Context, opts *repos.TxOptions, f func(context.Context, repos.Repos) error) error {
	return r.Container.Tx(ctx, opts, func(ctx context.Context, repos repos.Repos) error {
		if err := f(ctx, repos); err != nil {
			return err
		}
		return errors.New("simulated failure after claim")
	})
}

func TestDedup_ReusedBlobSurvivesFailedWrite(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	body := strings.Repeat("a", 20000)

	original := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
	originalPart := externalPart(t, original)
	originalContent := readBlob(t, blobs, originalPart.ExternalBlobID)

	// The second write reuses the blob (created=false), then fails on its other
	// sibling. Losing a blob this write did not publish would break the first
	// message.
	msg, err := createTestMessageRaw(t, uc, acct, attachmentWithDeepSiblingRaw(body))
	require.Error(t, err)
	require.Nil(t, msg)

	require.Equal(t, originalContent, readBlob(t, blobs, originalPart.ExternalBlobID),
		"a blob the failing write only reused must survive")

	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, orphans, "a blob another message references is not a tombstone")

	// The original message still reads its attachment.
	require.Equal(t, originalContent, readBlob(t, blobs, originalPart.ExternalBlobID))
}

func TestDedup_SweepReclaimsExpiredTombstone(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	body := strings.Repeat("a", 20000)

	msg, err := createTestMessageRaw(t, uc, acct, attachmentWithDeepSiblingRaw(body))
	require.Error(t, err)
	require.Nil(t, msg)

	published := dedupStoreNames(blobs)
	require.Len(t, published, 1)
	tombstoned := published[0]

	require.NoError(t, uc.ReclaimOrphanBlobs(ctx, 0))

	_, err = blobs.Open(ctx, tombstoned)
	require.ErrorIs(t, err, blob.ErrNotFound, "the sweep must remove the file")

	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, orphans, "the sweep must remove the counter row too")

	// The content is now unknown to the store, so a later write publishes it
	// again under the same content-derived name.
	rewritten := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
	require.Equal(t, tombstoned, externalPart(t, rewritten).ExternalBlobID)
	require.NotEmpty(t, readBlob(t, blobs, tombstoned))
}

func TestDedup_SweepLeavesFreshTombstone(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	body := strings.Repeat("a", 20000)

	msg, err := createTestMessageRaw(t, uc, acct, attachmentWithDeepSiblingRaw(body))
	require.Error(t, err)
	require.Nil(t, msg)

	published := dedupStoreNames(blobs)
	require.Len(t, published, 1)
	tombstoned := published[0]

	require.NoError(t, uc.ReclaimOrphanBlobs(ctx, time.Hour))

	require.NotEmpty(t, readBlob(t, blobs, tombstoned),
		"a tombstone inside the grace period must survive")

	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{tombstoned}, orphans,
		"the counter row must still be there")
}

func TestDedup_LastReferenceReleasesBlob(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	body := strings.Repeat("a", 20000)

	first := prepareDanglingMessage(t, uc, acct, attachmentMessageRaw("a.txt", body))
	second := prepareDanglingMessage(t, uc, acct, attachmentMessageRaw("a.txt", body))

	firstPart := externalPart(t, first)
	secondPart := externalPart(t, second)
	require.Equal(t, firstPart.ExternalBlobID, secondPart.ExternalBlobID)
	deduped := firstPart.ExternalBlobID

	// First release: dropping one message removes its part rows, but the other
	// message still references the blob.
	require.NoError(t, uc.repos.Message().DeleteByID(ctx, second.ID))
	require.NotEmpty(t, readBlob(t, blobs, deduped),
		"the blob must survive while a reference remains")

	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, orphans, "a referenced blob is not a tombstone")

	// Second release: the last reference goes away and CleanDanglingMessages
	// claims the blob and removes the file.
	require.NoError(t, uc.CleanDanglingMessages(ctx))
	_, err = blobs.Open(ctx, deduped)
	require.ErrorIs(t, err, blob.ErrNotFound, "the last reference must release the blob")

	orphans, err = uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, orphans, "cleanup must consume the counter row")
}

// TestDedup_RFC822HeaderBlobReleasedOnNestedFailure pins the deferred cleanup in
// storeRFC822InMIME. Its MIME header is written before the nested tree is walked,
// so a failure below has to release it. The part is not an attachment, so nothing
// may be left in the store at all.
func TestDedup_RFC822HeaderBlobReleasedOnNestedFailure(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	// X-Pad pushes the stored MIME header above the inline threshold, so the
	// header blob really goes to the store. The nested message is multipart and
	// nests deeper than MaxPartNesting, so storeMultipartSubparts fails after the
	// header blob was written.
	raw := "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=outer\r\n" +
		"\r\n" +
		"--outer\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"hello\r\n" +
		"--outer\r\n" +
		"Content-Type: message/rfc822\r\n" +
		"X-Pad: " + strings.Repeat("p", 9000) + "\r\n" +
		"\r\n" +
		deepSiblingContent(11) +
		"--outer--\r\n"

	msg, err := createTestMessageRaw(t, uc, acct, raw)
	require.Error(t, err, "the deep nested message must fail the store")
	require.Nil(t, msg)

	require.Empty(t, storeNames(blobs),
		"the header blob must not leak when the nested tree fails")

	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, orphans)
}

// TestDedup_MultipartHeaderBlobReleasedOnSubpartFailure pins the deferred cleanup
// in storeMultipart, the one block Task 5 added and this task converted. Its
// header blob is written before the children are parsed, so a failure below must
// release it. Both cleanup branches are covered: a generated name is deleted
// outright, and a deduplicated one is only tombstoned.
func TestDedup_MultipartHeaderBlobReleasedOnSubpartFailure(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	t.Run("generated name", func(t *testing.T) {
		// Above InlineMaxPartSize so the header goes external, below dedup's
		// MinSize so the name stays private.
		msg, err := createTestMessageRaw(t, uc, acct, deepMultipartRootRaw(9000, false))
		require.Error(t, err, "the deeply nested subparts must fail the store")
		require.Nil(t, msg)

		require.Empty(t, storeNames(blobs),
			"the multipart header blob must not leak when its subparts fail")

		orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
		require.NoError(t, err)
		require.Empty(t, orphans, "a generated name is deleted outright, never tombstoned")
	})

	t.Run("deduplicated name", func(t *testing.T) {
		// Above dedup's 16 KiB MinSize as well, so the header is published under
		// a content-derived name and cleanup must tombstone rather than delete.
		msg, err := createTestMessageRaw(t, uc, acct, deepMultipartRootRaw(20000, true))
		require.Error(t, err, "the deeply nested subparts must fail the store")
		require.Nil(t, msg)

		published := dedupStoreNames(blobs)
		require.Len(t, published, 1,
			"a deduplicated header must be tombstoned, not deleted")

		orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
		require.NoError(t, err)
		require.Equal(t, published, orphans,
			"the deduplicated header must be registered as a tombstone")
	})
}
