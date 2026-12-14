package body

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	stores3 "github.com/foxcpp/maddy-storage/internal/domain/blob/store/s3"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/metadata"
	"github.com/foxcpp/maddy-storage/internal/pkg/blobtest/s3mock"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// gcEnv is the database and blob store the reclamation tests drive through
// BlobGC directly.
type gcEnv struct {
	ctx       context.Context
	sqlDB     *sql.DB
	blobs     *storememory.Store
	container repos.Container
}

func newGCEnv(t *testing.T) *gcEnv {
	t.Helper()

	db, container := testrepos.New(t)
	var sqlDB *sql.DB
	switch db := db.(type) {
	case sqlite.DB:
		sqlDB = db.SQL()
	case postgres.DB:
		sqlDB = db.SQL()
	default:
		t.Fatalf("unexpected db type %T", db)
	}
	return &gcEnv{
		ctx:       contextlib.WithLogger(context.Background(), zaptest.NewLogger(t)),
		sqlDB:     sqlDB,
		blobs:     storememory.New(),
		container: container,
	}
}

// writeStoreBlob publishes body under id.
func writeStoreBlob(t *testing.T, store *storememory.Store, id, body string) {
	t.Helper()

	w, err := store.Create(context.Background(), id)
	require.NoError(t, err)
	_, err = io.WriteString(w, body)
	require.NoError(t, err)
	require.NoError(t, w.Close())
}

// storeMessageWithBlob persists a message whose only part references id, so the
// reference counter for id exists.
func (e *gcEnv) storeMessageWithBlob(t *testing.T, id string) uuid.UUID {
	t.Helper()

	m, err := message.New(&message.NewMsg{
		ID:     uuid.NewV7(),
		ModSeq: 1,
		Content: &message.ContentData{
			Envelope: &message.ContentEnvelope{Subject: "t"},
		},
		Parts: []message.NewPart{{
			ID:         uuid.NewV7(),
			Order:      0,
			Path:       message.Path{1},
			Content:    &message.ContentPartData{Type: "application/octet-stream", ContentSize: 15},
			ExternalID: id,
		}},
	}, metadata.New())
	require.NoError(t, err)
	require.NoError(t, e.container.Message().Create(e.ctx, *m))
	return m.ID
}

// claimableBlob publishes a file and drops its only reference, which leaves the
// counter row at zero copies, so a claim may remove it.
func (e *gcEnv) claimableBlob(t *testing.T, id string) {
	t.Helper()

	writeStoreBlob(t, e.blobs, id, "content")
	msgID := e.storeMessageWithBlob(t, id)
	deleted, err := e.container.Message().DeleteUnreferencedByIDs(e.ctx, msgID)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{msgID}, deleted)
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

// unlinkProbeStore delegates to a memory store but replaces Delete.
type unlinkProbeStore struct {
	*storememory.Store
	unlink func(context.Context, string) error
}

func (s unlinkProbeStore) Delete(ctx context.Context, id string) error { return s.unlink(ctx, id) }

// recordingGCBlobLocker records the names BlobGC locks, so a test can assert the
// lock covers the unlink.
type recordingGCBlobLocker struct {
	inner    *lockmemory.Locker
	acquired []string
	released []string
}

