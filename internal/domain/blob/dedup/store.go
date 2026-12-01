package dedup

import (
	"context"
	"errors"
	"fmt"
	"hash"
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

// Service stages external part content and decides the name to record.
type Service interface {
	Stage(ctx context.Context, uniqueID string, r io.Reader, eligible bool) (Staged, error)

	// Store is a temporary compatibility adapter for callers not yet migrated.
	// Store writes r and returns the external blob ID to record.
	//
	// eligible tells the service whether the caller's filtering (Content-
	// Disposition) admits the part at all; size filtering is the service's own
	// decision, since the final size is only known after the copy. created
	// reports whether this call published the blob, as opposed to reusing one
	// that already existed.
	Store(ctx context.Context, uniqueID string, r io.Reader, eligible bool) (id string, created bool, err error)
}

// New builds the service. Deduplication disabled yields a no-op service.
func New(cfg Config, blobStore, tempStore blob.Store) (Service, error) {
	if !cfg.Enabled {
		return noop{blobStore: blobStore}, nil
	}

	hashName, pepper, err := resolveHash(cfg)
	if err != nil {
		return nil, err
	}

	s := &dedupStore{
		cfg:       cfg,
		hashName:  hashName,
		pepper:    pepper,
		blobStore: blobStore,
	}
	if rs, ok := blobStore.(blob.RenameStore); ok {
		s.rename = rs
		return s, nil
	}
	if tempStore == nil {
		return nil, errors.New("dedup: temp store is required when the blob store does not implement blob.RenameStore")
	}
	s.tempStore = tempStore
	return s, nil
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
	store    *dedupStore
	cleanup  context.Context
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
			return d.blobStore.Delete(s.cleanup, s.uniqueID)
		}
		return d.tempStore.Delete(s.cleanup, s.uniqueID)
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

func storeStaged(ctx context.Context, s Service, uniqueID string, r io.Reader, eligible bool) (string, bool, error) {
	staged, err := s.Stage(ctx, uniqueID, r, eligible)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = staged.Discard() }()
	created, err := staged.Publish(ctx)
	if err != nil {
		return "", false, err
	}
	return staged.ID(), created, nil
}

type dedupStore struct {
	cfg       Config
	hashName  string
	pepper    string
	blobStore blob.Store
	tempStore blob.Store       // nil when rename is available
	rename    blob.RenameStore // nil when it is not
}

func (d *dedupStore) newHasher() hash.Hash {
	h, err := newHasher(d.hashName)
	if err != nil {
		panic("dedup: hash was validated in New: " + err.Error())
	}
	// hash.Hash write cannot fail.
	_, _ = io.WriteString(h, d.pepper)
	return h
}

func (d *dedupStore) Store(ctx context.Context, uniqueID string, r io.Reader, eligible bool) (string, bool, error) {
	return storeStaged(ctx, d, uniqueID, r, eligible)
}

func (d *dedupStore) Stage(ctx context.Context, uniqueID string, r io.Reader, eligible bool) (Staged, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !eligible {
		return stageDirect(ctx, d.blobStore, uniqueID, r)
	}
	if d.rename != nil {
		return d.stageByRename(ctx, uniqueID, r)
	}
	return d.stageByCopy(ctx, uniqueID, r)
}

func (d *dedupStore) stageByRename(ctx context.Context, uniqueID string, r io.Reader) (Staged, error) {
	w, err := d.blobStore.Create(ctx, uniqueID)
	if err != nil {
		return nil, fmt.Errorf("dedup: create %s: %w", uniqueID, err)
	}

	h := d.newHasher()
	size, err := copyContext(ctx, io.MultiWriter(w, h), r)
	if err != nil {
		// Nothing has been published yet, so the staged bytes are discarded
		// rather than deleted: Delete would target a name no reader can see.
		if aerr := w.Abort(); aerr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: abort %s: %w", uniqueID, aerr))
		}
		return nil, err
	}
	if size < d.cfg.MinSize {
		return &stagedBlob{id: uniqueID, writer: w}, nil
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("dedup: close %s: %w", uniqueID, err)
	}
	if err := ctx.Err(); err != nil {
		if derr := d.blobStore.Delete(context.WithoutCancel(ctx), uniqueID); derr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: delete %s: %w", uniqueID, derr))
		}
		return nil, err
	}
	return &stagedBlob{id: nameFor(h), uniqueID: uniqueID, dedup: true, store: d, cleanup: context.WithoutCancel(ctx)}, nil
}

func (d *dedupStore) stageByCopy(ctx context.Context, uniqueID string, r io.Reader) (Staged, error) {
	h := d.newHasher()
	w, err := d.tempStore.Create(ctx, uniqueID)
	if err != nil {
		return nil, fmt.Errorf("dedup: create %s: %w", uniqueID, err)
	}

	size, err := copyContext(ctx, io.MultiWriter(w, h), r)
	if err != nil {
		_ = w.Abort()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("dedup: close %s: %w", uniqueID, err)
	}
	if err := ctx.Err(); err != nil {
		if derr := d.tempStore.Delete(context.WithoutCancel(ctx), uniqueID); derr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: delete %s: %w", uniqueID, derr))
		}
		return nil, err
	}
	id := uniqueID
	deduplicated := size >= d.cfg.MinSize
	if deduplicated {
		id = nameFor(h)
	}
	return &stagedBlob{id: id, uniqueID: uniqueID, dedup: deduplicated, store: d, cleanup: context.WithoutCancel(ctx)}, nil
}

// copyTo publishes src from the temp store into the blob store under dst and
// reports whether this call created it. A name already taken means identical
// content was published first, so the existing object is adopted unchanged.
func (d *dedupStore) copyTo(ctx context.Context, dst, src string) (bool, error) {
	rc, err := d.tempStore.Open(ctx, src)
	if err != nil {
		return false, fmt.Errorf("dedup: open %s: %w", src, err)
	}
	defer func() {
		// The temp store is transient and its entry is removed by the caller, so
		// a close failure here cannot affect the published object.
		_ = rc.Close()
	}()

	if err := ctx.Err(); err != nil {
		return false, err
	}
	w, err := d.blobStore.Create(ctx, dst)
	if err != nil {
		if errors.Is(err, blob.ErrExists) {
			if cerr := ctx.Err(); cerr != nil {
				return false, cerr
			}
			return false, nil
		}
		return false, fmt.Errorf("dedup: create %s: %w", dst, err)
	}

	if _, err := copyContext(ctx, w, rc); err != nil {
		if aerr := w.Abort(); aerr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: abort %s: %w", dst, aerr))
		}
		return false, err
	}

	// A Close error must not be followed by a Delete: nothing is published when
	// Close fails, and deleting by name would hit whatever object is there.
	if err := w.Close(); err != nil {
		if errors.Is(err, blob.ErrExists) {
			if cerr := ctx.Err(); cerr != nil {
				return false, cerr
			}
			return false, nil
		}
		return false, fmt.Errorf("dedup: close %s: %w", dst, err)
	}
	return true, nil
}
