package memory

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// Inspecting the gate registry is necessary to verify resource reclamation,
// which is not observable through the locking API.
func gateCount(l *Locker) int {
	count := 0
	l.gates.Range(func(_, _ any) bool { count++; return true })
	return count
}

func TestReclaimsIdleGates(t *testing.T) {
	l := New()
	for i := 0; i < 1000; i++ {
		release, err := l.Lock(context.Background(), fmt.Sprintf("ns/%d", i))
		if err != nil {
			t.Fatal(err)
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
	}
	if got := gateCount(l); got != 0 {
		t.Fatalf("idle gates retained: %d", got)
	}
}

func TestReclaimsGateAfterWaiterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New()
		release, err := l.Lock(context.Background(), "ns/name")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() { _, err := l.Lock(ctx, "ns/name"); result <- err }()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter: %v", err)
		}
		if got := gateCount(l); got != 1 {
			t.Fatalf("active gate count: %d", got)
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
		if got := gateCount(l); got != 0 {
			t.Fatalf("idle gate count: %d", got)
		}
	})
}

func TestWaiterCancellationRacesRelease(t *testing.T) {
	for i := 0; i < 200; i++ {
		synctest.Test(t, func(t *testing.T) {
			l := New()
			release, err := l.Lock(context.Background(), "ns/name")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			type result struct {
				release func() error
				err     error
			}
			resultCh := make(chan result, 1)
			go func() { r, err := l.Lock(ctx, "ns/name"); resultCh <- result{r, err} }()
			synctest.Wait()
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); cancel() }()
			go func() { defer wg.Done(); _ = release() }()
			wg.Wait()
			res := <-resultCh
			if res.err != nil && !errors.Is(res.err, context.Canceled) {
				t.Fatalf("waiter: %v", res.err)
			}
			if res.err == nil {
				if err := res.release(); err != nil {
					t.Fatal(err)
				}
			}
			if got := gateCount(l); got != 0 {
				t.Fatalf("idle gate count: %d", got)
			}
		})
	}
}

func TestWaiterKeepsGateRegistered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := New()
		first, err := l.Lock(context.Background(), "ns/name")
		if err != nil {
			t.Fatal(err)
		}
		acquired := make(chan func() error, 1)
		go func() {
			r, err := l.Lock(context.Background(), "ns/name")
			if err != nil {
				t.Error(err)
				return
			}
			acquired <- r
		}()
		synctest.Wait()
		if err := first(); err != nil {
			t.Fatal(err)
		}
		second := <-acquired

		var wg sync.WaitGroup
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); _ = first() }()
		}
		wg.Wait()
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() { _, err := l.Lock(ctx, "ns/name"); result <- err }()
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("new caller acquired while waiter holds gate: %v", err)
		default:
		}
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("third caller: %v", err)
		}
		if got := gateCount(l); got != 1 {
			t.Fatalf("active gate count: %d", got)
		}
		if err := second(); err != nil {
			t.Fatal(err)
		}
		if got := gateCount(l); got != 0 {
			t.Fatalf("idle gate count: %d", got)
		}
	})
}

func TestConcurrentGateLifecycle(t *testing.T) {
	l := New()
	const workers = 24
	const iterations = 500
	var active atomic.Int32
	var overlaps atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			for j := 0; j < iterations; j++ {
				ctx, cancel := context.WithCancel(context.Background())
				if (id+j)%3 == 0 {
					cancel()
				}
				release, err := l.Lock(ctx, "ns/shared")
				cancel()
				if errors.Is(err, context.Canceled) {
					continue
				}
				if err != nil {
					t.Errorf("Lock: %v", err)
					return
				}
				if active.Add(1) != 1 {
					overlaps.Add(1)
				}
				runtime.Gosched()
				active.Add(-1)
				if err := release(); err != nil {
					t.Errorf("release: %v", err)
					return
				}
				if err := release(); err != nil {
					t.Errorf("second release: %v", err)
					return
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if got := overlaps.Load(); got != 0 {
		t.Fatalf("overlapping holders: %d", got)
	}
	if got := gateCount(l); got != 0 {
		t.Fatalf("idle gates retained: %d", got)
	}
}
