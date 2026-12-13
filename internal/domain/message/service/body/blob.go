package body

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"runtime/trace"
	"strconv"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"go.uber.org/zap"
)

const (
	defaultInlineMaxPartSize   = 8192            // 8 KiB
	defaultMemoryBufferMaxSize = 1 * 1024 * 1024 // 1 MiB
	defaultMaxPartNesting      = 10
	defaultMaxEpilogueSize     = 1024 // 1 KiB
)

// Config carries the limits the staging path applies to a written message.
type Config struct {
	InlineMaxPartSize   int
	MemoryBufferMaxSize int64
	MaxPartNesting      int

	// MaxEpilogueSize bounds how many octets of a multipart epilogue are kept
	// in ContentPartData.Epilogue. Octets past the cap are discarded and the
	// write still succeeds with a warning.
	MaxEpilogueSize int

	// Do not store messages that fail parsing as raw one-part messages.
	DisableRawStore bool

	// Deduplicate controls content-addressed storage of external parts.
	Deduplicate dedup.Config
}

// withDefaults fills every unset limit with its package default. It is
// idempotent, so a caller that already defaulted its own configuration can
// project it again without changing the result.
func (c Config) withDefaults() Config {
	if c.InlineMaxPartSize == 0 {
		c.InlineMaxPartSize = defaultInlineMaxPartSize
	}
	if c.MemoryBufferMaxSize == 0 {
		c.MemoryBufferMaxSize = defaultMemoryBufferMaxSize
	}
	if c.MaxPartNesting == 0 {
		c.MaxPartNesting = defaultMaxPartNesting
	}
	if c.MaxEpilogueSize == 0 {
		c.MaxEpilogueSize = defaultMaxEpilogueSize
	}
	return c
}

// Buffer holds the raw octets of a message being staged. A caller may open it
// more than once; every reader starts at the beginning.
type Buffer interface {
	Open(ctx context.Context) (io.ReadCloser, error)
	ReadBytes(ctx context.Context) ([]byte, error)
	Len() int
	Close() error
}

type memReader struct{ *bytes.Reader }

func (memReader) Close() error { return nil }

type memoryBuffer struct {
	buf bytes.Buffer
	len int
}

func (b memoryBuffer) Open(ctx context.Context) (io.ReadCloser, error) {
	return memReader{Reader: bytes.NewReader(b.buf.Bytes())}, nil
}

func (b memoryBuffer) ReadBytes(ctx context.Context) ([]byte, error) {
	return b.buf.Bytes(), nil
}

func (b memoryBuffer) Len() int {
	return b.len
}

func (b memoryBuffer) Close() error {
	return nil
}

type storeBuffer struct {
	len      int
	store    blob.Store
	storeKey string
}

func (b storeBuffer) Open(ctx context.Context) (io.ReadCloser, error) {
	return b.store.Open(ctx, b.storeKey)
}

func (b storeBuffer) ReadBytes(ctx context.Context) ([]byte, error) {
	r, err := b.store.Open(ctx, b.storeKey)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func (b storeBuffer) Len() int {
	return b.len
}

func (b storeBuffer) Close() error {
	return b.store.Delete(context.Background(), b.storeKey)
}

// Buffer copies mime into the temp store, or into memory when size fits
// cfg.MemoryBufferMaxSize. The returned Buffer owns its bytes until Close.
func (s *Stager) Buffer(ctx context.Context, accountID uuid.UUID, size int64, mime io.Reader) (b Buffer, err error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.tempBuffer").End()

	log := contextlib.Logger(ctx)

	if size <= s.cfg.MemoryBufferMaxSize {
		buf := bytes.Buffer{}
		buf.Grow(int(size))

		if _, err := io.Copy(&buf, mime); err != nil {
			return nil, fmt.Errorf("copy into memory: %w", err)
		}
		log.Debug("message temporary buffer is in memory", zap.Int64("size", size))
		return memoryBuffer{buf: buf, len: buf.Len()}, nil
	}

	key := accountID.String() + "_temp_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	w, err := s.tempStore.Create(ctx, key)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("create temp buffer: %w", err)}
	}

	size, err = io.Copy(w, mime)
	if err != nil {
		// Abort discards the staged bytes; a failed client read must not leave a
		// truncated buffer behind, and nothing was published, so there is no
		// deletion to fail.
		if aerr := w.Abort(); aerr != nil {
			log.Error("failed to abort temporary store buffer", zap.Error(aerr), zap.String("key", key))
		}
		// no wrapping, there may be both internal (store write) and client I/O errors.
		return nil, fmt.Errorf("copy into temp buffer: %w", err)
	}

	// Nothing is readable under key until Close publishes it, so the buffer a
	// caller gets back is always complete.
	if err := w.Close(); err != nil {
		derr := s.tempStore.Delete(ctx, key)
		if derr != nil {
			log.Error("failed to delete temporary store buffer", zap.Error(derr), zap.String("key", key))
		}
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("close temp buffer: %w", err)}
	}

	log.Debug("message temporary buffer in temp store", zap.Int64("size", size), zap.String("key", key))

	return storeBuffer{
		len:      int(size),
		store:    s.tempStore,
		storeKey: key,
	}, nil
}
