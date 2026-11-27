package utils

import (
	"net"
	"sync"
	"time"
)

// XXX: The synchronization and connection tracking here is only needed to let
// concurrency regression tests run under -race. The listener fields were
// previously accessed without synchronization from the accept loop and from
// Connect/Close, and nothing waited for session goroutines, so they could log
// through testing.T after the test finished.

type testListener struct {
	mu    sync.Mutex
	conns chan net.Conn
}

func (t *testListener) Connect() net.Conn {
	t.mu.Lock()
	ch := t.conns
	t.mu.Unlock()
	if ch == nil {
		panic("cannot create connections for closed listener")
	}

	c1, c2 := net.Pipe()
	ch <- c1
	return c2
}

func (t *testListener) Accept() (net.Conn, error) {
	t.mu.Lock()
	ch := t.conns
	t.mu.Unlock()
	if ch == nil {
		return nil, net.ErrClosed
	}

	conn, ok := <-ch
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}

func (t *testListener) Close() error {
	t.mu.Lock()
	if t.conns == nil {
		t.mu.Unlock()
		return nil
	}
	close(t.conns)
	t.conns = nil
	t.mu.Unlock()
	return nil
}

func (t *testListener) Addr() net.Addr {
	return &net.TCPAddr{
		IP:   net.IPv4(127, 0, 0, 1),
		Port: 143,
	}
}

func TestListener() (net.Listener, func() net.Conn) {
	l := &testListener{
		conns: make(chan net.Conn, 1),
	}
	return l, l.Connect
}

// trackingListener counts accepted connections that have not been closed yet,
// so a test can wait for the server's per-connection goroutines to finish.
type trackingListener struct {
	net.Listener

	live sync.WaitGroup
}

func trackListener(l net.Listener) *trackingListener {
	return &trackingListener{Listener: l}
}

func (l *trackingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}

	l.live.Add(1)
	return &trackedConn{Conn: conn, done: l.live.Done}, nil
}

// WaitConns waits for the server to close all accepted connections. It gives up
// after timeout so that a stuck connection cannot hang the test cleanup.
func (l *trackingListener) WaitConns(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		l.live.Wait()
		close(done)
	}()

	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

type trackedConn struct {
	net.Conn
	once sync.Once
	done func()
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.done)
	return err
}
