package storefs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
)

type directory struct {
	path string
}

func New(path string) blob.Store {
	return &directory{path: path}
}

func (d directory) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	fsPath := filepath.FromSlash(path)
	if !filepath.IsLocal(fsPath) {
		return nil, fmt.Errorf("invalid blob path (not local)")
	}
	fsPath = filepath.Join(d.path, fsPath)

	if err := os.MkdirAll(filepath.Dir(fsPath), 0777); err != nil {
		return nil, fmt.Errorf("failed to create parent directory: %w", err)
	}

	return os.Create(fsPath)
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
