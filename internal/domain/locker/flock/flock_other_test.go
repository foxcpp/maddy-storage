//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris

package flock_test

import (
	"context"
	"errors"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/locker/flock"
)

func TestUnsupported(t *testing.T) {
	if _, err := flock.New(t.TempDir()); !errors.Is(err, flock.ErrUnsupported) {
		t.Fatalf("New: got %v, want ErrUnsupported", err)
	}
	var l flock.Locker
	if _, err := l.Lock(context.Background(), "name"); !errors.Is(err, flock.ErrUnsupported) {
		t.Fatalf("Lock: got %v, want ErrUnsupported", err)
	}
}
