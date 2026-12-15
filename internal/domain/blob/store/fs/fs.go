package storefs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"go.uber.org/zap"
)

type Dir struct {
	root *os.Root
}

func New(path string) (blob.Store, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}

	return Dir{root: root}, nil
}

func NewTest(t *testing.T, name string) blob.Store {
	t.Helper()

	if name == "" {
		name = t.TempDir()
	}

	st, err := New(name)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func (d Dir) Path() string {
	return d.root.Name()
}

func (d Dir) createTemp(prefix string) (*os.File, error) {
	try := 0
	for {
		random := strconv.FormatUint(rand.Uint64(), 10)

		name := prefix + random
		f, err := d.root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if os.IsExist(err) {
			if try++; try < 10000 {
				continue
			}
			return nil, fmt.Errorf("createTemp: %w", err)
		}
		return f, err
	}
}

func (d Dir) Create(ctx context.Context, path string) (blob.Writer, error) {
	fsPath := filepath.FromSlash(path)

	if filepath.Dir(path) != "." {
		if err := d.root.MkdirAll(filepath.Dir(fsPath), 0777); err != nil {
			return nil, fmt.Errorf("failed to create parent directory: %w", err)
		}
	}

	// Failing fast keeps a caller that only wants to adopt an existing object
	// from staging and copying bytes for nothing. It is not the guarantee
	// itself: a name published between this check and Close is still caught by
	// the link below.
	if _, err := d.root.Lstat(fsPath); err == nil {
		return nil, blob.ErrExists
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("failed to stat %s: %w", path, err)
	}

	f, err := d.createTemp("." + filepath.Base(fsPath) + ".tmp-")
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary file: %w", err)
	}

	// filepath.Base so d.root.Link will not reject absolute path
	return &fileWriter{file: f, root: d.root, tempPath: filepath.Base(f.Name()), path: fsPath}, nil
}

// fileWriter stages an object in a temporary file and publishes it by linking
// that file into place on Close. Nothing is visible under the requested name
// until then, so a partial or abandoned write can never be read, and an object
// published concurrently is never replaced.
type fileWriter struct {
	mu       sync.Mutex
	root     *os.Root
	file     *os.File
	tempPath string
	path     string
	done     bool
}

func (w *fileWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.done {
		return 0, fs.ErrClosed
	}
	return w.file.Write(p)
}

// Close publishes the object. A name already taken is reported as ErrExists and
// leaves the existing object untouched.
func (w *fileWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.finish(false)
}

// Abort discards the write. The destination is never touched, so an object
// published by someone else in the meantime survives.
func (w *fileWriter) Abort() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.finish(true)
}

func (w *fileWriter) finish(discard bool) error {
	if w.done {
		return nil
	}
	w.done = true

	if !discard {
		if err := syncFD(w.file); err != nil {
			return err
		}
	}

	closeErr := w.file.Close()

	if discard || closeErr != nil {
		_ = w.root.Remove(w.tempPath)
		return closeErr
	}

	defer func() {
		if err := w.root.Remove(w.tempPath); err != nil {
			contextlib.Logger(context.TODO()).Error("failed to unlink temporary path", zap.Error(err))
		}
	}()

	// os.Link creates the destination only if it is free; os.Rename would
	// replace it. Removing the temporary file afterwards leaves the published
	// object with a single link.
	err := w.root.Link(w.tempPath, w.path)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return blob.ErrExists
		}
		return err
	}

	return nil
}

func (d Dir) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	return d.root.Open(filepath.FromSlash(path))
}

func (d Dir) Delete(ctx context.Context, path string) error {
	return d.root.Remove(filepath.FromSlash(path))
}

func (d Dir) Rename(ctx context.Context, oldName, newName string) error {
	oldPath := filepath.FromSlash(oldName)
	newPath := filepath.FromSlash(newName)

	if err := d.root.MkdirAll(filepath.Dir(newPath), 0777); err != nil {
		return fmt.Errorf("failed to create parent directory: %w", err)
	}

	// os.Rename would happily replace an existing destination. Linking creates
	// the new name only if it is free, which is the publication guarantee the
	// deduplicating store depends on; removing the old name then leaves one link.
	if err := d.root.Link(oldPath, newPath); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return blob.ErrExists
		}
		return fmt.Errorf("link %s -> %s: %w", oldName, newName, err)
	}

	if err := d.root.Remove(oldPath); err != nil {
		return fmt.Errorf("remove %s: %w", oldName, err)
	}

	return nil
}
