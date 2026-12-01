//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris

package flock

import (
	"context"

	"github.com/foxcpp/maddy-storage/internal/domain/locker"
)

type Locker struct{}

var _ locker.Locker = (*Locker)(nil)

func New(directory string) (*Locker, error) { return nil, ErrUnsupported }

func (l *Locker) Lock(ctx context.Context, name string) (func() error, error) {
	return nil, ErrUnsupported
}
