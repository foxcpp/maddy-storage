// Package memory implements process-local name-keyed locks.
package memory

import (
	"context"
	"sync"

	"github.com/foxcpp/maddy-storage/internal/domain/locker"
)

// Locker serializes access to each name within a process.
type Locker struct {
	mu    sync.Mutex
	gates map[string]*gate
}

type gate struct {
	ch   chan struct{}
	refs int
}

var _ locker.Locker = (*Locker)(nil)

func New() *Locker { return &Locker{gates: make(map[string]*gate)} }

func (l *Locker) Lock(ctx context.Context, name string) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Registration and deletion share a mutex so no caller can retain a gate
	// that has been removed and replaced by another gate for the same name.
	l.mu.Lock()
	g, ok := l.gates[name]
	if !ok {
		g = &gate{ch: make(chan struct{}, 1)}
		l.gates[name] = g
	}
	g.refs++
	l.mu.Unlock()

	select {
	case g.ch <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-g.ch
			l.drop(name, g)
			return nil, err
		}
	case <-ctx.Done():
		l.drop(name, g)
		return nil, ctx.Err()
	}
	var once sync.Once
	return func() error {
		once.Do(func() {
			<-g.ch
			l.drop(name, g)
		})
		return nil
	}, nil
}

func (l *Locker) drop(name string, g *gate) {
	l.mu.Lock()
	defer l.mu.Unlock()
	g.refs--
	if g.refs == 0 {
		delete(l.gates, name)
	}
}
