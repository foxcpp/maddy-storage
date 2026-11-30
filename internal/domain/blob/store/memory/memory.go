package storememory

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"sync"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
)

type Store struct {
	mu    sync.Mutex
	Blobs map[string]*bytes.Buffer
}

func New() *Store {
	return &Store{
		Blobs: make(map[string]*bytes.Buffer),
	}
}

// Create stages a new object in memory. Nothing appears in Blobs until the
// returned Writer is closed successfully, so a failed write is never observable
// and two writers racing for one name produce exactly one object.
func (s *Store) Create(_ context.Context, path string) (blob.Writer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.Blobs[path]; ok {
		return nil, blob.ErrExists
	}
	return &bufferWriter{store: s, path: path}, nil
}

// bufferWriter fills its own buffer and publishes it into the map on Close. It
// mirrors the filesystem store: a name is only taken once the bytes are complete.
type bufferWriter struct {
	store *Store
	path  string

	mu   sync.Mutex
	buf  bytes.Buffer
	done bool
}

func (w *bufferWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.done {
		return 0, fs.ErrClosed
	}
	return w.buf.Write(p)
}

func (w *bufferWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.done {
		return nil
	}
	w.done = true

	w.store.mu.Lock()
	defer w.store.mu.Unlock()

	if _, ok := w.store.Blobs[w.path]; ok {
		return blob.ErrExists
	}
	buf := w.buf
	w.store.Blobs[w.path] = &buf
	return nil
}

func (w *bufferWriter) Abort() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.done = true
	w.buf = bytes.Buffer{}
	return nil
}

func (s *Store) Open(_ context.Context, path string) (io.ReadCloser, error) {
	s.mu.Lock()
	buf, ok := s.Blobs[path]
	s.mu.Unlock()

	if !ok {
		return nil, blob.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(buf.Bytes())), nil
}

func (s *Store) Delete(_ context.Context, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.Blobs, path)
	return nil
}

func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.Blobs)
}

func (s *Store) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()

	for k := range s.Blobs {
		delete(s.Blobs, k)
	}
}
