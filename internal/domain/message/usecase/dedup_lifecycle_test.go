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
	"github.com/foxcpp/maddy-storage/internal/domain/locker"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	searchersqlite "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
	"uuid"
)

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
	uc, blobs, temp, acct, container, _ := initDedupTestUsecaseDB(t, cfg)
	return uc, blobs, temp, acct, container
}

func initDedupTestUsecaseDB(t *testing.T, cfg dedup.Config) (Usecase, *storememory.Store, *storememory.Store, *account.Account, repos.Container, sqlite.DB) {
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
		lockmemory.New(),
	)
	require.NoError(t, err)
	return uc, blobStore, tempStore, acct, container, db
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

type recordingBlobLocker struct {
	inner           *lockmemory.Locker
	blobs           *storememory.Store
	acquired        []string
	released        []string
	publishedOnLock [][]string
	failAt          int
}

func (l *recordingBlobLocker) Lock(ctx context.Context, name string) (func() error, error) {
	l.publishedOnLock = append(l.publishedOnLock, dedupStoreNames(l.blobs))
	if l.failAt > 0 && len(l.acquired)+1 == l.failAt {
		return nil, context.DeadlineExceeded
	}
	release, err := l.inner.Lock(ctx, name)
	if err != nil {
		return nil, err
	}
	l.acquired = append(l.acquired, name)
	return func() error {
		l.released = append(l.released, name)
		return release()
	}, nil
}

func multipartAttachments(bodies ...string) string {
	var b strings.Builder
	b.WriteString("From: a@example.com\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n")
	for _, body := range bodies {
		b.WriteString("--x\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment\r\n\r\n")
		b.WriteString(body)
		b.WriteString("\r\n")
	}
	b.WriteString("--x--\r\n")
	return b.String()
}

func TestDedup_MultipartLocksAcquireSortedBeforePublish(t *testing.T) {
	uc, blobs, temp, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	l := &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs}
	uc.blobLocker = l
	raw := multipartAttachments(strings.Repeat("a", 20000), strings.Repeat("b", 20000), strings.Repeat("c", 20000))
	_, err := createTestMessageRaw(t, uc, acct, raw)
	require.NoError(t, err)
	require.Len(t, l.acquired, 3)
	require.Equal(t, dedupStoreNames(blobs), l.acquired)
	for _, published := range l.publishedOnLock {
		require.Empty(t, published, "publication must wait until all locks are held")
	}
	require.Equal(t, []string{l.acquired[2], l.acquired[1], l.acquired[0]}, l.released)
	require.Empty(t, storeNames(temp))
}

func TestDedup_DuplicateMultipartNameAcquiresOneLock(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	l := &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs}
	uc.blobLocker = l
	body := strings.Repeat("x", 20000)
	_, err := createTestMessageRaw(t, uc, acct, multipartAttachments(body, body))
	require.NoError(t, err)
	require.Len(t, l.acquired, 1)
	require.Equal(t, dedupStoreNames(blobs), l.acquired)
	require.Equal(t, l.acquired, l.released)
}

func TestDedup_PreparedReleaseIsIdempotent(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	l := &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs}
	uc.blobLocker = l
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	raw := attachmentMessageRaw("a.txt", strings.Repeat("a", 20000))
	prepared, err := uc.PrepareMessage(ctx, acct.ID, time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	require.NoError(t, uc.RemoveDanglingParts(ctx, prepared))
	require.NoError(t, prepared.Release())
	require.Len(t, l.released, 1)
}

func TestDedup_LockTimeoutDiscardsStagesAndReleasesReverse(t *testing.T) {
	uc, blobs, temp, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	l := &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs, failAt: 3}
	uc.blobLocker = l
	raw := multipartAttachments(strings.Repeat("a", 20000), strings.Repeat("b", 20000), strings.Repeat("c", 20000))
	_, err := createTestMessageRaw(t, uc, acct, raw)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Len(t, l.acquired, 2)
	require.Equal(t, []string{l.acquired[1], l.acquired[0]}, l.released)
	require.Empty(t, storeNames(blobs))
	require.Empty(t, storeNames(temp))
}

var errPublishTest = errors.New("test publication failure")

type failingPublishService struct {
	dedup.Service
	count int
}

func (s *failingPublishService) Stage(ctx context.Context, id string, r io.Reader, eligible bool) (dedup.Staged, error) {
	stage, err := s.Service.Stage(ctx, id, r, eligible)
	if err != nil {
		return nil, err
	}
	s.count++
	return failingPublishStage{Staged: stage, fail: s.count == 2}, nil
}

type failingPublishStage struct {
	dedup.Staged
	fail bool
}

