package dedup_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	storefs "github.com/foxcpp/maddy-storage/internal/domain/blob/store/fs"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/stretchr/testify/require"
)

const (
	hashBLAKE2b = "blake2b"
	hashSHA256  = "sha256"
)

// env is one blob store pair plus the service built over it. Everything the
// contract tests need to observe the store without looking inside it lives here;
// blobRoot and tempRoot are only set for the filesystem pair, which has no
// Len() to consult.
type env struct {
	svc      dedup.Service
	blobs    blob.Store
	temp     blob.Store
	wantTemp bool // true when the fallback strategy is in use
	blobRoot string
	tempRoot string
}

// strategies is the shared table both publication strategies must pass. Every
// contract test runs once per entry, so a behaviour cannot be true of only one
// of them.
var strategies = []struct {
	name string
	make func(t *testing.T) env
}{
	{name: "rename", make: renameEnv},
	{name: "copy", make: copyEnv},
}

func forEachStrategy(t *testing.T, run func(t *testing.T, e env)) {
	t.Helper()
	for _, st := range strategies {
		t.Run(st.name, func(t *testing.T) {
			run(t, st.make(t))
		})
	}
}

func renameEnv(t *testing.T) env {
	t.Helper()
	blobRoot := t.TempDir()
	tempRoot := t.TempDir()
	blobs := storefs.New(blobRoot)
	temp := storefs.New(tempRoot)
	require.Implements(t, (*blob.RenameStore)(nil), blobs,
		"the rename strategy needs a store that implements blob.RenameStore")

	svc, err := dedup.New(dedup.DefaultConfig(true), blobs, temp)
	require.NoError(t, err)

	return env{
		svc:      svc,
		blobs:    blobs,
		temp:     temp,
		blobRoot: blobRoot,
		tempRoot: tempRoot,
	}
}

func copyEnv(t *testing.T) env {
	t.Helper()
	blobs := storememory.New()
	temp := storememory.New()
	require.NotImplements(t, (*blob.RenameStore)(nil), blobs,
		"the fallback strategy must be exercised against a store without Rename")

	svc, err := dedup.New(dedup.DefaultConfig(true), blobs, temp)
	require.NoError(t, err)

	return env{
		svc:      svc,
		blobs:    blobs,
		temp:     temp,
		wantTemp: true,
	}
}

func store(t *testing.T, e env, uniqueID, content string, eligible bool) (string, bool) {
	t.Helper()
	id, created, err := e.svc.Store(context.Background(), uniqueID, strings.NewReader(content), eligible)
	require.NoError(t, err)
	return id, created
}

func readFrom(t *testing.T, blobs blob.Store, id string) string {
	t.Helper()
	rc, err := blobs.Open(context.Background(), id)
	require.NoError(t, err)
	defer func() { require.NoError(t, rc.Close()) }()

	b, err := io.ReadAll(rc)
	require.NoError(t, err)
	return string(b)
}

func read(t *testing.T, e env, id string) string {
	t.Helper()
	return readFrom(t, e.blobs, id)
}

// memLen asserts s is the memory store and reports how many entries it holds.
func memLen(t *testing.T, s blob.Store) int {
	t.Helper()
	m, ok := s.(*storememory.Store)
	require.True(t, ok, "expected a memory store, got %T", s)
	return m.Len()
}

// countFiles reports how many non-directory entries sit under root, so the
// filesystem pair can prove a failed write left nothing behind.
func countFiles(t *testing.T, root string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		require.NoError(t, err)
		if !d.IsDir() {
			n++
		}
		return nil
	})
	require.NoError(t, err)
	return n
}

// failingReader yields 32 bytes and then fails, standing in for a client that
// disconnects mid-message.
type failingReader struct{ sent bool }

func (f *failingReader) Read(p []byte) (int, error) {
	if !f.sent {
		f.sent = true
		return copy(p, strings.Repeat("x", 32)), nil
	}
	return 0, errors.New("client gone")
}

func TestBrokenInputLeavesNothingBehind(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		id, created, err := e.svc.Store(context.Background(), "broken", &failingReader{}, true)
		require.Error(t, err)
		require.Empty(t, id)
		require.False(t, created)

		if e.wantTemp {
			require.Zero(t, memLen(t, e.temp), "the temp entry must be removed")
			require.Zero(t, memLen(t, e.blobs), "no blob may be published")
			return
		}
		require.Zero(t, countFiles(t, e.tempRoot), "the temp entry must be removed")
		require.Zero(t, countFiles(t, e.blobRoot), "no blob may be published")
	})
}

