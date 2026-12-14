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
	"github.com/foxcpp/maddy-storage/internal/pkg/blobtest"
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

	blobs := storefs.NewTest(t, blobRoot)
	temp := storefs.NewTest(t, tempRoot)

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
	// Expose only blob.Store so the copy fallback is exercised even when the
	// selected fixture backend implements blob.RenameStore.
	blobs := copyOnlyStore{Store: blobtest.New(t)}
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

// copyOnlyStore hides optional store capabilities so dedup uses the copy
// fallback through the shared fixture.
type copyOnlyStore struct{ blob.Store }

// requireAbsent asserts the named objects are not present in s.
func requireAbsent(t *testing.T, s blob.Store, names ...string) {
	t.Helper()
	for _, name := range names {
		_, err := s.Open(context.Background(), name)
		require.Truef(t, blob.IsNotFound(err), "store %T: %q must not exist: %v", s, name, err)
	}
}

func store(t *testing.T, e env, uniqueID, content string, eligible bool) (string, bool) {
	t.Helper()
	id, created, err := stageAndPublish(context.Background(), e.svc, uniqueID, strings.NewReader(content), eligible)
	require.NoError(t, err)
	return id, created
}

func stageAndPublish(ctx context.Context, svc dedup.Service, uniqueID string, r io.Reader, eligible bool) (string, bool, error) {
	staged, err := svc.Stage(ctx, uniqueID, r, eligible)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = staged.Discard() }()
	created, err := staged.Publish(ctx)
	if err != nil {
		return "", false, err
	}
	return staged.ID(), created, nil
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

func TestStageReturnsFinalIDBeforePublish(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		ctx := context.Background()
		content := strings.Repeat("a", 20000)
		staged, err := e.svc.Stage(ctx, "stage-first", strings.NewReader(content), true)
		require.NoError(t, err)
		require.True(t, staged.IsDeduplicated())
		require.True(t, strings.HasPrefix(staged.ID(), "dedup/"))
		_, err = e.blobs.Open(ctx, staged.ID())
		require.True(t, blob.IsNotFound(err))
		created, err := staged.Publish(ctx)
		require.NoError(t, err)
		require.True(t, created)
		require.Equal(t, content, read(t, e, staged.ID()))
	})
}

func TestStageDiscardRemovesPrivateData(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		ctx := context.Background()
		staged, err := e.svc.Stage(ctx, "stage-discard", strings.NewReader(strings.Repeat("b", 20000)), true)
		require.NoError(t, err)
		require.NoError(t, staged.Discard())
		_, err = e.blobs.Open(ctx, staged.ID())
		require.True(t, blob.IsNotFound(err))
		if e.wantTemp {
			require.Zero(t, memLen(t, e.temp))
			requireAbsent(t, e.blobs, staged.ID(), "stage-discard")
		} else {
			require.Zero(t, countFiles(t, e.blobRoot))
			require.Zero(t, countFiles(t, e.tempRoot))
		}
	})
}

func TestStagePublishAdoptsExisting(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		ctx := context.Background()
		content := strings.Repeat("c", 20000)
		id, _ := store(t, e, "stage-existing", content, true)
		staged, err := e.svc.Stage(ctx, "stage-adopt", strings.NewReader(content), true)
		require.NoError(t, err)
		require.Equal(t, id, staged.ID())
		created, err := staged.Publish(ctx)
		require.NoError(t, err)
		require.False(t, created)
		require.Equal(t, content, read(t, e, id))
		if e.wantTemp {
			require.Zero(t, memLen(t, e.temp))
		} else {
			_, err := e.blobs.Open(ctx, "stage-adopt")
			require.True(t, blob.IsNotFound(err))
		}
	})
}