func (l *recordingGCBlobLocker) Lock(ctx context.Context, name string) (func() error, error) {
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

// TestBlobGCDeletesOnlyAfterClaim pins the ownership decision: a name without a
// claim row is never touched, however it reached the caller.
func TestBlobGCDeletesOnlyAfterClaim(t *testing.T) {
	env := newGCEnv(t)
	writeStoreBlob(t, env.blobs, "unclaimed", "content")

	gc := NewBlobGC(env.blobs, lockmemory.New(), env.container)
	require.NoError(t, gc.DeleteUnreferencedBlobs(env.ctx, []string{"unclaimed"}))

	require.NotEmpty(t, readStoreBlob(t, env.blobs, "unclaimed"),
		"a blob without a claim row must be left in the store")
}

// orphanFeedRepo forces OrphanExternalIDs to return a fixed candidate list, so a
// test can drive the claim path for a blob the query would not select. It counts
// the calls it served, so a test can assert the sweep really asked it.
type orphanFeedRepo struct {
	repos.Container
	ids   []string
	calls int32
}

func (r *orphanFeedRepo) Message() message.Repo {
	return orphanFeedMessageRepo{Repo: r.Container.Message(), ids: r.ids, calls: &r.calls}
}

// orphanFeedMessageRepo forwards message.Repo, replacing the orphan selection.
type orphanFeedMessageRepo struct {
	message.Repo
	ids   []string
	calls *int32
}

func (r orphanFeedMessageRepo) OrphanExternalIDs(context.Context, time.Time, int) ([]string, error) {
	atomic.AddInt32(r.calls, 1)
	return r.ids, nil
}

// TestBlobGCReclaimSkipsLiveBlob pins the claim guard: the sweep is handed a
// candidate that still has a live reference, and the conditional claim refuses
// it, so the file survives.
func TestBlobGCReclaimSkipsLiveBlob(t *testing.T) {
	env := newGCEnv(t)
	const id = "live-blob"
	writeStoreBlob(t, env.blobs, id, "content")
	env.storeMessageWithBlob(t, id)

	feed := &orphanFeedRepo{Container: env.container, ids: []string{id}}
	gc := NewBlobGC(env.blobs, lockmemory.New(), feed)
	require.NoError(t, gc.ReclaimOrphanBlobs(env.ctx, 0))

	require.Equal(t, int32(1), atomic.LoadInt32(&feed.calls),
		"the sweep must have selected the forced candidate, not the SQL query")
	require.NotEmpty(t, readStoreBlob(t, env.blobs, id),
		"a referenced blob must survive the sweep")
}

// TestBlobGCUnlinkFailureRegistersOrphan pins the recovery path: a failed unlink
// leaves a tombstone so a later sweep can retry it.
func TestBlobGCUnlinkFailureRegistersOrphan(t *testing.T) {
	env := newGCEnv(t)
	const id = "unlink-fails"
	env.claimableBlob(t, id)

	gc := NewBlobGC(failDeleteStore{Store: env.blobs, failID: id}, lockmemory.New(), env.container)
	require.Error(t, gc.DeleteUnreferencedBlobs(env.ctx, []string{id}))

	orphans, err := env.container.Message().OrphanExternalIDs(env.ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{id}, orphans)
}

func TestMessage_CleanDanglingMessagesAttemptsEveryClaimedBlob(t *testing.T) {
	env := newGCEnv(t)

	// Both blobs are claimable, so both ids are claimed in the same call.
	env.claimableBlob(t, "msg-one-part")
	env.claimableBlob(t, "msg-two-part")

	gc := NewBlobGC(failDeleteStore{Store: env.blobs, failID: "msg-one-part"}, lockmemory.New(), env.container)
	err := gc.DeleteUnreferencedBlobs(env.ctx, []string{"msg-one-part", "msg-two-part"})
	require.Error(t, err, "a failed unlink must be reported")

	// The counter rows are gone by now, so a skipped id has no row left to ever
	// find it again. Every claimed file must therefore be attempted regardless of
	// earlier failures.
	_, openErr := env.blobs.Open(env.ctx, "msg-two-part")
	require.ErrorIs(t, openErr, blob.ErrNotFound, "the other claimed blob must still be removed")
}

func TestMessage_CleanupUnlinkFailureRestoresTombstone(t *testing.T) {
	env := newGCEnv(t)
	const id = "failed-unlink"
	env.claimableBlob(t, id)

	gc := NewBlobGC(failDeleteStore{Store: env.blobs, failID: id}, lockmemory.New(), env.container)
	require.Error(t, gc.DeleteUnreferencedBlobs(env.ctx, []string{id}))

	orphans, err := env.container.Message().OrphanExternalIDs(env.ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{id}, orphans, "failed unlink must remain reclaimable")

	gc = NewBlobGC(env.blobs, lockmemory.New(), env.container)
	require.NoError(t, gc.ReclaimOrphanBlobs(env.ctx, 0))
	_, err = env.blobs.Open(env.ctx, id)
	require.ErrorIs(t, err, blob.ErrNotFound)
}

type counterRow struct {
	copies       int64
	pendingSince sql.NullInt64
}

// counterRows returns the external-id counter state keyed by external id.
func (e *gcEnv) counterRows(t *testing.T) map[string]counterRow {
	t.Helper()

	rows, err := e.sqlDB.QueryContext(e.ctx, `SELECT external_id, copies, pending_since FROM messages_external_id_counters`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()

	out := make(map[string]counterRow)
	for rows.Next() {
		var id string
		var row counterRow
		require.NoError(t, rows.Scan(&id, &row.copies, &row.pendingSince))
		out[id] = row
	}
	require.NoError(t, rows.Err())
	return out
}

// externalPartRefs returns every external blob id referenced by a stored part.
func (e *gcEnv) externalPartRefs(t *testing.T) []string {
	t.Helper()

	rows, err := e.sqlDB.QueryContext(e.ctx, `SELECT external_blob_id FROM message_parts WHERE external_blob_id IS NOT NULL`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()

	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

// storedMessageCount returns the number of committed messages.
func (e *gcEnv) storedMessageCount(t *testing.T) int {
	t.Helper()

	var n int
	err := e.sqlDB.QueryRowContext(e.ctx, `SELECT COUNT(*) FROM messages`).Scan(&n)
	require.NoError(t, err)
	return n
}

// TestRegisterPossibleOrphanPreservesReferences checks that possible-orphan
// registration inserts a zero row for a new hash key, leaves a referenced key
// alone, and lets a retry adopt a mock-S3 object committed before its response
// was lost.
func TestRegisterPossibleOrphanPreservesReferences(t *testing.T) {
	t.Run("new key inserts zero row", func(t *testing.T) {
		env := newGCEnv(t)
		gc := NewBlobGC(env.blobs, lockmemory.New(), env.container)

		const id = "dedup/new-orphan"
		require.NoError(t, gc.RegisterPossibleOrphan(env.ctx, id))

		rows := env.counterRows(t)
		row, ok := rows[id]
		require.True(t, ok, "a new possible orphan must get a counter row")
		require.Zero(t, row.copies)
		require.True(t, row.pendingSince.Valid, "the zero row must carry a grace-period stamp")
	})

	t.Run("existing positive count is unchanged", func(t *testing.T) {
		env := newGCEnv(t)
		gc := NewBlobGC(env.blobs, lockmemory.New(), env.container)

		const id = "dedup/referenced"
		env.storeMessageWithBlob(t, id)
		before := env.counterRows(t)[id]
		require.Equal(t, int64(1), before.copies)

		require.NoError(t, gc.RegisterPossibleOrphan(env.ctx, id))

		after := env.counterRows(t)[id]
		require.Equal(t, before.copies, after.copies)
		require.Equal(t, before.pendingSince, after.pendingSince)
		orphans, err := env.container.Message().OrphanExternalIDs(env.ctx, time.Now().Add(time.Hour), 10)
		require.NoError(t, err)
		require.NotContains(t, orphans, id)
	})

	t.Run("adoption after mock s3 response loss", func(t *testing.T) {
		env := newGCEnv(t)
		cfg := s3mock.New(t)
		rawStore, err := stores3.New(cfg)
		require.NoError(t, err)
		blobs := &unknownS3Store{Store: rawStore}
		blobs.failOnce.Store(true)
		temp := storememory.New()
		dedupCfg := dedup.DefaultConfig(true)
		svc, err := dedup.New(dedupCfg, blobs, temp)
		require.NoError(t, err)
		locks := lockmemory.New()
		gc := NewBlobGC(blobs, locks, env.container)
		stager := NewStager(Config{Deduplicate: dedupCfg}, blobs, temp, locks, mustCodec(t), svc, gc)

		raw := multipartRawWithAttachment(strings.Repeat("s3-orphan-", 2000))
		prepared, err := stager.PrepareMessage(env.ctx, uuid.NewV7(), time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
		require.Nil(t, prepared)
		require.ErrorIs(t, err, blob.ErrPublicationUnknown)

		// No reference was committed; the hash key is registered as a zero row.
		require.Equal(t, 0, env.storedMessageCount(t))
		require.Empty(t, env.externalPartRefs(t))
		orphans, err := env.container.Message().OrphanExternalIDs(env.ctx, time.Now().Add(time.Hour), 10)
		require.NoError(t, err)
		require.Len(t, orphans, 1)
		id := orphans[0]
		require.True(t, strings.HasPrefix(id, dedup.NamePrefix))
		row := env.counterRows(t)[id]
		require.Zero(t, row.copies)
		require.True(t, row.pendingSince.Valid)

		committed := readS3Blob(t, rawStore, id)

		// The same-content retry adopts the committed object without overwrite.
		prepared, err = stager.PrepareMessage(env.ctx, uuid.NewV7(), time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
		require.NoError(t, err)
		t.Cleanup(func() { _ = prepared.Close() })
		part := partAtPath(t, prepared.Message, message.Path{2})
		require.Equal(t, id, part.ExternalID)
		require.True(t, part.Deduped)
		require.False(t, part.Created, "the retry must adopt rather than publish")
		require.Equal(t, committed, readS3Blob(t, rawStore, id))

		msg, err := message.New(prepared.Message, metadata.New())
		require.NoError(t, err)
		require.NoError(t, env.container.Message().Create(env.ctx, *msg))
		require.Equal(t, []string{id}, env.externalPartRefs(t))
		require.Equal(t, int64(1), env.counterRows(t)[id].copies)

		orphans, err = env.container.Message().OrphanExternalIDs(env.ctx, time.Now().Add(time.Hour), 10)
		require.NoError(t, err)
		require.Empty(t, orphans, "the adopted blob must no longer be reclaimable")
	})
}

// unknownS3Store wraps an S3 store and, on its first successful publish close,
// reports an unknown outcome after the underlying object was committed.
type unknownS3Store struct {
	blob.Store
	failOnce atomic.Bool
}

func (s *unknownS3Store) Create(ctx context.Context, path string) (blob.Writer, error) {
	w, err := s.Store.Create(ctx, path)
	if err != nil {
		return nil, err
	}
	return &unknownS3Writer{Writer: w, store: s}, nil
}

type unknownS3Writer struct {
	blob.Writer
	store *unknownS3Store
}

func (w *unknownS3Writer) Close() error {
	if err := w.Writer.Close(); err != nil {
		return err
	}
	if w.store.failOnce.CompareAndSwap(true, false) {
		return fmt.Errorf("simulated response loss: %w", blob.ErrPublicationUnknown)
	}
	return nil
}

// readS3Blob reads the committed bytes under id directly from the S3 store.
func readS3Blob(t *testing.T, store blob.Store, id string) []byte {
	t.Helper()

	rc, err := store.Open(context.Background(), id)
	require.NoError(t, err)
	defer func() { require.NoError(t, rc.Close()) }()
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	return data
}

func TestMessage_CleanupCanceledUnlinkRestoresTombstone(t *testing.T) {
	env := newGCEnv(t)
	ctx, cancel := context.WithCancel(env.ctx)
	defer cancel()

	const id = "canceled-unlink"
	env.claimableBlob(t, id)

	locks := &recordingGCBlobLocker{inner: lockmemory.New()}
	gc := NewBlobGC(unlinkProbeStore{Store: env.blobs, unlink: func(context.Context, string) error {
		cancel()
		return context.Canceled
	}}, locks, env.container)

	require.ErrorIs(t, gc.DeleteUnreferencedBlobs(ctx, []string{id}), context.Canceled)
	require.Equal(t, []string{id}, locks.acquired)
	require.Equal(t, locks.acquired, locks.released)

	orphans, err := env.container.Message().OrphanExternalIDs(context.WithoutCancel(ctx), time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.Equal(t, []string{id}, orphans)
}