func TestFirstWritePublishesUnderHashName(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		content := strings.Repeat("a", 20000)
		id, created := store(t, e, "first", content, true)

		require.True(t, created)
		require.True(t, strings.HasPrefix(id, "dedup/"), "id %q must live in the dedup namespace", id)
		require.Equal(t, content, read(t, e, id))

		_, err := e.blobs.Open(context.Background(), "first")
		require.Error(t, err, "the generated name must be vacated on publish")
	})
}

func TestSecondWriteReusesTheBlob(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		content := strings.Repeat("b", 20000)
		firstID, firstCreated := store(t, e, "one", content, true)
		require.True(t, firstCreated)

		secondID, secondCreated := store(t, e, "two", content, true)
		require.Equal(t, firstID, secondID)
		require.False(t, secondCreated, "the second write must adopt the existing blob")
	})
}

func TestSecondWriteLeavesNoTemporaryFile(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		content := strings.Repeat("c", 20000)
		store(t, e, "keep", content, true)
		store(t, e, "drop", content, true)

		if e.wantTemp {
			require.Zero(t, memLen(t, e.temp), "the temp copy must be removed after the publish")
			return
		}
		_, err := e.blobs.Open(context.Background(), "drop")
		require.Error(t, err, "the generated name must not survive the publish")
	})
}

func TestIneligiblePartKeepsGeneratedName(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		content := strings.Repeat("d", 20000)
		id, created := store(t, e, "plain-body", content, false)

		require.Equal(t, "plain-body", id)
		require.True(t, created)
		require.Equal(t, content, read(t, e, id))
	})
}

func TestBelowMinSizePartKeepsGeneratedName(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		content := strings.Repeat("e", int(dedup.DefaultMinSize)-1)
		id, created := store(t, e, "small", content, true)

		require.Equal(t, "small", id)
		require.True(t, created)
		require.Equal(t, content, read(t, e, id))

		if e.wantTemp {
			require.Zero(t, memLen(t, e.temp), "the temp copy must not outlive the store call")
		}
	})
}

// TestMinSizeZeroAdmitsAnyExternalPart backs "Minimum size of zero admits any
// external part": with the threshold disabled even a tiny part is published
// under a hash name, so the size comparison cannot be skipping small parts on
// its own.
func TestMinSizeZeroAdmitsAnyExternalPart(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		cfg := dedup.DefaultConfig(true)
		cfg.MinSize = 0

		svc, err := dedup.New(cfg, e.blobs, e.temp)
		require.NoError(t, err)

		content := "tiny"
		id, created, err := svc.Store(context.Background(), "tiny-part", strings.NewReader(content), true)
		require.NoError(t, err)
		require.True(t, created)
		require.True(t, strings.HasPrefix(id, "dedup/"),
			"id %q must live in the dedup namespace even though the content is tiny", id)
		require.Equal(t, content, read(t, e, id))

		_, err = e.blobs.Open(context.Background(), "tiny-part")
		require.Error(t, err, "the generated name must be vacated on publish")
	})
}

func TestExactlyMinSizeIsDeduplicated(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		content := strings.Repeat("f", int(dedup.DefaultMinSize))
		id, created := store(t, e, "exact", content, true)

		require.True(t, created)
		require.True(t, strings.HasPrefix(id, "dedup/"), "id %q must live in the dedup namespace", id)
		require.Equal(t, content, read(t, e, id))
	})
}

// TestKnownContentYieldsKnownName pins the exact published name for a known
// input, through the real New/Store path rather than a test-local hasher. The
// vectors below are the sha256/blake2b digests of pepper||content; a reversed
// composition (content||pepper) hashes to something else, so this is what stops
// such a swap from orphaning every blob already in a store.
func TestKnownContentYieldsKnownName(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		for _, tc := range []struct {
			hash string
			want string
		}{
			{
				hash: hashBLAKE2b,
				want: "dedup/39ff769493b759d495ac315e13942c442c8ed91eefe7fc8fc510a470a3438f4e",
			},
			{
				hash: hashSHA256,
				want: "dedup/4d91f6fb6172e6cd90133de0858d5b9f26d0be6f856c6655aacd07b1efec12d7",
			},
		} {
			t.Run(tc.hash, func(t *testing.T) {
				cfg := dedup.DefaultConfig(true)
				cfg.Hash = tc.hash
				cfg.MinSize = 1

				svc, err := dedup.New(cfg, e.blobs, e.temp)
				require.NoError(t, err)

				id, created, err := svc.Store(context.Background(), "golden-"+tc.hash,
					strings.NewReader("content"), true)
				require.NoError(t, err)
				require.True(t, created)
				require.Equal(t, tc.want, id)
			})
		}
	})
}

