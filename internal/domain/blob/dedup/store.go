package dedup

import (
	"context"
	"errors"
	"fmt"
	"hash"
	"io"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
)

// Service stores external part content and decides the name to record.
type Service interface {
	// Store writes r and returns the external blob ID to record.
	//
	// eligible tells the service whether the caller's filtering (Content-
	// Disposition) admits the part at all; size filtering is the service's own
	// decision, since the final size is only known after the copy. created
	// reports whether this call published the blob, as opposed to reusing one
	// that already existed.
	Store(ctx context.Context, uniqueID string, r io.Reader, eligible bool) (id string, created bool, err error)
}

// New builds the service. Deduplication disabled yields a no-op that reproduces
// the pre-existing behaviour exactly.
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

// noop implements the disabled case: write straight to the generated name.
type noop struct{ blobStore blob.Store }

func (n noop) Store(ctx context.Context, uniqueID string, r io.Reader, _ bool) (string, bool, error) {
	if err := storeDirect(ctx, n.blobStore, uniqueID, r); err != nil {
		return "", false, err
	}
	return uniqueID, true, nil
}

// storeDirect creates name in store, copies r into it and removes it again if the
// copy or the close fails. The name is private to this write, so cleanup is
// unconditional.
func storeDirect(ctx context.Context, store blob.Store, name string, r io.Reader) (err error) {
	w, err := store.Create(ctx, name)
	if err != nil {
		return fmt.Errorf("dedup: create %s: %w", name, err)
	}

	_, err = io.Copy(w, r)
	if cerr := w.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("dedup: close %s: %w", name, cerr)
	}
	if err != nil {
		if derr := store.Delete(ctx, name); derr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: delete %s: %w", name, derr))
		}
		return err
	}
	return nil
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
	if d.rename != nil {
		return d.storeByRename(ctx, uniqueID, r, eligible)
	}
	return d.storeByCopy(ctx, uniqueID, r, eligible)
}

func (d *dedupStore) storeByRename(ctx context.Context, uniqueID string, r io.Reader, eligible bool) (id string, created bool, err error) {
	w, err := d.blobStore.Create(ctx, uniqueID)
	if err != nil {
		return "", false, fmt.Errorf("dedup: create %s: %w", uniqueID, err)
	}

	var (
		h    hash.Hash
		out  io.Writer = w
		size int64
	)
	if eligible {
		h = d.newHasher()
		out = io.MultiWriter(w, h)
	}

	size, err = io.Copy(out, r)
	if cerr := w.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("dedup: close %s: %w", uniqueID, cerr)
	}
	if err != nil {
		if derr := d.blobStore.Delete(ctx, uniqueID); derr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: delete %s: %w", uniqueID, derr))
		}
		return "", false, err
	}

	// Before the rename the name is still private to this write, so the failure
	// paths above can clean up without consulting anything else.
	if h == nil || size < d.cfg.MinSize {
		return uniqueID, true, nil
	}

	name := nameFor(h)
	if err := d.rename.Rename(ctx, uniqueID, name); err != nil {
		if errors.Is(err, blob.ErrExists) {
			// Someone published identical content first. The blob we wrote is
			// redundant; losing it is a stray file, not data loss, so a failed
			// cleanup must not turn a successful store into an error.
			_ = d.blobStore.Delete(ctx, uniqueID)
			return name, false, nil
		}
		if derr := d.blobStore.Delete(ctx, uniqueID); derr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: delete %s: %w", uniqueID, derr))
		}
		return "", false, fmt.Errorf("dedup: publish %s: %w", name, err)
	}

	return name, true, nil
}

func (d *dedupStore) storeByCopy(ctx context.Context, uniqueID string, r io.Reader, eligible bool) (string, bool, error) {
	if !eligible {
		// Disposition rejected the part, so its bytes will never be shared.
		// Write them where they will stay; no hashing, no temp round trip.
		if err := storeDirect(ctx, d.blobStore, uniqueID, r); err != nil {
			return "", false, err
		}
		return uniqueID, true, nil
	}

	h := d.newHasher()
	w, err := d.tempStore.Create(ctx, uniqueID)
	if err != nil {
		return "", false, fmt.Errorf("dedup: create %s: %w", uniqueID, err)
	}

	size, err := io.Copy(io.MultiWriter(w, h), r)
	if cerr := w.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("dedup: close %s: %w", uniqueID, cerr)
	}
	if err != nil {
		_ = d.tempStore.Delete(ctx, uniqueID)
		return "", false, err
	}

	// Every path from here on removes the temp entry, whether it copied or not.
	defer func() { _ = d.tempStore.Delete(ctx, uniqueID) }()

	if size < d.cfg.MinSize {
		if err := d.copyTo(ctx, uniqueID, uniqueID); err != nil {
			return "", false, err
		}
		return uniqueID, true, nil
	}

	name := nameFor(h)
	exists := d.exists(ctx, name)
	if !exists {
		if err := d.copyTo(ctx, name, uniqueID); err != nil {
			return "", false, err
		}
	}
	return name, !exists, nil
}

// exists reports whether name is present. An error that is not a "not found"
// signal is treated as present so a real store failure can never be mistaken for
// permission to overwrite.
//
// blob.Store has no create-if-absent primitive, so the fallback strategy cannot
// publish atomically: between this probe and the copy another writer may publish
// the same name. That is the accepted risk recorded in design.md, and it is why
// the rename path is preferred.
func (d *dedupStore) exists(ctx context.Context, name string) bool {
	rc, err := d.blobStore.Open(ctx, name)
	if err != nil {
		return !blob.IsNotFound(err)
	}
	_ = rc.Close()
	return true
}

func (d *dedupStore) copyTo(ctx context.Context, dst, src string) error {
	rc, err := d.tempStore.Open(ctx, src)
	if err != nil {
		return fmt.Errorf("dedup: open %s: %w", src, err)
	}

	w, err := d.blobStore.Create(ctx, dst)
	if err != nil {
		_ = rc.Close()
		return fmt.Errorf("dedup: create %s: %w", dst, err)
	}
	_, err = io.Copy(w, rc)
	if cerr := w.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("dedup: close %s: %w", dst, cerr)
	}
	if cerr := rc.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("dedup: close %s: %w", src, cerr)
	}
	if err != nil {
		_ = d.blobStore.Delete(ctx, dst)
		return err
	}
	return nil
}
