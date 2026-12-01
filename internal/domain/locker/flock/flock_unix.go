//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package flock

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/locker"
	"golang.org/x/sys/unix"
)

// Locker uses persistent lock files in a directory shared by cooperating processes.
type Locker struct{ root *os.Root }

var _ locker.Locker = (*Locker)(nil)

// New creates the lock directory if necessary. It must not be writable by untrusted users.
func New(directory string) (*Locker, error) {
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}

	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, fmt.Errorf("open lock directory: %w", err)
	}

	return &Locker{root: root}, nil
}

func (l *Locker) safeFlatName(name string) (string, error) {
	// os.Root will take care of double-dot escapes.
	return url.PathEscape(name), nil
}

type fileLock struct {
	f         *os.File
	locked    bool
	closeOnce sync.Once
}

func (l *fileLock) TryLock(ctx context.Context) (bool, error) {
	err := unix.Flock(int(l.f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("try lock: %w", err)
	}

	select {
	case <-ctx.Done():
		return false, l.Close()
	default:
	}

	l.locked = true
	return true, nil
}

func (l *fileLock) Close() error {
	var err error

	l.closeOnce.Do(func() {
		var unlockErr error
		if l.locked {
			unlockErr = unix.Flock(int(l.f.Fd()), unix.LOCK_UN)
		}
		closeErr := l.f.Close()

		err = errors.Join(unlockErr, closeErr)
	})

	return err
}

func (l *Locker) Lock(ctx context.Context, name string) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	name, err := l.safeFlatName(name)
	if err != nil {
		return nil, err
	}

	f, err := l.root.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}

	lock := &fileLock{f: f}

	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return nil, err
		}

		locked, err := lock.TryLock(ctx)
		if err != nil {
			return nil, err
		}
		if locked {
			return lock.Close, nil
		}

		select {
		case <-ctx.Done():
			_ = lock.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
