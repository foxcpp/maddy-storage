package body

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/metadata"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// gcEnv is the database and blob store the reclamation tests drive through
// BlobGC directly.
type gcEnv struct {
	ctx       context.Context
	blobs     *storememory.Store
	container repos.Container
}

func newGCEnv(t *testing.T) *gcEnv {
	t.Helper()

	_, container := testrepos.New(t)
	return &gcEnv{
		ctx:       contextlib.WithLogger(context.Background(), zaptest.NewLogger(t)),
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