func (s failingPublishStage) Publish(ctx context.Context) (bool, error) {
	if s.fail {
		return false, errPublishTest
	}
	return s.Staged.Publish(ctx)
}

func TestDedup_PublishFailureCleansPublishedAndStagedParts(t *testing.T) {
	uc, blobs, temp, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	l := &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs}
	uc.blobLocker = l
	uc.dedup = &failingPublishService{Service: uc.dedup}
	raw := multipartAttachments(strings.Repeat("a", 20000), strings.Repeat("b", 20000))
	_, err := createTestMessageRaw(t, uc, acct, raw)
	require.ErrorIs(t, err, errPublishTest)
	require.Len(t, l.acquired, 2)
	require.Equal(t, []string{l.acquired[1], l.acquired[0]}, l.released)
	require.Empty(t, storeNames(temp))
	published := dedupStoreNames(blobs)
	require.Len(t, published, 1)
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, published, orphans)
}

func TestDedup_StagingPreservesNestedPartMetadata(t *testing.T) {
	body := strings.Repeat("line\r\n", 4000)
	for _, tc := range []struct{ name, raw string }{
		{"rfc822", paddedRFC822MessageRaw(20000, "x.bin", body)},
		{"multipart", paddedMultipartRootRaw(20000, "x.bin", body)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newDedupEnv(t)
			acct := env.newAccount("metadata")
			cfg := dedup.DefaultConfig(true)
			cfg.AttachmentsOnly = false
			staged := env.usecase(cfg)
			plain := env.usecase(dedup.Config{})
			want, err := createTestMessageRaw(t, plain, acct, tc.raw)
			require.NoError(t, err)
			got, err := createTestMessageRaw(t, staged, acct, tc.raw)
			require.NoError(t, err)
			require.Len(t, got.Parts, len(want.Parts))
			external := 0
			for i, part := range got.Parts {
				require.Equal(t, want.Parts[i].Path, part.Path)
				require.Equal(t, want.Parts[i].Content, part.Content)
				if part.ExternalBlobID != "" {
					external++
					require.True(t, part.Deduped)
					require.True(t, part.Created)
					require.True(t, strings.HasPrefix(part.ExternalBlobID, dedup.NamePrefix))
				}
			}
			require.Equal(t, 2, external)
		})
	}
}

