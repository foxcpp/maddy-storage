package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
)

var ErrNotFound = errors.New("no such object")

// ErrExists is reported by RenameStore.Rename when the destination name is
// already taken. Rename never overwrites.
var ErrExists = errors.New("object already exists")

// RenameStore is an optional extension of Store that can publish an object
// under a new name without overwriting an existing one. Stores that cannot
// offer that guarantee simply do not implement it.
type RenameStore interface {
	// Rename makes the object at oldName reachable as newName and then removes
	// oldName. If newName already exists, Rename returns an error satisfying
	// errors.Is(err, ErrExists) and leaves both objects untouched.
	Rename(ctx context.Context, oldName, newName string) error
}

// IsNotFound reports whether err means the object is absent. Store
// implementations signal this either with ErrNotFound or by passing the
// underlying filesystem error through, so both are accepted.
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

type Store interface {
	Create(ctx context.Context, path string) (io.WriteCloser, error)
	Open(ctx context.Context, path string) (io.ReadCloser, error)
	Delete(ctx context.Context, path string) error
}

type StubStore struct{}

func (s StubStore) Create(ctx context.Context, path string) (io.WriteCloser, error) {
	return nil, fmt.Errorf("stub store used")
}

func (s StubStore) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("stub store used")
}

func (s StubStore) Delete(ctx context.Context, path string) error {
	return fmt.Errorf("stub store used")
}
