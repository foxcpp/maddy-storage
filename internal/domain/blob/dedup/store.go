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

// storeDirect creates name in store and copies r into it. The name is private to
// this write and the object is published only when the copy succeeds, so a
// failure needs no cleanup in the store: Abort discards the staged bytes.
func storeDirect(ctx context.Context, store blob.Store, name string, r io.Reader) error {
	w, err := store.Create(ctx, name)
	if err != nil {
		return fmt.Errorf("dedup: create %s: %w", name, err)
	}

	if _, err := io.Copy(w, r); err != nil {
		if aerr := w.Abort(); aerr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: abort %s: %w", name, aerr))
		}
		return err
	}

	if err := w.Close(); err != nil {
		return fmt.Errorf("dedup: close %s: %w", name, err)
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
		h   hash.Hash
		out io.Writer = w
	)
	if eligible {
		h = d.newHasher()
		out = io.MultiWriter(w, h)
	}

	size, err := io.Copy(out, r)
	if err != nil {
		// Nothing has been published yet, so the staged bytes are discarded
		// rather than deleted: Delete would target a name no reader can see.
		if aerr := w.Abort(); aerr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: abort %s: %w", uniqueID, aerr))
		}
		return "", false, err
	}
	if err := w.Close(); err != nil {
		return "", false, fmt.Errorf("dedup: close %s: %w", uniqueID, err)
	}

	// The generated name is unique to this write, so nothing else can claim it
	// and the failure paths below may clean it up unconditionally.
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
	if err != nil {
		_ = w.Abort()
		return "", false, err
	}
	if err := w.Close(); err != nil {
		return "", false, fmt.Errorf("dedup: close %s: %w", uniqueID, err)
	}

	// Every path from here on removes the temp entry, whether it published or not.
	defer func() { _ = d.tempStore.Delete(ctx, uniqueID) }()

	if size < d.cfg.MinSize {
		if _, err := d.copyTo(ctx, uniqueID, uniqueID); err != nil {
			return "", false, err
		}
		return uniqueID, true, nil
	}

	name := nameFor(h)
	created, err := d.copyTo(ctx, name, uniqueID)
	if err != nil {
		return "", false, err
	}
	return name, created, nil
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

	w, err := d.blobStore.Create(ctx, dst)
	if err != nil {
		if errors.Is(err, blob.ErrExists) {
			return false, nil
		}
		return false, fmt.Errorf("dedup: create %s: %w", dst, err)
	}

	if _, err := io.Copy(w, rc); err != nil {
		if aerr := w.Abort(); aerr != nil {
			err = errors.Join(err, fmt.Errorf("dedup: abort %s: %w", dst, aerr))
		}
		return false, err
	}

	// A Close error must not be followed by a Delete: nothing is published when
	// Close fails, and deleting by name would hit whatever object is there.
	if err := w.Close(); err != nil {
		if errors.Is(err, blob.ErrExists) {
			return false, nil
		}
		return false, fmt.Errorf("dedup: close %s: %w", dst, err)
	}
	return true, nil
}