func TestIneligiblePartNeverTouchesTempStore(t *testing.T) {
	svc, err := dedup.New(dedup.DefaultConfig(true), storememory.New(), panickingStore{})
	require.NoError(t, err)

	content := strings.Repeat("g", 20000)
	id, created, err := svc.Store(context.Background(), "plain", strings.NewReader(content), false)
	require.NoError(t, err)
	require.Equal(t, "plain", id)
	require.True(t, created)
}

// panickingStore fails the test if anything reaches the temp store.
type panickingStore struct{ blob.Store }

func (panickingStore) Create(context.Context, string) (io.WriteCloser, error) {
	panic("temp store must not be used for an ineligible part")
}

// probeErrStore is a copy-strategy blob store whose Open always fails, standing
// in for a transient backend or permission failure. Create is recorded so a test
// can prove a failed probe wrote nothing.
type probeErrStore struct {
	*storememory.Store
	err     error
	mu      sync.Mutex
	created []string
}

func (s *probeErrStore) Open(context.Context, string) (io.ReadCloser, error) {
	return nil, s.err
}

func (s *probeErrStore) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	s.mu.Lock()
	s.created = append(s.created, path)
	s.mu.Unlock()
	return s.Store.Create(ctx, path)
}

// TestProbeErrorFailsStore backs "a store failure is not permission to reuse a
// name": when the destination probe fails with anything but not-found, Store must
// fail and must not report the hash name, because the caller records whatever id
// Store returns and a missing object there is silent data loss.
func TestProbeErrorFailsStore(t *testing.T) {
	backendErr := errors.New("backend exploded")
	blobs := &probeErrStore{Store: storememory.New(), err: backendErr}
	temp := storememory.New()
	require.NotImplements(t, (*blob.RenameStore)(nil), blobs,
		"this case must exercise the copy strategy")

	svc, err := dedup.New(dedup.DefaultConfig(true), blobs, temp)
	require.NoError(t, err)

	content := strings.Repeat("m", 20000)
	id, created, err := svc.Store(context.Background(), "probe-fails", strings.NewReader(content), true)
	require.ErrorIs(t, err, backendErr, "the store error must reach the caller")
	require.Empty(t, id, "a failed probe must not yield an id to record")
	require.False(t, created)

	require.Empty(t, blobs.created, "a failed probe must not create the destination")
	require.Zero(t, blobs.Len(), "no blob may be published")
	require.Zero(t, temp.Len(), "the temp copy must be removed")
}

// TestProbeErrorAfterPublishPointWritesNothing pins the ordering: the probe runs
// after the temp copy exists, so proving nothing was published also proves the
// temp entry was cleaned up rather than promoted.
func TestProbeErrorAfterPublishPointWritesNothing(t *testing.T) {
	blobs := &probeErrStore{Store: storememory.New(), err: errors.New("permission denied")}
	temp := storememory.New()

	svc, err := dedup.New(dedup.DefaultConfig(true), blobs, temp)
	require.NoError(t, err)

	_, _, err = svc.Store(context.Background(), "probe-order", strings.NewReader(strings.Repeat("n", 20000)), true)
	require.ErrorContains(t, err, "probe")
	require.ErrorContains(t, err, "permission denied")
	require.Zero(t, blobs.Len())
	require.Zero(t, temp.Len())
}

const probeTimeout = 100 * time.Millisecond

// blockingProbeStore is a concurrency-safe copy-strategy store whose Open on an
// absent name announces itself and then waits until a second probe arrives or a
// short timeout expires. With the per-hash lock only one probe can be in flight,
// so the wait always times out; without the lock both writers pass the probe
// together and can both publish.
type blockingProbeStore struct {
	*syncStore
	mu       sync.Mutex
	probes   int
	released chan struct{}
	created  []string
}

func newBlockingProbeStore() *blockingProbeStore {
	return &blockingProbeStore{syncStore: newSyncStore(), released: make(chan struct{})}
}

