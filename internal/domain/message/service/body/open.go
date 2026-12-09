// Package body renders stored message parts back to their MIME form and opens
// their stored bytes, and stages new messages into the blob store.
//
// It is scoped to one message: the renderer never resolves a folder path or a
// message ID, it only works on the parts and buffers handed to it.
package body

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
)

// BlobOpener is the subset of blob.Store the renderer needs: rendering only
// reads existing external part bodies, so it never creates or deletes one.
type BlobOpener interface {
	Open(ctx context.Context, path string) (io.ReadCloser, error)
}

// Renderer reads stored part bodies and writes them out as MIME.
type Renderer struct {
	blobStore BlobOpener
	codec     *compress.Codec
}

// NewRenderer returns a renderer that reads stored bodies from blobStore and
// decodes them with codec.
func NewRenderer(blobStore BlobOpener, codec *compress.Codec) *Renderer {
	return &Renderer{
		blobStore: blobStore,
		codec:     codec,
	}
}

type readCloser struct {
	io.Reader
	io.Closer
}

// closerFunc adapts a function to io.Closer, so a decoder and a blob reader can
// be closed together.
type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// Open returns the stored bytes of part, decoding them if they are compressed.
//
// Both the inline bytes and the external blob are concatenated, matching how a
// part is stored across the two. The caller must close the reader.
func (r *Renderer) Open(ctx context.Context, part *message.Part) (rc io.ReadCloser, err error) {
	var reader io.Reader = bytes.NewReader(part.Inline)

	var inlineR io.Closer
	if len(part.Inline) != 0 && !part.Compression.IsNoop() {
		var decoded io.ReadCloser
		decoded, err = r.codec.Read(part.Compression, reader)
		if err != nil {
			return nil, fmt.Errorf("decode inline part %v: %w", part.Path, err)
		}
		defer func() {
			if err != nil {
				_ = inlineR.Close()
			}
		}()

		inlineR = decoded
		reader = decoded
	}

	var blobR, decodedBlobR io.Closer
	if part.ExternalBlobID != "" {
		var opened io.ReadCloser
		opened, err = r.blobStore.Open(ctx, part.ExternalBlobID)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: fmt.Errorf("writePart: failed to open blob: %w", err)}
		}
		blobR = opened
		defer func() {
			if err != nil {
				_ = blobR.Close()
			}
		}()

		if !part.Compression.IsNoop() {
			var decoded io.ReadCloser
			decoded, err = r.codec.Read(part.Compression, opened)
			if err != nil {
				return nil, fmt.Errorf("decode inline part %v: %w", part.Path, err)
			}
			decodedBlobR = decoded
			defer func() {
				if err != nil {
					_ = decodedBlobR.Close()
				}
			}()

			reader = io.MultiReader(reader, decoded)
		} else {
			reader = io.MultiReader(reader, opened)
		}
	}

	// Closing the decoder returns a zstd decoder to its pool, so it must not be
	// skipped when the blob reader is also closed.
	rc = readCloser{
		Reader: reader,
		Closer: closerFunc(func() error {
			var (
				inlineRErr      error
				blobRErr        error
				decodedBlobRErr error
			)
			if inlineR != nil {
				inlineRErr = inlineR.Close()
			}
			if blobR != nil {
				blobRErr = blobR.Close()
			}
			if decodedBlobR != nil {
				decodedBlobRErr = decodedBlobR.Close()
			}
			return errors.Join(inlineRErr, blobRErr, decodedBlobRErr)
		}),
	}
	return rc, nil
}
