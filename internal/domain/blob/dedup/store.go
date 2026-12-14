package dedup

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"go.uber.org/zap"
)

// NamePrefix is the blob-name namespace deduplicated parts live in. It is
// exported so tests outside this package can distinguish shared content-
// addressed blobs from per-part generated names without mirroring the string.
const NamePrefix = "dedup/"

// nameFor renders the blob name for a digest. Names live under a fixed prefix so
// they can never collide with the generated <account>_<message>_<part> names,
// which contain no slash. Sharding is the blob store's business, not ours.
func nameFor(h hash.Hash) string {
	return NamePrefix + hex.EncodeToString(h.Sum(nil))
}

// Service stages external part content and decides the name to record.
type Service interface {
	Stage(ctx context.Context, uniqueID string, r io.Reader, eligible bool) (Staged, error)
}

// New builds the service. Deduplication disabled yields a no-op service.
func New(cfg Config, blobStore, tempStore blob.Store) (Service, error) {
	if !cfg.Enabled {
		return noop{blobStore: blobStore}, nil
	}

	s := &store{
		cfg:       cfg,
		blobStore: blobStore,
	}

	if !isHashSupported(cfg.Hash) {
		return nil, fmt.Errorf("dedup: unsupported hash function: %v", cfg.Hash)
	}

	renameStore, ok := blobStore.(blob.RenameStore)
	if !ok {
		if tempStore == nil {
			return nil, errors.New("dedup: temp store is required when the blob store does not implement blob.RenameStore")
		}
		s.tempStore = tempStore
	} else {
		s.rename = renameStore
	}

	return s, nil
}

type store struct {
	cfg       Config
	hashName  string
	pepper    string
	blobStore blob.Store
	tempStore blob.Store       // nil when rename is available
	rename    blob.RenameStore // nil when it is not
}

func (d *store) newHasher() hash.Hash {
	return createHash(d.cfg.Hash, d.cfg.HashPepper)
}

func (d *store) Stage(ctx context.Context, uniqueID string, r io.Reader, canDeduplicate bool) (Staged, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !canDeduplicate {
		return stageDirect(ctx, d.blobStore, uniqueID, r)
	}
	if d.rename != nil {
		return d.stageByRename(ctx, uniqueID, r)
	}
	return d.stageByCopy(ctx, uniqueID, r)
}

func (d *store) stageByRename(ctx context.Context, uniqueID string, r io.Reader) (Staged, error) {
	log := contextlib.Logger(ctx)
	log.Debug("storing under unique ID", zap.String("unique_id", uniqueID))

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

	name := nameFor(h)
	log.Debug("will rename to hash name", zap.String("unique_id", uniqueID), zap.String("name", name))

	return &stagedBlob{
		id:         name,
		uniqueID:   uniqueID,
		dedup:      true,
		store:      d,
		cleanupCtx: context.WithoutCancel(ctx),
	}, nil
}

func (d *store) stageByCopy(ctx context.Context, uniqueID string, r io.Reader) (Staged, error) {
	log := contextlib.Logger(ctx)
	log.Debug("storing under unique ID in temporary store", zap.String("unique_id", uniqueID))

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

	return &stagedBlob{
		id:         id,
		uniqueID:   uniqueID,
		dedup:      deduplicated,
		store:      d,
		cleanupCtx: context.WithoutCancel(ctx),
	}, nil
}

// copyTo publishes src from the temp store into the blob store under dst and
// reports whether this call created it. A name already taken means identical
// content was published first, so the existing object is adopted unchanged.
func (d *store) copyTo(ctx context.Context, dst, src string) (bool, error) {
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

	// A Close error must not be followed by a Delete. A definitive failure
	// publishes nothing, while an unknown outcome (ErrPublicationUnknown) may
	// already have made dst visible and owned by this writer; deleting by name
	// would hit whatever object is there. Callers must not assume dst is
	// absent after any Close failure.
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
