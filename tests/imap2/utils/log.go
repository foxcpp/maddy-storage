package utils

import (
	"bytes"
	"sync"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// bufferedLogger returns a logger that collects the output and writes it to t
// only from the test goroutine, on cleanup.
//
// Server-side goroutines outlive the code of the test: the IMAP server closes
// a connection and finishes the session asynchronously, and the session logs
// while doing so. Logging through testing.T from those goroutines races with
// the test finishing (and is a no-op at best, a panic at worst). Buffering
// keeps the log content without touching testing.T from the wrong goroutine.
func bufferedLogger(t *testing.T) *zap.Logger {
	w := &bufferedLogWriter{}
	encoder := zapcore.NewConsoleEncoder(zap.NewDevelopmentEncoderConfig())
	core := zapcore.NewCore(encoder, zapcore.AddSync(w), zapcore.DebugLevel)

	t.Cleanup(func() {
		if b := w.take(); len(b) > 0 {
			t.Log("\n" + string(b))
		}
	})

	return zap.New(core)
}

type bufferedLogWriter struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	truncated bool
}

// maxBufferedLogBytes caps the memory used by the buffer. Test logs are
// debug-level SQL dumps; a runaway test should not exhaust memory or produce a
// single unreadable t.Log line.
const maxBufferedLogBytes = 4 << 20

func (w *bufferedLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.truncated || w.buf.Len()+len(p) > maxBufferedLogBytes {
		w.truncated = true
		return len(p), nil
	}
	return w.buf.Write(p)
}

func (w *bufferedLogWriter) take() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	b := w.buf.Bytes()
	if w.truncated {
		b = append(b, "\n[log truncated: output exceeded buffer limit]\n"...)
	}
	w.buf = bytes.Buffer{}
	return b
}