func TestStageUniqueNamesRemainPrivate(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		for _, tc := range []struct {
			name     string
			content  string
			eligible bool
			disabled bool
		}{
			{name: "ineligible", content: strings.Repeat("d", 20000)},
			{name: "below-minimum", content: "small", eligible: true},
			{name: "disabled", content: "disabled", eligible: true, disabled: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				svc := e.svc
				if tc.disabled {
					var err error
					svc, err = dedup.New(dedup.Config{}, e.blobs, e.temp)
					require.NoError(t, err)
				}
				ctx := context.Background()
				staged, err := svc.Stage(ctx, tc.name, strings.NewReader(tc.content), tc.eligible)
				require.NoError(t, err)
				require.Equal(t, tc.name, staged.ID())
				require.False(t, staged.IsDeduplicated())
				_, err = e.blobs.Open(ctx, tc.name)
				require.True(t, blob.IsNotFound(err))
				created, err := staged.Publish(ctx)
				require.NoError(t, err)
				require.True(t, created)
				require.NoError(t, staged.Discard())
				require.Equal(t, tc.content, read(t, e, tc.name))
			})
		}
	})
}

func TestStageDiscardUniqueName(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		ctx := context.Background()
		staged, err := e.svc.Stage(ctx, "private-unique", strings.NewReader("content"), false)
		require.NoError(t, err)
		require.NoError(t, staged.Discard())
		require.NoError(t, staged.Discard())
		_, err = e.blobs.Open(ctx, "private-unique")
		require.True(t, blob.IsNotFound(err))
		if e.wantTemp {
			requireAbsent(t, e.blobs, "private-unique")
		} else {
			require.Zero(t, countFiles(t, e.blobRoot))
		}
	})
}

type cancelReader struct {
	r      io.Reader
	cancel context.CancelFunc
	read   bool
}

func (r *cancelReader) Read(p []byte) (int, error) {
	if !r.read {
		r.read = true
		return r.r.Read(p[:1])
	}
	n, err := r.r.Read(p)
	r.cancel()
	return n, err
}

func TestCancellationDuringStage(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		for _, tc := range []struct {
			name     string
			eligible bool
			disabled bool
		}{
			{name: "direct"},
			{name: "deduplicated", eligible: true},
			{name: "disabled", disabled: true, eligible: true},
		} {
			for _, timing := range []string{"before", "during"} {
				t.Run(tc.name+"/"+timing, func(t *testing.T) {
					svc := e.svc
					if tc.disabled {
						var err error
						svc, err = dedup.New(dedup.Config{}, e.blobs, e.temp)
						require.NoError(t, err)
					}
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					var r io.Reader = strings.NewReader(strings.Repeat("a", 20000))
					if timing == "before" {
						cancel()
					} else {
						r = &cancelReader{r: r, cancel: cancel}
					}
					staged, err := svc.Stage(ctx, "cancel-stage", r, tc.eligible)
					if staged != nil {
						defer func() { _ = staged.Discard() }()
					}
					require.ErrorIs(t, err, context.Canceled)
					require.Nil(t, staged)
					if e.wantTemp {
						requireAbsent(t, e.blobs, "cancel-stage")
						require.Zero(t, memLen(t, e.temp))
					} else {
						require.Zero(t, countFiles(t, e.blobRoot))
						require.Zero(t, countFiles(t, e.tempRoot))
					}
				})
			}
		}
	})
}

func TestCancellationBeforePublish(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		for _, eligible := range []bool{false, true} {
			t.Run(fmt.Sprintf("eligible-%t", eligible), func(t *testing.T) {
				ctx := context.Background()
				content := strings.Repeat("p", 20000)
				name := fmt.Sprintf("cancel-publish-%t", eligible)
				staged, err := e.svc.Stage(ctx, name, strings.NewReader(content), eligible)
				require.NoError(t, err)
				defer func() { _ = staged.Discard() }()
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				created, err := staged.Publish(cancelled)
				require.ErrorIs(t, err, context.Canceled)
				require.False(t, created)
				_, err = e.blobs.Open(ctx, staged.ID())
				require.True(t, blob.IsNotFound(err))
				if e.wantTemp {
					require.Zero(t, memLen(t, e.temp))
					requireAbsent(t, e.blobs, name, staged.ID())
				} else {
					require.Zero(t, countFiles(t, e.blobRoot))
				}
			})
		}
	})
}

