// Package compress encodes and decodes message part bodies.
package compress

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"

	"github.com/klauspost/compress/lzw"
	"github.com/klauspost/compress/zstd"
)

// Algorithm selects the codec used for newly written part bodies.
//
// The zero value, AlgorithmNone, disables compression: bodies are stored and
// read verbatim.
type Algorithm string

const (
	AlgorithmNone Algorithm = ""
	AlgorithmZstd Algorithm = "zstd"
	AlgorithmLZW  Algorithm = "lzw"
)

// lzwLitWidth is the literal width used for both encoding and decoding; a
// mismatch silently decodes garbage instead of failing.
const lzwLitWidth = 8

// errClosed is returned by a Write or Read wrapper used after it was closed.
var errClosed = errors.New("compress: used after Close")

// Info records how a stored part body was encoded.
//
// The zero value means the body is stored verbatim. Info is persisted with the
// body, so reading it back never depends on the current configuration.
type Info struct {
	Algorithm Algorithm `json:"algorithm,omitempty"`
}

func (i Info) IsNoop() bool {
	return i.Algorithm == AlgorithmNone
}

// Config controls the codec.
//
// The zero value stores bodies verbatim. ZstdDicts decode previously encoded
// bodies, and encode new ones with the last dictionary in the slice. Because
// Info is stored alongside each body, the dictionary set is add-only across
// restarts: removing a dictionary makes bodies encoded with it unreadable.
type Config struct {
	Algorithm Algorithm
	ZstdLevel int
	ZstdDicts [][]byte
}

// Codec encodes and decodes part bodies. It is safe for concurrent use.
type Codec struct {
	cfg  Config
	info Info

	zstdEncoders chan *zstd.Encoder
	zstdDecoders chan *zstd.Decoder
	zstdDecOpts  []zstd.DOption
}

// New validates cfg and builds the codec pools.
//
// Dictionaries are validated here, at startup, rather than on first use: an
// unusable dictionary fails construction.
func New(cfg Config) (*Codec, error) {
	switch cfg.Algorithm {
	case AlgorithmNone, AlgorithmZstd, AlgorithmLZW:
	default:
		return nil, fmt.Errorf("compress: unknown algorithm %q", cfg.Algorithm)
	}

	c := &Codec{cfg: cfg}
	if cfg.Algorithm != AlgorithmNone {
		c.info = Info{Algorithm: cfg.Algorithm}
	}

	// Built for every algorithm: it validates the dictionaries, decodes bodies
	// written by a previous configuration, and is what lets a disabled codec
	// still read compressed parts.
	c.zstdDecOpts = []zstd.DOption{
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderDicts(cfg.ZstdDicts...),
	}
	c.zstdDecoders = make(chan *zstd.Decoder, poolSize())
	for i := 0; i < cap(c.zstdDecoders); i++ {
		dec, err := zstd.NewReader(nil, c.zstdDecOpts...)
		if err != nil {
			return nil, fmt.Errorf("compress: init zstd decoder: %w", err)
		}

		c.zstdDecoders <- dec
	}

	if cfg.Algorithm != AlgorithmZstd {
		return c, nil
	}

	c.zstdEncoders = make(chan *zstd.Encoder, poolSize())
	for i := 0; i < cap(c.zstdEncoders); i++ {
		enc, err := zstd.NewWriter(nil, c.encoderOpts()...)
		if err != nil {
			return nil, fmt.Errorf("compress: init zstd encoder: %w", err)
		}

		c.zstdEncoders <- enc
	}

	return c, nil
}

// poolSize bounds the number of reusable encoders and decoders held by a codec.
func poolSize() int {
	return min(runtime.GOMAXPROCS(0), 4)
}

func (c *Codec) encoderOpts() []zstd.EOption {
	opts := []zstd.EOption{zstd.WithEncoderConcurrency(1)}
	if c.cfg.ZstdLevel != 0 {
		opts = append(opts, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(c.cfg.ZstdLevel)))
	}
	for _, dict := range c.cfg.ZstdDicts {
		opts = append(opts, zstd.WithEncoderDict(dict))
	}

	return opts
}

// Info returns what a body written by this codec records.
func (c *Codec) Info() Info {
	return c.info
}

func (c *Codec) IsNoop() bool {
	return c.info.Algorithm == AlgorithmNone
}

// Write returns a writer that encodes the body written to it into w. Closing
// the returned writer is required to flush the stream.
func (c *Codec) Write(w io.Writer) (io.WriteCloser, error) {
	switch c.cfg.Algorithm {
	case AlgorithmNone:
		return nopWriteCloser{w}, nil
	case AlgorithmZstd:
		enc, err := c.takeEncoder()
		if err != nil {
			return nil, err
		}
		enc.Reset(w)

		return &zstdWriter{codec: c, enc: enc}, nil
	case AlgorithmLZW:
		return lzw.NewWriter(w, lzw.MSB, lzwLitWidth), nil
	}

	// Unreachable: New rejected every other algorithm.
	return nil, fmt.Errorf("compress: unsupported algorithm %q", c.cfg.Algorithm)
}