// dedupStoreNames returns the sorted names of the objects under the dedup prefix.
func dedupStoreNames(store *storememory.Store) []string {
	names := make([]string, 0, len(store.Blobs))
	for name := range store.Blobs {
		if strings.HasPrefix(name, dedup.NamePrefix) {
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

	msg, err := message.New(newMsg.Message, nil)
	require.NoError(t, err)
	require.NoError(t, uc.repos.Message().Create(ctx, *msg))
	require.NoError(t, newMsg.Release())
	return msg
}

func failAfterPublication(t *testing.T, uc Usecase, acct *account.Account, raw string) {
	t.Helper()
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	result, err := uc.CreateMessage(ctx, acct.ID, "missing-folder", time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
	require.Error(t, err)
	require.Nil(t, result)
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
	require.True(t, strings.HasPrefix(firstPart.ExternalBlobID, dedup.NamePrefix),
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

	failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", body))

	// The attachment was published before folder lookup failed, so exactly one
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
	adoptedPart := externalNewPart(t, adopted.Message)
	require.Equal(t, publishedID, adoptedPart.ExternalID,
		"the later write must adopt the tombstoned blob")
	require.False(t, adoptedPart.Created,
		"the adopting write must not have published the blob")
	require.Equal(t, before, readBlob(t, blobs, publishedID))
	require.Equal(t, []string{publishedID}, dedupStoreNames(blobs))
	require.NoError(t, uc.RemoveDanglingParts(ctx, adopted))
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

	part := externalNewPart(t, first.Message)
	require.True(t, part.Created, "the write that published the blob must report it")
	require.True(t, part.Deduped, "an external part above the size threshold is deduplicated")
	require.Equal(t, []string{part.ExternalID}, dedupStoreNames(blobs))
	require.NoError(t, uc.RemoveDanglingParts(ctx, first))
}

// TestDedup_AdoptionCancelsTombstone pins the "Adoption cancels the tombstone"
// scenario end to end. A tombstone is created, a concrete writer adopts the
// content, and the sweep must then leave both the file and the row alone. It
// fails if the adoption does not raise copies back above zero.
func TestDedup_AdoptionCancelsTombstone(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	body := strings.Repeat("a", 20000)

	// Create a tombstone by failing after publication.
	failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", body))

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

// TestDedup_AdoptedBlobSurvivesFailureBeforeOwnerCommits verifies a second
// writer cannot adopt until the owner commits and releases its guard.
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
	publishedID := externalNewPart(t, prepared.Message).ExternalID

	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, orphans, "precondition: no counter row exists yet")

	raw := attachmentMessageRaw("a.txt", body)
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	failed, err := uc.PrepareMessage(waitCtx, acct.ID, time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, failed)

	orphans, err = uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Empty(t, orphans,
		"a blob this write did not create must not be tombstoned")

	// The sweep must not remove A's blob, which is still awaiting its part row.
	require.NoError(t, uc.ReclaimOrphanBlobs(ctx, 0))
	_, openErr := blobs.Open(ctx, publishedID)
	require.NoError(t, openErr, "the blob published by the earlier writer must survive")

	folder, err := uc.repos.Folder().GetByPath(ctx, acct.ID, "INBOX")
	require.NoError(t, err)
	_, err = uc.AddMessageToFolder(ctx, acct.ID, prepared.Message, folder)
	require.NoError(t, err)
	require.NoError(t, prepared.Release())
	adopted, err := uc.PrepareMessage(ctx, acct.ID, time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	require.False(t, externalNewPart(t, adopted.Message).Created)
	require.NoError(t, uc.RemoveDanglingParts(ctx, adopted))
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
	failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", body))

	published := dedupStoreNames(blobs)
	require.Len(t, published, 1)
	tombstoned := published[0]
	l := &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs}
	uc.blobLocker = l

	// Perform the claim, then fail the callback so the transaction rolls back.
	uc.repos = rollbackAfterClaim{Container: container}

	err := uc.ReclaimOrphanBlobs(ctx, 0)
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
	require.Equal(t, []string{tombstoned}, l.acquired)
	require.Equal(t, l.acquired, l.released)
}

type sweepProbeRepos struct {
	repos.Container
	claim func(context.Context, message.Repo, []string, time.Time) ([]string, error)
}

func (r sweepProbeRepos) Tx(ctx context.Context, opts *repos.TxOptions, f func(context.Context, repos.Repos) error) error {
	return r.Container.Tx(ctx, opts, func(ctx context.Context, tx repos.Repos) error {
		return f(ctx, sweepProbeTx{Repos: tx, claim: r.claim})
	})
}

type sweepProbeTx struct {
	repos.Repos
	claim func(context.Context, message.Repo, []string, time.Time) ([]string, error)
}

func (r sweepProbeTx) Message() message.Repo {
	return sweepProbeMessage{Repo: r.Repos.Message(), claim: r.claim}
}

type sweepProbeMessage struct {
	message.Repo
	claim func(context.Context, message.Repo, []string, time.Time) ([]string, error)
}

func (r sweepProbeMessage) ClaimExpiredOrphanExternalIDs(ctx context.Context, ids []string, cutoff time.Time) ([]string, error) {
	return r.claim(ctx, r.Repo, ids, cutoff)
}

type sweepProbeBlob struct {
	blob.Store
	delete func(context.Context, string) error
}

func (s sweepProbeBlob) Delete(ctx context.Context, id string) error { return s.delete(ctx, id) }

func TestDedup_SweepLocksCandidateThroughUnlink(t *testing.T) {
	uc, blobs, _, acct, container := initDedupTestUsecaseRepos(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", strings.Repeat("a", 20000)))
	id := dedupStoreNames(blobs)[0]
	l := &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs}
	uc.blobLocker = l
	claimHeld, deleteHeld := false, false
	uc.repos = sweepProbeRepos{Container: container, claim: func(ctx context.Context, r message.Repo, ids []string, cutoff time.Time) ([]string, error) {
		claimHeld = len(ids) == 1 && ids[0] == id && len(l.acquired) == 1 && l.acquired[0] == id && len(l.released) == 0
		return r.ClaimExpiredOrphanExternalIDs(ctx, ids, cutoff)
	}}
	uc.blobStore = sweepProbeBlob{Store: blobs, delete: func(ctx context.Context, name string) error {
		deleteHeld = name == id && len(l.acquired) == 1 && l.acquired[0] == id && len(l.released) == 0
		return blobs.Delete(ctx, name)
	}}
	require.NoError(t, uc.ReclaimOrphanBlobs(ctx, 0))
	require.True(t, claimHeld, "claim must hold the full-name lock")
	require.True(t, deleteHeld, "unlink must hold the full-name lock")
	require.Equal(t, []string{id}, l.released)
	_, err := blobs.Open(ctx, id)
	require.ErrorIs(t, err, blob.ErrNotFound)
}

func TestDedup_SweepSkipsUnclaimedCandidate(t *testing.T) {
	uc, blobs, _, acct, container := initDedupTestUsecaseRepos(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", strings.Repeat("a", 20000)))
	id := dedupStoreNames(blobs)[0]
	l := &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs}
	uc.blobLocker = l
	uc.repos = sweepProbeRepos{Container: container, claim: func(_ context.Context, _ message.Repo, _ []string, _ time.Time) ([]string, error) {
		return nil, nil
	}}
	require.NoError(t, uc.ReclaimOrphanBlobs(ctx, 0))
	require.NotEmpty(t, readBlob(t, blobs, id))
	require.Equal(t, []string{id}, l.acquired)
	require.Equal(t, l.acquired, l.released)
}

type beforeSweepLock struct {
	locker.Locker
	before func()
}

func (l beforeSweepLock) Lock(ctx context.Context, name string) (func() error, error) {
	l.before()
	return l.Locker.Lock(ctx, name)
}

func TestDedup_SweepRechecksCandidateAfterAdoption(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	body := strings.Repeat("a", 20000)
	failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", body))
	id := dedupStoreNames(blobs)[0]
	writer := uc
	adopted := false
	uc.blobLocker = beforeSweepLock{Locker: writer.blobLocker, before: func() {
		msg := createTestMessageWithAttachment(t, writer, acct, "a.txt", body)
		require.Equal(t, id, externalPart(t, msg).ExternalBlobID)
		adopted = true
	}}
	require.NoError(t, uc.ReclaimOrphanBlobs(ctx, 0))
	require.True(t, adopted, "candidate must be enumerated before adoption")
	require.NotEmpty(t, readBlob(t, blobs, id), "a committed reference must prevent unlink")
}

func TestDedup_SweepPreservesRefreshedTombstone(t *testing.T) {
	uc, blobs, _, acct, container, db := initDedupTestUsecaseDB(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	body := strings.Repeat("a", 20000)
	raw := attachmentMessageRaw("a.txt", body)
	failAfterPublication(t, uc, acct, raw)
	id := dedupStoreNames(blobs)[0]
	_, err := db.Exec(ctx, table.MessagesExternalIDCounters.UPDATE().
		SET(table.MessagesExternalIDCounters.PendingSince.SET(j.Int(time.Now().Add(-24*time.Hour).Unix()))).
		WHERE(table.MessagesExternalIDCounters.ExternalID.EQ(j.String(id))))
	require.NoError(t, err)
	old, err := container.Message().OrphanExternalIDs(ctx, time.Now().Add(-time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{id}, old, "initial tombstone must be expired")

	writer := uc
	transitioned := false
	uc.blobLocker = beforeSweepLock{Locker: writer.blobLocker, before: func() {
		msg := prepareDanglingMessage(t, writer, acct, raw)
		require.Equal(t, id, externalPart(t, msg).ExternalBlobID)
		deleted, err := container.Message().DeleteUnreferencedByIDs(ctx, msg.ID)
		require.NoError(t, err)
		require.Equal(t, []uuid.UUID{msg.ID}, deleted)
		old, err := container.Message().OrphanExternalIDs(ctx, time.Now().Add(-time.Hour), 10)
		require.NoError(t, err)
		require.Empty(t, old, "decrement trigger must refresh the grace period")
		fresh, err := container.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
		require.NoError(t, err)
		require.Equal(t, []string{id}, fresh, "refreshed tombstone must exist")
		transitioned = true
	}}
	require.NoError(t, uc.ReclaimOrphanBlobs(ctx, time.Hour))
	require.True(t, transitioned, "the expired candidate must have been selected")
	require.NotEmpty(t, readBlob(t, blobs, id), "a refreshed tombstone must not be unlinked")
	fresh, err := container.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{id}, fresh)
}

type beforeSweepSelection struct {
	repos.Container
	before func(context.Context, time.Time)
}

func (r beforeSweepSelection) Message() message.Repo {
	return beforeSweepSelectionMessage{Repo: r.Container.Message(), before: r.before}
}

type beforeSweepSelectionMessage struct {
	message.Repo
	before func(context.Context, time.Time)
}

func (r beforeSweepSelectionMessage) OrphanExternalIDs(ctx context.Context, cutoff time.Time, limit int) ([]string, error) {
	r.before(ctx, cutoff)
	return r.Repo.OrphanExternalIDs(ctx, cutoff, limit)
}

func TestDedup_SweepPositiveSubsecondGrace(t *testing.T) {
	uc, blobs, _, acct, container, db := initDedupTestUsecaseDB(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", strings.Repeat("a", 20000)))
	failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", strings.Repeat("b", 20000)))
	ids := dedupStoreNames(blobs)
	require.Len(t, ids, 2)
	uc.repos = beforeSweepSelection{Container: container, before: func(ctx context.Context, cutoff time.Time) {
		for i, id := range ids {
			// The second tombstone is in the cutoff second; it could have
			// been stamped after the actual cutoff despite comparing equal.
			stamp := cutoff.Unix() - 1 + int64(i)
			_, err := db.Exec(ctx, table.MessagesExternalIDCounters.UPDATE().
				SET(table.MessagesExternalIDCounters.PendingSince.SET(j.Int(stamp))).
				WHERE(table.MessagesExternalIDCounters.ExternalID.EQ(j.String(id))))
			require.NoError(t, err)
		}
	}}
	require.NoError(t, uc.ReclaimOrphanBlobs(ctx, 200*time.Millisecond))
	_, err := blobs.Open(ctx, ids[0])
	require.ErrorIs(t, err, blob.ErrNotFound, "the older tombstone must be reclaimed")
	require.NotEmpty(t, readBlob(t, blobs, ids[1]), "positive grace must protect the cutoff second")
}

func TestDedup_SweepReturnsUnlinkCancellation(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"canceled", context.Canceled},
		{"deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
			ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
			failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", strings.Repeat("a", 20000)))
			id := dedupStoreNames(blobs)[0]
			l := &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs}
			uc.blobLocker = l
			uc.blobStore = sweepProbeBlob{Store: blobs, delete: func(context.Context, string) error {
				return fmt.Errorf("interrupted unlink: %w", tc.err)
			}}
			require.ErrorIs(t, uc.ReclaimOrphanBlobs(ctx, 0), tc.err)
			require.Equal(t, []string{id}, l.acquired)
			require.Equal(t, l.acquired, l.released)
			require.NotEmpty(t, readBlob(t, blobs, id), "failed unlink may leave the file")
			orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
			require.NoError(t, err)
			require.Empty(t, orphans, "claim committed before failed unlink")
		})
	}
}

func TestDedup_SweepLockFailurePreservesTombstone(t *testing.T) {
	uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", strings.Repeat("a", 20000)))
	id := dedupStoreNames(blobs)[0]
	uc.blobLocker = &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs, failAt: 1}
	require.ErrorIs(t, uc.ReclaimOrphanBlobs(ctx, 0), context.DeadlineExceeded)
	require.NotEmpty(t, readBlob(t, blobs, id))
	orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{id}, orphans)
}

