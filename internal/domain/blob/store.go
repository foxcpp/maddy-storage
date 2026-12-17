package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
)

var ErrNotFound = errors.New("no such object")

// ErrExists reports that a name is already taken. Nothing in this package
// overwrites: Create, Writer.Close and RenameStore.Rename all report a taken
// name with an error satisfying errors.Is(err, ErrExists).
var ErrExists = errors.New("object already exists")

// ErrPublicationUnknown reports that a store could not determine whether an
// object became visible. The object may already be committed and this writer
// may own it; callers must not infer that the name is free or delete it on
// this error alone.
var ErrPublicationUnknown = errors.New("publication outcome unknown")

// Writer is an object under construction. Nothing is reachable under the
// requested name until Close succeeds, so a failed or abandoned write never
// becomes visible to a reader and never displaces an object already there.
//
// Close may fail with an error satisfying errors.Is(err, ErrPublicationUnknown).
// The backend may already have made the complete object visible, so the name
// must not be treated as free and must not be deleted based on this outcome.
// Repeated Close and Abort calls are no-ops; Abort after Close removes nothing.
type Writer interface {
	io.WriteCloser

	// Abort discards everything written without publishing it. It is a no-op
	// after Close, and Close is a no-op after Abort.
	Abort() error
}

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
	// Create starts an object at path. The name stays free for as long as the
	// returned Writer is open: it becomes readable only when Close succeeds.
	// Create reports an error satisfying errors.Is(err, ErrExists) when path is
	// already taken, and never replaces an object that was published
	// concurrently. Close may report ErrPublicationUnknown when the outcome
	// cannot be confirmed; see Writer.
	Create(ctx context.Context, path string) (Writer, error)
	Open(ctx context.Context, path string) (io.ReadCloser, error)
	Delete(ctx context.Context, path string) error
}

type StubStore struct{}

func (s StubStore) Create(ctx context.Context, path string) (Writer, error) {
	return nil, fmt.Errorf("stub store used")
}

func (s StubStore) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("stub store used")
}

func (s StubStore) Delete(ctx context.Context, path string) error {
	return fmt.Errorf("stub store used")
}
