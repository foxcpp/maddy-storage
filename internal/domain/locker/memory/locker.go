// Package memory implements process-local name-keyed locks.
package memory

import (
	"context"
	"sync"

	"github.com/foxcpp/maddy-storage/internal/domain/locker"
)

// Locker retains a gate for each name for the lifetime of the locker.
type Locker struct {
	gates sync.Map
}

var _ locker.Locker = (*Locker)(nil)

func New() *Locker { return &Locker{} }

func (l *Locker) Lock(ctx context.Context, name string) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	gate, _ := l.gates.LoadOrStore(name, make(chan struct{}, 1))
	ch := gate.(chan struct{})
	select {
	case ch <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-ch
			return nil, err
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() error {
		once.Do(func() { <-ch })
		return nil
	}, nil
}
