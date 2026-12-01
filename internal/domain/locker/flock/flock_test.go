//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package flock_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/locker/flock"
	"github.com/stretchr/testify/require"
)

func TestFlockHelper(t *testing.T) {
	if os.Getenv("LOCK_HELPER") != "1" {
		return
	}

	// Open locks directory.
	l, err := flock.New(os.Getenv("LOCK_DIR"))
	if err != nil {
		t.Fatal(err)
	}

	// Lock specified name.
	release, err := l.Lock(context.Background(), os.Getenv("LOCK_NAME"))
	if err != nil {
		t.Fatal(err)
	}

	// Wait for newline in stdin.
	fmt.Println("locked")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')

	// Unlock and exit.
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

type child struct {
	t     *testing.T
	cmd   *exec.Cmd
	stdin io.WriteCloser
	ready <-chan string
}

func lockFromOtherProcess(t *testing.T, dir, name string) *child {
	t.Helper()

	cmd := exec.Command(os.Args[0], "-test.run=^TestFlockHelper$")
	cmd.Env = append(os.Environ(), "LOCK_HELPER=1", "LOCK_DIR="+dir, "LOCK_NAME="+name)
	cmd.Stderr = os.Stderr

	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)

	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)

	require.NoError(t, cmd.Start())

	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		ready <- line
	}()
	c := &child{t: t, cmd: cmd, stdin: stdin, ready: ready}

	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	return c
}

func (c *child) release() {
	c.t.Helper()

	_, err := io.WriteString(c.stdin, "release\n")
	require.NoError(c.t, err)
}

func (c *child) waitLocked() {
	c.t.Helper()

	select {
	case line := <-c.ready:
		if line != "locked\n" {
			c.t.Fatalf("helper output %q", line)
		}
	case <-time.After(5 * time.Second):
		c.t.Fatal("helper did not acquire lock")
	}
}

func (c *child) waitLockTimeout() {
	c.t.Helper()

	select {
	case line := <-c.ready:
		c.t.Fatalf("second acquired while first holds lock: %q", line)
	case <-time.After(100 * time.Millisecond):
	}
}

func (c *child) kill() {
	c.t.Helper()

	require.NoError(c.t, c.cmd.Process.Kill())
	if err := c.cmd.Wait(); err != nil {
		c.t.Log("helper process wait:", err)
	}
}

func TestFlockExcludesAnotherGoroutine(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	l, err := flock.New(dir)
	require.NoError(t, err)

	release, err := l.Lock(t.Context(), "lock")
	require.NoError(t, err)

	ok := make(chan bool)
	go func() {
		locked, err := l.Lock(t.Context(), "lock")
		require.NoError(t, err)
		require.NoError(t, locked())
		ok <- true
	}()

	select {
	case <-ok:
		t.Fatal("second lock acquired")
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, release())

	select {
	case <-ok:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("second lock not acquired")
	}
}

func TestFlockNoAliasing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	l, err := flock.New(dir)
	require.NoError(t, err)

	release1, err := l.Lock(t.Context(), "lock1")
	require.NoError(t, err)

	release2, err := l.Lock(t.Context(), "lock2")
	require.NoError(t, err)

	require.NoError(t, release1())
	require.NoError(t, release2())
}

func TestFlockExcludesAnotherProcess(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	first := lockFromOtherProcess(t, dir, "one/name")
	first.waitLocked()

	second := lockFromOtherProcess(t, dir, "one/name")
	second.waitLockTimeout()

	first.release()

	second.waitLocked()
}

func TestFlockReleasesAfterProcessExit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	first := lockFromOtherProcess(t, dir, "ns/name")
	first.waitLocked()

	first.kill()

	second := lockFromOtherProcess(t, dir, "ns/name")
	second.waitLocked()
}

func TestFlockSanitizesUnsafeName(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "locks")

	l, err := flock.New(dir)
	if err != nil {
		t.Fatal(err)
	}

	release, err := l.Lock(t.Context(), "../../unsafe/name")
	require.NoError(t, err)

	_, err = os.ReadFile(filepath.Join(dir, "../../unsafe/name"))
	if err == nil {
		t.Fatal("helper did not sanitize unsafe name: file exists somehow")
	}

	require.NoError(t, release())
}

func TestFlockHonorsContextDeadline(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "locks")

	l, err := flock.New(dir)
	if err != nil {
		t.Fatal(err)
	}

	first := lockFromOtherProcess(t, dir, "lock")
	first.waitLocked()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if _, err := l.Lock(ctx, "lock"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}

	canceled, stop := context.WithCancel(context.Background())
	stop()

	if _, err := l.Lock(canceled, "free"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestFlockReleaseIdempotent(t *testing.T) {
	t.Parallel()

	l, err := flock.New(t.TempDir())
	require.NoError(t, err)

	release, err := l.Lock(context.Background(), "ns/name")
	require.NoError(t, err)
	require.NoError(t, release())

	other, err := l.Lock(context.Background(), "ns/name")
	require.NoError(t, err)
	defer other()

	require.NoError(t, release())

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := l.Lock(ctx, "ns/name"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}