func TestDedup_SweepReleasesLockOnUnlinkErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"not found", blob.ErrNotFound},
		{"other error", errors.New("unlink failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uc, blobs, _, acct := initDedupTestUsecase(t, dedup.DefaultConfig(true))
			ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
			failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", strings.Repeat("a", 20000)))
			id := dedupStoreNames(blobs)[0]
			l := &recordingBlobLocker{inner: lockmemory.New(), blobs: blobs}
			uc.blobLocker = l
			uc.blobStore = sweepProbeBlob{Store: blobs, delete: func(context.Context, string) error { return tc.err }}
			require.NoError(t, uc.ReclaimOrphanBlobs(ctx, 0))
			require.Equal(t, []string{id}, l.acquired)
			require.Equal(t, l.acquired, l.released)
		})
	}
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
	failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", body))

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

	failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", body))

	published := dedupStoreNames(blobs)
	require.Len(t, published, 1)
	tombstoned := published[0]

	require.NoError(t, uc.ReclaimOrphanBlobs(ctx, 0))

	_, err := blobs.Open(ctx, tombstoned)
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

	failAfterPublication(t, uc, acct, attachmentMessageRaw("a.txt", body))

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
	deleted, err := uc.repos.Message().DeleteUnreferencedByIDs(ctx, second.ID)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{second.ID}, deleted)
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

// TestDedup_RFC822HeaderBlobReleasedOnNestedFailure verifies private stages are
// discarded when traversal fails below an RFC822 header.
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

// TestDedup_MultipartHeaderBlobReleasedOnSubpartFailure verifies that neither
// generated nor deduplicated header stages survive a traversal failure.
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
		// Above the dedup threshold; parse failure must discard its private stage.
		msg, err := createTestMessageRaw(t, uc, acct, deepMultipartRootRaw(20000, true))
		require.Error(t, err, "the deeply nested subparts must fail the store")
		require.Nil(t, msg)

		require.Empty(t, dedupStoreNames(blobs))

		orphans, err := uc.repos.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
		require.NoError(t, err)
		require.Empty(t, orphans)
	})
}
