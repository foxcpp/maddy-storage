package body

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// recordingBlobLocker records every lock the stager takes and releases, and the
// store contents at the moment each lock is taken. failAt makes the nth Lock
// call fail with context.DeadlineExceeded.
type recordingBlobLocker struct {
	inner           *lockmemory.Locker
	blobs           *storememory.Store
	acquired        []string
	released        []string
	publishedOnLock [][]string
	failAt          int

	mu sync.Mutex
}

func (l *recordingBlobLocker) Lock(ctx context.Context, name string) (func() error, error) {
	l.mu.Lock()
	l.publishedOnLock = append(l.publishedOnLock, dedupNames(l.blobs))
	fail := l.failAt > 0 && len(l.acquired)+1 == l.failAt
	l.mu.Unlock()

	if fail {
		return nil, context.DeadlineExceeded
	}

	release, err := l.inner.Lock(ctx, name)
	if err != nil {
		return nil, err
	}

	l.mu.Lock()
	l.acquired = append(l.acquired, name)
	l.mu.Unlock()

	return func() error {
		l.mu.Lock()
		l.released = append(l.released, name)
		l.mu.Unlock()

		return release()
	}, nil
}

// multipartAttachments builds a multipart/mixed message whose only parts are
// attachments, one per body.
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

// attachmentMessageRaw builds a message with one text part and one attachment.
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
		"Content-Disposition: attachment; filename=" + name + "\r\n" +
		"\r\n" +
		body + "\r\n" +
		"--xyz--\r\n"
}

func newDedupStager(t *testing.T, locks *recordingBlobLocker) (*Stager, *storememory.Store, *storememory.Store) {
	t.Helper()

	blobs := storememory.New()
	temp := storememory.New()
	codec, err := compress.New(compress.Config{})
	require.NoError(t, err)
	dedupCfg := dedup.DefaultConfig(true)
	svc, err := dedup.New(dedupCfg, blobs, temp)
	require.NoError(t, err)
	locks.blobs = blobs
	locks.inner = lockmemory.New()

	return NewStager(Config{Deduplicate: dedupCfg}, blobs, temp, locks, codec, svc, &recordingReleaser{}), blobs, temp
}

func TestStagerMultipartLocksAcquireSortedBeforePublish(t *testing.T) {
	l := &recordingBlobLocker{}
	stager, blobs, temp := newDedupStager(t, l)
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	raw := multipartAttachments(strings.Repeat("a", 20000), strings.Repeat("b", 20000), strings.Repeat("c", 20000))
	prepared, err := stager.PrepareMessage(ctx, uuid.NewV7(), time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	require.NoError(t, prepared.Close())

	require.Len(t, l.acquired, 3)
	require.Equal(t, dedupNames(blobs), l.acquired)
	for _, published := range l.publishedOnLock {
		require.Empty(t, published, "publication must wait until all locks are held")
	}
	require.Equal(t, []string{l.acquired[2], l.acquired[1], l.acquired[0]}, l.released)
	require.Empty(t, storeNames(temp))
}

func TestStagerDuplicateMultipartNameAcquiresOneLock(t *testing.T) {
	l := &recordingBlobLocker{}
	stager, blobs, _ := newDedupStager(t, l)
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	body := strings.Repeat("x", 20000)
	raw := multipartAttachments(body, body)
	prepared, err := stager.PrepareMessage(ctx, uuid.NewV7(), time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	require.NoError(t, prepared.Close())

	require.Len(t, l.acquired, 1)
	require.Equal(t, dedupNames(blobs), l.acquired)
	require.Equal(t, l.acquired, l.released)
}

func TestStagerPreparedReleaseIsIdempotent(t *testing.T) {
	l := &recordingBlobLocker{}
	stager, _, _ := newDedupStager(t, l)
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	raw := attachmentMessageRaw("a.txt", strings.Repeat("a", 20000))
	prepared, err := stager.PrepareMessage(ctx, uuid.NewV7(), time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	require.NoError(t, stager.RemoveDanglingParts(ctx, prepared))
	require.NoError(t, prepared.Close())
	require.Len(t, l.released, 1)
}

func TestStagerLockTimeoutDiscardsStagesAndReleasesReverse(t *testing.T) {
	l := &recordingBlobLocker{failAt: 3}
	stager, blobs, temp := newDedupStager(t, l)
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	raw := multipartAttachments(strings.Repeat("a", 20000), strings.Repeat("b", 20000), strings.Repeat("c", 20000))
	_, err := stager.PrepareMessage(ctx, uuid.NewV7(), time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
	require.ErrorIs(t, err, context.DeadlineExceeded)

	require.Len(t, l.acquired, 2)
	require.Equal(t, []string{l.acquired[1], l.acquired[0]}, l.released)
	require.Empty(t, storeNames(blobs))
	require.Empty(t, storeNames(temp))
}