func TestCancellationBeforeAdoptionPreservesSharedBlob(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		ctx := context.Background()
		content := strings.Repeat("shared", 4000)
		id, _ := store(t, e, "shared-existing", content, true)
		staged, err := e.svc.Stage(ctx, "cancel-adoption", strings.NewReader(content), true)
		require.NoError(t, err)
		defer func() { _ = staged.Discard() }()
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		created, err := staged.Publish(cancelled)
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, created)
		require.Equal(t, content, read(t, e, id))
		if e.wantTemp {
			require.Zero(t, memLen(t, e.temp))
		} else {
			_, err := e.blobs.Open(ctx, "cancel-adoption")
			require.True(t, blob.IsNotFound(err))
		}
	})
}

type cancelWriteStore struct {
	blob.Store
	cancel context.CancelFunc
}

func (s cancelWriteStore) Create(ctx context.Context, name string) (blob.Writer, error) {
	w, err := s.Store.Create(ctx, name)
	if err != nil {
		return nil, err
	}
	return cancelWriteWriter{Writer: w, cancel: s.cancel}, nil
}

type cancelWriteWriter struct {
	blob.Writer
	cancel context.CancelFunc
}

func (w cancelWriteWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.cancel()
	return n, err
}

func TestCancellationDuringCopyPublish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	blobs := storememory.New()
	temp := storememory.New()
	svc, err := dedup.New(dedup.DefaultConfig(true), cancelWriteStore{Store: blobs, cancel: cancel}, temp)
	require.NoError(t, err)
	staged, err := svc.Stage(ctx, "copy-cancel", strings.NewReader(strings.Repeat("c", 20000)), true)
	require.NoError(t, err)
	defer func() { _ = staged.Discard() }()
	created, err := staged.Publish(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, created)
	require.Zero(t, blobs.Len())
	require.Zero(t, temp.Len())
}

type cancelCloseStore struct {
	blob.Store
	cancel context.CancelFunc
}

func (s cancelCloseStore) Create(ctx context.Context, name string) (blob.Writer, error) {
	w, err := s.Store.Create(ctx, name)
	if err != nil {
		return nil, err
	}
	return cancelCloseWriter{Writer: w, cancel: s.cancel}, nil
}

type cancelCloseWriter struct {
	blob.Writer
	cancel context.CancelFunc
}

func (w cancelCloseWriter) Close() error {
	err := w.Writer.Close()
	w.cancel()
	return err
}

func TestCancellationAfterCommitReportsSuccess(t *testing.T) {
	for _, eligible := range []bool{false, true} {
		t.Run(fmt.Sprintf("eligible-%t", eligible), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			blobs := storememory.New()
			temp := storememory.New()
			svc, err := dedup.New(dedup.DefaultConfig(true), cancelCloseStore{Store: blobs, cancel: cancel}, temp)
			require.NoError(t, err)
			content := strings.Repeat("committed", 3000)
			staged, err := svc.Stage(ctx, "committed", strings.NewReader(content), eligible)
			require.NoError(t, err)
			created, err := staged.Publish(ctx)
			require.NoError(t, err)
			require.True(t, created)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.NoError(t, staged.Discard())
			require.Equal(t, content, readFrom(t, blobs, staged.ID()))
			require.Zero(t, temp.Len())
		})
	}
}

type cancelRenameStore struct {
	blob.Store
	rename blob.RenameStore
	cancel context.CancelFunc
}

func (s cancelRenameStore) Rename(ctx context.Context, oldName, newName string) error {
	err := s.rename.Rename(ctx, oldName, newName)
	s.cancel()
	return err
}