func (s *blockingProbeStore) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	rc, err := s.syncStore.Open(ctx, path)
	if err == nil || !blob.IsNotFound(err) {
		return rc, err
	}

	s.mu.Lock()
	s.probes++
	if s.probes == 2 {
		close(s.released)
	}
	s.mu.Unlock()

	select {
	case <-s.released:
	case <-time.After(probeTimeout):
	}
	return nil, blob.ErrNotFound
}

func (s *blockingProbeStore) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	s.mu.Lock()
	s.created = append(s.created, path)
	s.mu.Unlock()
	return s.syncStore.Create(ctx, path)
}

// destinations returns the created names inside the dedup namespace.
func (s *blockingProbeStore) destinations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for _, name := range s.created {
		if strings.HasPrefix(name, "dedup/") {
			names = append(names, name)
		}
	}
	return names
}

// TestConcurrentCopyPublishUsesOneDestination forces both writers to reach the
// absent-name probe before either may publish. Without the per-hash lock they
// both pass it, both Create the destination and the second one to finish owns a
// name it did not create; with it, exactly one Create happens and exactly one
// caller reports created.
func TestConcurrentCopyPublishUsesOneDestination(t *testing.T) {
	blobs := newBlockingProbeStore()
	svc, err := dedup.New(dedup.DefaultConfig(true), blobs, newSyncStore())
	require.NoError(t, err)

	content := strings.Repeat("o", 20000)
	ids := make([]string, 2)
	created := make([]bool, 2)
	errs := make([]error, 2)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ids[i], created[i], errs[i] = svc.Store(context.Background(),
				fmt.Sprintf("blocking-%d", i), strings.NewReader(content), true)
		}()
	}
	close(start)
	wg.Wait()

	for i := range errs {
		require.NoError(t, errs[i])
	}
	require.Equal(t, ids[0], ids[1])
	require.True(t, strings.HasPrefix(ids[0], "dedup/"), "id %q must live in the dedup namespace", ids[0])
	require.Equal(t, content, readFrom(t, blobs, ids[0]))

	require.Len(t, blobs.destinations(), 1, "the hash name must be created exactly once")

	creators := 0
	for _, c := range created {
		if c {
			creators++
		}
	}
	require.Equal(t, 1, creators, "exactly one caller must report created")
}

func TestConcurrentPublishReportsOneCreator(t *testing.T) {
	t.Run("rename", func(t *testing.T) {
		root := t.TempDir()
		newSvc := func() dedup.Service {
			svc, err := dedup.New(dedup.DefaultConfig(true), storefs.New(root), storefs.New(t.TempDir()))
			require.NoError(t, err)
			return svc
		}
		runConcurrent(t, newSvc(), newSvc(), storefs.New(root))
	})

	// The copy strategy cannot publish atomically across processes, but it does
	// serialise the probe-and-publish per hash name inside the process (see
	// lockHash), so it now reports exactly one creator just like the rename path.
	// Both callers share one Service because the lock is process-wide; design.md
	// records the remaining cross-process risk. The probe blocks the first writer
	// until the second arrives, so both really do race the absent-name check
	// instead of occasionally running one after the other.
	t.Run("copy", func(t *testing.T) {
		shared := newBlockingProbeStore()
		svc, err := dedup.New(dedup.DefaultConfig(true), shared, newSyncStore())
		require.NoError(t, err)
		runConcurrent(t, svc, svc, shared)
	})
}

// runConcurrent stores the same content through two callers at once and checks
// the published result. Both strategies must publish the blob exactly once.
func runConcurrent(t *testing.T, a, b dedup.Service, blobs blob.Store) {
	t.Helper()

	content := strings.Repeat("h", 20000)
	ids := make([]string, 2)
	created := make([]bool, 2)
	errs := make([]error, 2)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, svc := range []dedup.Service{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ids[i], created[i], errs[i] = svc.Store(context.Background(),
				fmt.Sprintf("concurrent-%d", i), strings.NewReader(content), true)
		}()
	}
	close(start)
	wg.Wait()

	for i := range errs {
		require.NoError(t, errs[i])
	}
	require.Equal(t, ids[0], ids[1])
	require.True(t, strings.HasPrefix(ids[0], "dedup/"), "id %q must live in the dedup namespace", ids[0])
	require.Equal(t, content, readFrom(t, blobs, ids[0]))

	creators := 0
	for _, c := range created {
		if c {
			creators++
		}
	}
	require.Equal(t, 1, creators, "publish must report exactly one creator")
}

