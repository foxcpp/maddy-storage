package dedup

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
)

// Staged holds private content until it is published or discarded.
type Staged interface {
	ID() string
	IsDeduplicated() bool
	Publish(ctx context.Context) (created bool, err error)
	Discard() error
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p)
	if cerr := r.ctx.Err(); cerr != nil {
		return 0, cerr
	}
	return n, err
}

func copyContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	n, err := io.Copy(dst, contextReader{ctx: ctx, r: src})
	if err == nil {
		err = ctx.Err()
	}
	return n, err
}

type stagedBlob struct {
	id       string
	uniqueID string
	dedup    bool
	writer   blob.Writer
	store    *store

	cleanupCtx context.Context
}

func (s *stagedBlob) ID() string { return s.id }

func (s *stagedBlob) IsDeduplicated() bool { return s.dedup }

func (s *stagedBlob) Discard() error {
	if s.writer != nil {
		w := s.writer
		s.writer = nil
		return w.Abort()
	}
	if s.store != nil {
		d := s.store
		s.store = nil
		if d.rename != nil {
			return d.blobStore.Delete(s.cleanupCtx, s.uniqueID)
		}
		return d.tempStore.Delete(s.cleanupCtx, s.uniqueID)
	}
	return nil
}

func (s *stagedBlob) Publish(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		if derr := s.Discard(); derr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: discard: %w", derr))
		}
		return false, err
	}
	if s.writer != nil {
		w := s.writer
		s.writer = nil
		if err := w.Close(); err != nil {
			return false, fmt.Errorf("dedup: close %s: %w", s.id, err)
		}
		return true, nil
	}
	if s.store == nil {
		return false, errors.New("dedup: staged blob already consumed")
	}

	d := s.store
	defer func() { _ = s.Discard() }()
	if d.rename == nil {
		return d.copyTo(ctx, s.id, s.uniqueID)
	}
	if err := d.rename.Rename(ctx, s.uniqueID, s.id); err != nil {
		if errors.Is(err, blob.ErrExists) {
			if cerr := ctx.Err(); cerr != nil {
				return false, cerr
			}
			return false, nil
		}
		if derr := s.Discard(); derr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: delete %s: %w", s.uniqueID, derr))
		}
		return false, fmt.Errorf("dedup: publish %s: %w", s.id, err)
	}
	// Rename moved the staging object, so it no longer needs cleanup.
	s.store = nil
	return true, nil
}

// stageDirect retains the writer so the unique name is not published until Close.
func stageDirect(ctx context.Context, store blob.Store, name string, r io.Reader) (Staged, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	w, err := store.Create(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("dedup: create %s: %w", name, err)
	}

	if _, err := copyContext(ctx, w, r); err != nil {
		if aerr := w.Abort(); aerr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: abort %s: %w", name, aerr))
		}
		return nil, err
	}

	return &stagedBlob{id: name, writer: w}, nil
}