func TestCancellationDuringRenamePublish(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing-%t", existing), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			blobs := storefs.NewTest(t, "")
			wrapped := cancelRenameStore{Store: blobs, rename: blobs.(blob.RenameStore), cancel: cancel}
			svc, err := dedup.New(dedup.DefaultConfig(true), wrapped, nil)
			require.NoError(t, err)
			content := strings.Repeat("rename", 4000)
			if existing {
				first, err := dedup.New(dedup.DefaultConfig(true), blobs, nil)
				require.NoError(t, err)
				_, _, err = stageAndPublish(context.Background(), first, "rename-existing", strings.NewReader(content), true)
				require.NoError(t, err)
			}
			staged, err := svc.Stage(ctx, "rename-cancel", strings.NewReader(content), true)
			require.NoError(t, err)
			created, err := staged.Publish(ctx)
			if existing {
				require.ErrorIs(t, err, context.Canceled)
				require.False(t, created)
			} else {
				require.NoError(t, err)
				require.True(t, created)
			}
			require.NoError(t, staged.Discard())
			require.Equal(t, content, readFrom(t, blobs, staged.ID()))
			_, err = blobs.Open(context.Background(), "rename-cancel")
			require.True(t, blob.IsNotFound(err))
		})
	}
}

type cancelStageRenameStore struct {
	cancelCloseStore
	rename blob.RenameStore
}

func (s cancelStageRenameStore) Rename(ctx context.Context, oldName, newName string) error {
	return s.rename.Rename(ctx, oldName, newName)
}

func TestCancellationAfterPrivateStageClose(t *testing.T) {
	for _, strategy := range []string{"rename", "copy"} {
		t.Run(strategy, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var blobs, temp blob.Store
			if strategy == "rename" {
				root := t.TempDir()
				fs := storefs.NewTest(t, root)
				blobs = cancelStageRenameStore{
					cancelCloseStore: cancelCloseStore{Store: fs, cancel: cancel},
					rename:           fs.(blob.RenameStore),
				}
				defer func() { require.Zero(t, countFiles(t, root)) }()
			} else {
				blobs = storememory.New()
				memory := storememory.New()
				temp = cancelCloseStore{Store: memory, cancel: cancel}
				defer func() { require.Zero(t, memory.Len()) }()
			}
			svc, err := dedup.New(dedup.DefaultConfig(true), blobs, temp)
			require.NoError(t, err)
			staged, err := svc.Stage(ctx, "private-close", strings.NewReader(strings.Repeat("s", 20000)), true)
			if staged != nil {
				defer func() { _ = staged.Discard() }()
			}
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, staged)
		})
	}
}

type cancelOnExistsStore struct {
	blob.Store
	cancel context.CancelFunc
}

func (s cancelOnExistsStore) Create(ctx context.Context, name string) (blob.Writer, error) {
	w, err := s.Store.Create(ctx, name)
	if errors.Is(err, blob.ErrExists) {
		s.cancel()
	}
	return w, err
}

func TestCancellationDuringCopyAdoption(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	blobs := storememory.New()
	temp := storememory.New()
	svc, err := dedup.New(dedup.DefaultConfig(true), cancelOnExistsStore{Store: blobs, cancel: cancel}, temp)
	require.NoError(t, err)
	content := strings.Repeat("existing", 3000)
	id, _, err := stageAndPublish(ctx, svc, "existing", strings.NewReader(content), true)
	require.NoError(t, err)
	staged, err := svc.Stage(ctx, "adopt-cancel", strings.NewReader(content), true)
	require.NoError(t, err)
	created, err := staged.Publish(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, created)
	require.Equal(t, content, readFrom(t, blobs, id))
	require.Zero(t, temp.Len())
}