// syncStore is a mutex-guarded in-memory blob.Store. storememory is a test
// double with no internal locking, so the copy case needs a concurrency-safe
// store of its own; the lock is held for the whole life of a Create writer so a
// concurrent Open cannot observe a half-written buffer.
type syncStore struct {
	mu    sync.Mutex
	blobs map[string][]byte
}

func newSyncStore() *syncStore {
	return &syncStore{blobs: make(map[string][]byte)}
}

func (s *syncStore) Create(_ context.Context, path string) (io.WriteCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blobs[path] = nil
	return &syncWriter{store: s, path: path}, nil
}

func (s *syncStore) Open(_ context.Context, path string) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.blobs[path]
	if !ok {
		return nil, blob.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (s *syncStore) Delete(_ context.Context, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.blobs, path)
	return nil
}

type syncWriter struct {
	store *syncStore
	path  string
	buf   bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

func (w *syncWriter) Close() error {
	w.store.mu.Lock()
	defer w.store.mu.Unlock()
	w.store.blobs[w.path] = w.buf.Bytes()
	return nil
}

// failingWriteStore is a copy-strategy blob store whose writer fails while the
// published name is being written. Create succeeds and registers the name, so
// the destination really exists (empty) when the write fails; only copyTo's
// cleanup can make it disappear again.
type failingWriteStore struct {
	*storememory.Store
	created []string
}

func (s *failingWriteStore) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	w, err := s.Store.Create(ctx, path)
	if err != nil {
		return nil, err
	}
	s.created = append(s.created, path)
	return failingWriter{w}, nil
}

type failingWriter struct{ io.WriteCloser }

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// TestPublishCopyFailureLeavesNothingBehind forces the temp->blob publish copy
// to fail, which is the only way to reach copyTo's destination cleanup. The
// failing writer has already had its name registered, so the blob store would
// still hold an empty object unless copyTo deletes it.
func TestPublishCopyFailureLeavesNothingBehind(t *testing.T) {
	blobs := &failingWriteStore{Store: storememory.New()}
	temp := storememory.New()
	require.NotImplements(t, (*blob.RenameStore)(nil), blobs,
		"this case must exercise the copy strategy")

	svc, err := dedup.New(dedup.DefaultConfig(true), blobs, temp)
	require.NoError(t, err)

	content := strings.Repeat("i", 20000)
	id, created, err := svc.Store(context.Background(), "publish-fails", strings.NewReader(content), true)
	require.Error(t, err)
	require.Empty(t, id)
	require.False(t, created)

	require.Len(t, blobs.created, 1, "the publish copy must have created exactly one destination")
	dst := blobs.created[0]
	require.True(t, strings.HasPrefix(dst, "dedup/"), "dst %q must be the hash name", dst)

	_, err = blobs.Open(context.Background(), dst)
	require.True(t, blob.IsNotFound(err), "the failed publish must not leave %q behind", dst)
	require.Zero(t, temp.Len(), "the temp copy must be removed")
}

// closeFailingStore is a blob store whose destination writer writes normally but
// fails on Close. Create registers the name, so the object is present until the
// cleanup path removes it.
type closeFailingStore struct {
	*storememory.Store
	created []string
}

func (s *closeFailingStore) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	w, err := s.Store.Create(ctx, path)
	if err != nil {
		return nil, err
	}
	s.created = append(s.created, path)
	return closeFailingWriter{w}, nil
}

type closeFailingWriter struct{ io.WriteCloser }

func (closeFailingWriter) Close() error { return errors.New("close failed") }

// TestCloseFailureRemovesThePartialBlob covers storeDirect, the path the no-op
// and the ineligible-part write both use: a destination close failure must
// surface and must not leave the partial object behind.
func TestCloseFailureRemovesThePartialBlob(t *testing.T) {
	blobs := &closeFailingStore{Store: storememory.New()}

	svc, err := dedup.New(dedup.Config{}, blobs, nil)
	require.NoError(t, err)

	id, created, err := svc.Store(context.Background(), "close-fails", strings.NewReader("content"), true)
	require.ErrorContains(t, err, "close")
	require.Empty(t, id)
	require.False(t, created)

	_, err = blobs.Open(context.Background(), "close-fails")
	require.True(t, blob.IsNotFound(err), "the partial blob must be removed")
}