// Read returns a reader that decodes a body stored according to info.
func (c *Codec) Read(info Info, r io.Reader) (io.ReadCloser, error) {
	switch info.Algorithm {
	case AlgorithmNone:
		return io.NopCloser(r), nil
	case AlgorithmZstd:
		dec, err := c.takeDecoder()
		if err != nil {
			return nil, err
		}
		if err := dec.Reset(r); err != nil {
			c.putDecoder(dec)

			return nil, fmt.Errorf("compress: reset zstd decoder: %w", err)
		}

		return &zstdReader{codec: c, dec: dec}, nil
	case AlgorithmLZW:
		return lzw.NewReader(r, lzw.MSB, lzwLitWidth), nil
	}

	return nil, fmt.Errorf("compress: unsupported algorithm %q", info.Algorithm)
}

// WriteBytes encodes src and returns the stored form. An empty src is stored
// as is, so a zero-length body occupies no space.
func (c *Codec) WriteBytes(src []byte) ([]byte, error) {
	if c.cfg.Algorithm == AlgorithmNone || len(src) == 0 {
		return src, nil
	}

	var buf bytes.Buffer

	w, err := c.Write(&buf)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(src); err != nil {
		_ = w.Close()

		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

// ReadBytes decodes a body stored according to info.
func (c *Codec) ReadBytes(info Info, src []byte) ([]byte, error) {
	// WriteBytes never emits a frame for an empty body, so an empty stored body
	// is an empty body rather than a truncated frame.
	if info.Algorithm == AlgorithmNone || len(src) == 0 {
		return src, nil
	}

	r, err := c.Read(info, bytes.NewReader(src))
	if err != nil {
		return nil, err
	}

	out, err := io.ReadAll(r)
	if err != nil {
		_ = r.Close()

		return nil, err
	}
	if err := r.Close(); err != nil {
		return nil, err
	}

	return out, nil
}

// takeEncoder returns a pooled encoder, or a fresh one when the pool is empty:
// a burst of writers must not block behind the pool.
func (c *Codec) takeEncoder() (*zstd.Encoder, error) {
	select {
	case enc := <-c.zstdEncoders:
		return enc, nil
	default:
		// Same options as the pool, so a fresh encoder behaves identically.
		// Dropping it when the pool refills just keeps the pool bounded.
		enc, err := zstd.NewWriter(nil, c.encoderOpts()...)
		if err != nil {
			return nil, fmt.Errorf("compress: create zstd encoder: %w", err)
		}

		return enc, nil
	}
}

// putEncoder returns an encoder to the pool, dropping it when the pool is full.
func (c *Codec) putEncoder(enc *zstd.Encoder) {
	select {
	case c.zstdEncoders <- enc:
	default:
	}
}

func (c *Codec) takeDecoder() (*zstd.Decoder, error) {
	select {
	case dec := <-c.zstdDecoders:
		return dec, nil
	default:
		dec, err := zstd.NewReader(nil, c.zstdDecOpts...)
		if err != nil {
			return nil, fmt.Errorf("compress: create zstd decoder: %w", err)
		}

		return dec, nil
	}
}

// putDecoder returns a decoder to the pool, dropping it when the pool is full.
func (c *Codec) putDecoder(dec *zstd.Decoder) {
	select {
	case c.zstdDecoders <- dec:
	default:
	}
}

// nopWriteCloser adapts a plain Writer to io.WriteCloser.
type nopWriteCloser struct {
	io.Writer
}

func (nopWriteCloser) Close() error { return nil }

// zstdWriter encodes into the caller's writer and returns the encoder to the
// pool on Close.
type zstdWriter struct {
	codec *Codec
	enc   *zstd.Encoder
}

func (w *zstdWriter) Write(p []byte) (int, error) {
	if w.enc == nil {
		return 0, errClosed
	}

	return w.enc.Write(p)
}

func (w *zstdWriter) Close() error {
	if w.enc == nil {
		return nil
	}

	enc := w.enc
	w.enc = nil

	err := enc.Close()

	// Drop the reference to the caller's writer so nothing writes to it after
	// Close returns. A failed Close leaves the encoder unusable, so it is not
	// returned to the pool.
	enc.Reset(io.Discard)
	if err == nil {
		w.codec.putEncoder(enc)
	}

	return err
}

// zstdReader decodes from the caller's reader and returns the decoder to the
// pool on Close.
type zstdReader struct {
	codec *Codec
	dec   *zstd.Decoder
}

func (r *zstdReader) Read(p []byte) (int, error) {
	if r.dec == nil {
		return 0, errClosed
	}

	return r.dec.Read(p)
}

func (r *zstdReader) Close() error {
	if r.dec == nil {
		return nil
	}

	dec := r.dec
	r.dec = nil

	// Documented way to release the reader without closing the decoder.
	_ = dec.Reset(nil)
	r.codec.putDecoder(dec)

	return nil
}