func TestExpiredStageDeadline(t *testing.T) {
	forEachStrategy(t, func(t *testing.T, e env) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		staged, err := e.svc.Stage(ctx, "expired", strings.NewReader("data"), true)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, staged)
	})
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
		id, created, err := stageAndPublish(context.Background(), e.svc, "broken", &failingReader{}, true)
		require.Error(t, err)
		require.Empty(t, id)
		require.False(t, created)

		if e.wantTemp {
			require.Zero(t, memLen(t, e.temp), "the temp entry must be removed")
			requireAbsent(t, e.blobs, "broken")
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
			requireAbsent(t, e.blobs, "keep", "drop")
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
		id, created, err := stageAndPublish(context.Background(), svc, "tiny-part", strings.NewReader(content), true)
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

				id, created, err := stageAndPublish(context.Background(), svc, "golden-"+tc.hash,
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
	id, created, err := stageAndPublish(context.Background(), svc, "plain", strings.NewReader(content), false)
	require.NoError(t, err)
	require.Equal(t, "plain", id)
	require.True(t, created)
}

// panickingStore fails the test if anything reaches the temp store.
type panickingStore struct{ blob.Store }

func (panickingStore) Create(context.Context, string) (blob.Writer, error) {
	panic("temp store must not be used for an ineligible part")
}

// createErrStore is a copy-strategy blob store whose Create fails with anything
// but ErrExists, standing in for a transient backend failure.
type createErrStore struct {
	*storememory.Store
	err error
}

func (s createErrStore) Create(context.Context, string) (blob.Writer, error) {
	return nil, s.err
}

// TestCreateErrorFailsStore backs "a store failure is not permission to reuse a
// name": the caller records whatever id Store returns, so a failure to reach the
// blob store at all must fail the write rather than report the hash name.
func TestCreateErrorFailsStore(t *testing.T) {
	backendErr := errors.New("backend exploded")
	blobs := createErrStore{Store: storememory.New(), err: backendErr}
	temp := storememory.New()
	require.NotImplements(t, (*blob.RenameStore)(nil), blobs,
		"this case must exercise the copy strategy")

	svc, err := dedup.New(dedup.DefaultConfig(true), blobs, temp)
	require.NoError(t, err)

	content := strings.Repeat("m", 20000)
	id, created, err := stageAndPublish(context.Background(), svc, "create-fails", strings.NewReader(content), true)
	require.ErrorIs(t, err, backendErr, "the store error must reach the caller")
	require.Empty(t, id, "a failed create must not yield an id to record")
	require.False(t, created)

	require.Zero(t, blobs.Len(), "no blob may be published")
	require.Zero(t, temp.Len(), "the temp copy must be removed")
}

const rendezvousTimeout = 100 * time.Millisecond

// rendezvousStore is a concurrency-safe copy-strategy store whose Create holds
// the first caller until a second one arrives, so both writers reach the
// create-if-absent check together rather than occasionally running one after the
// other. Which one wins is decided by the store, not by the caller.
type rendezvousStore struct {
	*syncStore
	mu      sync.Mutex
	arrived int
	ready   chan struct{}
	once    sync.Once
}

func newRendezvousStore() *rendezvousStore {
	return &rendezvousStore{syncStore: newSyncStore(), ready: make(chan struct{})}
}

func (s *rendezvousStore) Create(ctx context.Context, path string) (blob.Writer, error) {
	s.mu.Lock()
	s.arrived++
	if s.arrived == 2 {
		s.once.Do(func() { close(s.ready) })
	}
	s.mu.Unlock()

	// Both writers resume together; the timeout only keeps a broken
	// implementation from hanging the test forever.
	select {
	case <-s.ready:
	case <-time.After(rendezvousTimeout):
	}
	return s.syncStore.Create(ctx, path)
}

// TestConcurrentCopyPublishCreatesOneObject forces both writers to reach Create
// for the same hash name at the same time. The name must be claimed once, both
// callers must get the same id, and exactly one must report that it created it.
func TestConcurrentCopyPublishCreatesOneObject(t *testing.T) {
	blobs := newRendezvousStore()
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
			ids[i], created[i], errs[i] = stageAndPublish(context.Background(), svc,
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

	require.Len(t, blobs.names(), 1, "the hash name must hold exactly one object")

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
			svc, err := dedup.New(dedup.DefaultConfig(true), storefs.NewTest(t, root), storefs.NewTest(t, ""))
			require.NoError(t, err)
			return svc
		}
		runConcurrent(t, newSvc(), newSvc(), storefs.NewTest(t, root))
	})

	// The copy strategy needs no lock of its own any more: the blob store
	// publishes a name only when a writer's Close succeeds, so two writers over
	// shared clients resolve the race inside the store. Both callers use
	// separate services and clients, which is the arrangement that would break
	// if the guarantee still lived in the service.
	t.Run("copy", func(t *testing.T) {
		clients := blobtest.NewClients(t, 2)
		newSvc := func(client blob.Store) dedup.Service {
			blobs := copyOnlyStore{Store: client}
			require.NotImplements(t, (*blob.RenameStore)(nil), blobs,
				"this case must exercise the copy strategy")
			svc, err := dedup.New(dedup.DefaultConfig(true), blobs, storememory.New())
			require.NoError(t, err)
			return svc
		}
		runConcurrent(t, newSvc(clients[0]), newSvc(clients[1]), clients[0])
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
			ids[i], created[i], errs[i] = stageAndPublish(context.Background(), svc,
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

// syncStore is a mutex-guarded in-memory blob.Store shaped like the real ones:
// Create claims nothing, Close publishes, and an existing name is reported with
// blob.ErrExists rather than replaced. The dedup package needs this because
// storememory is the production store, not a double that can be bent to a
// half-finished write.
type syncStore struct {
	mu    sync.Mutex
	blobs map[string][]byte
}

func newSyncStore() *syncStore {
	return &syncStore{blobs: make(map[string][]byte)}
}

func (s *syncStore) Create(_ context.Context, path string) (blob.Writer, error) {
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

// names returns the sorted names the store currently holds.
func (s *syncStore) names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.blobs))
	for name := range s.blobs {
		names = append(names, name)
	}
	return names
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
	if _, ok := w.store.blobs[w.path]; ok {
		return blob.ErrExists
	}
	w.store.blobs[w.path] = w.buf.Bytes()
	return nil
}

func (w *syncWriter) Abort() error {
	w.buf.Reset()
	return nil
}

// failingWriteStore is a copy-strategy blob store whose writer fails while the
// published name is being written. Nothing is registered until Close, so the
// destination must never appear at all.
type failingWriteStore struct {
	*storememory.Store
	created []string
}

func (s *failingWriteStore) Create(ctx context.Context, path string) (blob.Writer, error) {
	w, err := s.Store.Create(ctx, path)
	if err != nil {
		return nil, err
	}
	s.created = append(s.created, path)
	return failingWriter{w}, nil
}

type failingWriter struct{ blob.Writer }

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

// TestPublishCopyFailureLeavesNothingBehind forces the temp->blob publish copy
// to fail. The destination must not exist afterwards: the failed writer never
// reached Close, and copyTo must not fall back to deleting a name it does not own.
func TestPublishCopyFailureLeavesNothingBehind(t *testing.T) {
	blobs := &failingWriteStore{Store: storememory.New()}
	temp := storememory.New()
	require.NotImplements(t, (*blob.RenameStore)(nil), blobs,
		"this case must exercise the copy strategy")

	svc, err := dedup.New(dedup.DefaultConfig(true), blobs, temp)
	require.NoError(t, err)

	content := strings.Repeat("i", 20000)
	id, created, err := stageAndPublish(context.Background(), svc, "publish-fails", strings.NewReader(content), true)
	require.Error(t, err)
	require.Empty(t, id)
	require.False(t, created)

	require.Len(t, blobs.created, 1, "the publish copy must have attempted exactly one destination")
	dst := blobs.created[0]
	require.True(t, strings.HasPrefix(dst, "dedup/"), "dst %q must be the hash name", dst)

	_, err = blobs.Open(context.Background(), dst)
	require.True(t, blob.IsNotFound(err), "the failed publish must not leave %q behind", dst)
	require.Zero(t, temp.Len(), "the temp copy must be removed")
}

// closeFailingStore is a blob store whose destination writer writes normally but
// fails on Close, so nothing is published and no cleanup in the store is needed.
type closeFailingStore struct {
	*storememory.Store
	created []string
}

func (s *closeFailingStore) Create(ctx context.Context, path string) (blob.Writer, error) {
	w, err := s.Store.Create(ctx, path)
	if err != nil {
		return nil, err
	}
	s.created = append(s.created, path)
	return closeFailingWriter{w}, nil
}

type closeFailingWriter struct{ blob.Writer }

func (closeFailingWriter) Close() error { return errors.New("close failed") }

// TestCloseFailureFailsTheWrite covers storeDirect, the path the no-op and the
// ineligible-part write both use: a close failure must surface and must not
// publish anything.
func TestCloseFailureFailsTheWrite(t *testing.T) {
	blobs := &closeFailingStore{Store: storememory.New()}

	svc, err := dedup.New(dedup.Config{}, blobs, nil)
	require.NoError(t, err)

	id, created, err := stageAndPublish(context.Background(), svc, "close-fails", strings.NewReader("content"), true)
	require.ErrorContains(t, err, "close")
	require.Empty(t, id)
	require.False(t, created)

	_, err = blobs.Open(context.Background(), "close-fails")
	require.True(t, blob.IsNotFound(err), "a failed close must not publish the object")
}

// TestPublishCloseFailureFailsTheWrite covers copyTo's destination close
// handling, which is separate from storeDirect's. Deleting the destination would
// be wrong here: a failed Close publishes nothing, so there is nothing to remove
// and deleting could destroy a concurrent writer's object.
func TestPublishCloseFailureFailsTheWrite(t *testing.T) {
	blobs := &closeFailingStore{Store: storememory.New()}
	temp := storememory.New()
	require.NotImplements(t, (*blob.RenameStore)(nil), blobs,
		"this case must exercise the copy strategy")

	svc, err := dedup.New(dedup.DefaultConfig(true), blobs, temp)
	require.NoError(t, err)

	content := strings.Repeat("j", 20000)
	id, created, err := stageAndPublish(context.Background(), svc, "publish-close-fails", strings.NewReader(content), true)
	require.ErrorContains(t, err, "close")
	require.Empty(t, id)
	require.False(t, created)

	require.Len(t, blobs.created, 1, "the publish copy must have attempted exactly one destination")
	dst := blobs.created[0]
	_, err = blobs.Open(context.Background(), dst)
	require.True(t, blob.IsNotFound(err), "a failed close must not publish %q", dst)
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

// TestPublishSourceCloseFailureLeavesNothingBehind covers copyTo's source close
// handling: the destination write succeeds, but the temp read-closer fails. The
// object is already published at that point, so the write must still succeed —
// the temp store is transient and its leftover is the caller's to remove.
func TestPublishSourceCloseFailureLeavesNothingBehind(t *testing.T) {
	blobs := storememory.New()
	temp := closeErrReaderStore{storememory.New()}
	require.NotImplements(t, (*blob.RenameStore)(nil), blobs,
		"this case must exercise the copy strategy")

	svc, err := dedup.New(dedup.DefaultConfig(true), blobs, temp)
	require.NoError(t, err)

	content := strings.Repeat("k", 20000)
	id, created, err := stageAndPublish(context.Background(), svc, "source-close-fails", strings.NewReader(content), true)
	require.NoError(t, err, "an unreadable temp close must not fail a published write")
	require.True(t, created)
	require.True(t, strings.HasPrefix(id, "dedup/"), "id %q must live in the dedup namespace", id)
	require.Equal(t, content, readFrom(t, blobs, id))

	_, err = blobs.Open(context.Background(), "source-close-fails")
	require.True(t, blob.IsNotFound(err), "the generated name must not be left behind")
	require.Zero(t, temp.Len(), "the temp copy must be removed")
}

func TestDisabledConfigIsNoOp(t *testing.T) {
	blobs := storememory.New()
	temp := storememory.New()

	svc, err := dedup.New(dedup.Config{}, blobs, temp)
	require.NoError(t, err)

	for _, eligible := range []bool{false, true} {
		uniqueID := fmt.Sprintf("disabled-%t", eligible)
		id, created, err := stageAndPublish(context.Background(), svc, uniqueID,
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
	svc, err = dedup.New(dedup.DefaultConfig(true), storefs.NewTest(t, ""), nil)
	require.NoError(t, err)
	require.NotNil(t, svc)
}
