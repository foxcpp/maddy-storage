package memory_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
)

func TestLockerSameNameSerializes(t *testing.T) {
	l := memory.New()
	release, err := l.Lock(context.Background(), "ns/name")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	acquired := make(chan func() error, 1)
	go func() {
		r, err := l.Lock(context.Background(), "ns/name")
		if err == nil {
			acquired <- r
		}
	}()
	select {
	case <-acquired:
		t.Fatal("same name acquired while held")
	case <-time.After(50 * time.Millisecond):
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-acquired:
		if err := release(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		if _, err := l.Lock(ctx, "ns/name"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("second release unlocked new holder: %v", err)
		}
		if err := r(); err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not acquire after release")
	}
}

func TestLockerDifferentNamesProceed(t *testing.T) {
	l := memory.New()
	release, err := l.Lock(context.Background(), "one/name")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	other, err := l.Lock(ctx, "two/name")
	if err != nil {
		t.Fatal(err)
	}
	defer other()
}

func TestLockerHonorsContextDeadline(t *testing.T) {
	l := memory.New()
	release, err := l.Lock(context.Background(), "ns/name")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := l.Lock(ctx, "ns/name"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	canceled, stop := context.WithCancel(context.Background())
	stop()
	if _, err := l.Lock(canceled, "free"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}
