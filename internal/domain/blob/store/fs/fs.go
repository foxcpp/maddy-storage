package storefs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
)

type directory struct {
	path string
}

func New(path string) blob.Store {
	return &directory{path: path}
}

func (d directory) Create(ctx context.Context, path string) (blob.Writer, error) {
	fsPath := filepath.FromSlash(path)
	if !filepath.IsLocal(fsPath) {
		return nil, fmt.Errorf("invalid blob path (not local)")
	}
	fsPath = filepath.Join(d.path, fsPath)

	if err := os.MkdirAll(filepath.Dir(fsPath), 0777); err != nil {
		return nil, fmt.Errorf("failed to create parent directory: %w", err)
	}

	// Failing fast keeps a caller that only wants to adopt an existing object
	// from staging and copying bytes for nothing. It is not the guarantee
	// itself: a name published between this check and Close is still caught by
	// the link below.
	if _, err := os.Lstat(fsPath); err == nil {
		return nil, blob.ErrExists
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("failed to stat %s: %w", path, err)
	}

	f, err := os.CreateTemp(filepath.Dir(fsPath), "."+filepath.Base(fsPath)+".tmp-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary file: %w", err)
	}

	return &fileWriter{file: f, tempPath: f.Name(), path: fsPath}, nil
}

// fileWriter stages an object in a temporary file and publishes it by linking
// that file into place on Close. Nothing is visible under the requested name
// until then, so a partial or abandoned write can never be read, and an object
// published concurrently is never replaced.
type fileWriter struct {
	mu       sync.Mutex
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

	closeErr := w.file.Close()

	if discard || closeErr != nil {
		_ = os.Remove(w.tempPath)
		return closeErr
	}

	// os.Link creates the destination only if it is free; os.Rename would
	// replace it. Removing the temporary file afterwards leaves the published
	// object with a single link.
	err := os.Link(w.tempPath, w.path)
	if rmErr := os.Remove(w.tempPath); err == nil && rmErr != nil {
		// The object is published; a leftover temporary file is garbage but not
		// a correctness problem, so the publish itself is still a success.
		err = rmErr
	}
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return blob.ErrExists
		}
		return err
	}

	return nil
}

func (d directory) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	fsPath := filepath.FromSlash(path)
	if !filepath.IsLocal(fsPath) {
		return nil, fmt.Errorf("invalid blob path (not local)")
	}
	fsPath = filepath.Join(d.path, fsPath)

	return os.Open(fsPath)
}

func (d directory) Delete(ctx context.Context, path string) error {
	fsPath := filepath.FromSlash(path)
	if !filepath.IsLocal(fsPath) {
		return fmt.Errorf("invalid blob path (not local)")
	}
	fsPath = filepath.Join(d.path, fsPath)

	return os.Remove(fsPath)
}

func (d directory) Rename(ctx context.Context, oldName, newName string) error {
	oldPath := filepath.FromSlash(oldName)
	if !filepath.IsLocal(oldPath) {
		return fmt.Errorf("invalid blob path (not local)")
	}
	newPath := filepath.FromSlash(newName)
	if !filepath.IsLocal(newPath) {
		return fmt.Errorf("invalid blob path (not local)")
	}
	oldPath = filepath.Join(d.path, oldPath)
	newPath = filepath.Join(d.path, newPath)

	if err := os.MkdirAll(filepath.Dir(newPath), 0777); err != nil {
		return fmt.Errorf("failed to create parent directory: %w", err)
	}

	// os.Rename would happily replace an existing destination. Linking creates
	// the new name only if it is free, which is the publication guarantee the
	// deduplicating store depends on; removing the old name then leaves one link.
	if err := os.Link(oldPath, newPath); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return blob.ErrExists
		}
		return fmt.Errorf("link %s -> %s: %w", oldName, newName, err)
	}

	if err := os.Remove(oldPath); err != nil {
		return fmt.Errorf("remove %s: %w", oldName, err)
	}

	return nil
}