// TestPublishCloseFailureRemovesThePartialBlob covers copyTo's destination close
// handling, which is separate from storeDirect's.
func TestPublishCloseFailureRemovesThePartialBlob(t *testing.T) {
	blobs := &closeFailingStore{Store: storememory.New()}
	temp := storememory.New()
	require.NotImplements(t, (*blob.RenameStore)(nil), blobs,
		"this case must exercise the copy strategy")

	svc, err := dedup.New(dedup.DefaultConfig(true), blobs, temp)
	require.NoError(t, err)

	content := strings.Repeat("j", 20000)
	id, created, err := svc.Store(context.Background(), "publish-close-fails", strings.NewReader(content), true)
	require.ErrorContains(t, err, "close")
	require.Empty(t, id)
	require.False(t, created)

	require.Len(t, blobs.created, 1, "the publish copy must have created exactly one destination")
	dst := blobs.created[0]
	_, err = blobs.Open(context.Background(), dst)
	require.True(t, blob.IsNotFound(err), "the partial blob %q must be removed", dst)
	require.Zero(t, temp.Len(), "the temp copy must be removed")
}

// closeErrReaderStore is a temp store whose readers fail on Close, so copyTo's
// source-close handling can be exercised independently of the destination.
type closeErrReaderStore struct{ *storememory.Store }

func (s closeErrReaderStore) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	rc, err := s.Store.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	return closeErrReader{rc}, nil
}

type closeErrReader struct{ io.ReadCloser }

func (closeErrReader) Close() error { return errors.New("source close failed") }

// TestPublishSourceCloseFailureRemovesThePartialBlob covers copyTo's source
// close handling: the destination write succeeds, but the temp read-closer
// fails, which must still fail the store and remove the published object.
func TestPublishSourceCloseFailureRemovesThePartialBlob(t *testing.T) {
	blobs := storememory.New()
	temp := closeErrReaderStore{storememory.New()}
	require.NotImplements(t, (*blob.RenameStore)(nil), blobs,
		"this case must exercise the copy strategy")

	svc, err := dedup.New(dedup.DefaultConfig(true), blobs, temp)
	require.NoError(t, err)

	content := strings.Repeat("k", 20000)
	id, created, err := svc.Store(context.Background(), "source-close-fails", strings.NewReader(content), true)
	require.ErrorContains(t, err, "close")
	require.Empty(t, id)
	require.False(t, created)

	_, err = blobs.Open(context.Background(), "source-close-fails")
	require.True(t, blob.IsNotFound(err), "the generated name must not be left behind")

	// The blob store must hold nothing: not the hash name, not the generated one.
	require.Zero(t, blobs.Len(), "no blob may survive a failed publish")
	require.Zero(t, temp.Len(), "the temp copy must be removed")
}

func TestDisabledConfigIsNoOp(t *testing.T) {
	blobs := storememory.New()
	temp := storememory.New()

	svc, err := dedup.New(dedup.Config{}, blobs, temp)
	require.NoError(t, err)

	for _, eligible := range []bool{false, true} {
		uniqueID := fmt.Sprintf("disabled-%t", eligible)
		id, created, err := svc.Store(context.Background(), uniqueID,
			strings.NewReader("content"), eligible)
		require.NoError(t, err)
		require.Equal(t, uniqueID, id, "the disabled service must record the generated name")
		require.True(t, created)
		require.Equal(t, "content", readFrom(t, blobs, uniqueID))
	}

	require.Zero(t, temp.Len(), "the disabled service must not touch the temp store")
}

func TestUnknownHashIsRejectedByNew(t *testing.T) {
	svc, err := dedup.New(dedup.Config{Enabled: true, Hash: "md5"}, storememory.New(), storememory.New())
	require.ErrorContains(t, err, "md5")
	require.Nil(t, svc)
}

func TestFallbackRequiresTempStore(t *testing.T) {
	svc, err := dedup.New(dedup.DefaultConfig(true), storememory.New(), nil)
	require.Error(t, err)
	require.Nil(t, svc)
	require.ErrorContains(t, err, "temp store")

	// The rename path never opens the temp store, so nil is fine there.
	svc, err = dedup.New(dedup.DefaultConfig(true), storefs.New(t.TempDir()), nil)
	require.NoError(t, err)
	require.NotNil(t, svc)
}
