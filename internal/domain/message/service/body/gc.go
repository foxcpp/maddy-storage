package body

import (
	"context"
	"errors"
	"fmt"
	"runtime/trace"
	"slices"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/locker"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"go.uber.org/zap"
)

// OrphanRepo is the subset of the repository container the release half of the
// blob lifecycle needs: a registrar for tombstones and transactions.
type OrphanRepo interface {
	Message() message.Repo
	repos.HasTx
}

// BlobGC disposes of blobs written by an operation that is now failing or being
// rolled back, and reclaims deduplicated blobs whose writers never published a
// part row.
type BlobGC struct {
	blobStore blob.Store
	locker    locker.Locker
	repos     OrphanRepo
}

// NewBlobGC returns a releaser over blobStore that records tombstones in repos.
func NewBlobGC(blobStore blob.Store, locks locker.Locker, repos OrphanRepo) *BlobGC {
	return &BlobGC{
		blobStore: blobStore,
		locker:    locks,
		repos:     repos,
	}
}

// Release disposes of a blob written by an operation that is now failing or
// being rolled back. A generated name is private to the write, so deleting it
// outright is safe. A deduplicated name may belong to somebody else: only the
// writer that published it may release it, and only as a tombstone, because a
// concurrent writer may already have adopted it.
func (g *BlobGC) Release(ctx context.Context, id string, deduped, created bool) error {
	if id == "" {
		return nil
	}
	if !deduped {
		return g.blobStore.Delete(ctx, id)
	}
	if !created {
		return nil
	}
	if err := g.repos.Message().RegisterOrphanBlob(ctx, id); err != nil {
		return fmt.Errorf("register orphan blob %s: %w", id, err)
	}
	return nil
}

// ReleasePart releases the blob a staged part references.
func (g *BlobGC) ReleasePart(ctx context.Context, part *message.NewPart) error {
	return g.Release(ctx, part.ExternalID, part.Deduped, part.Created)
}

// RegisterPossibleOrphan records id as a possible unreferenced hash-key blob
// after an unconfirmed publication. An existing counter row is left untouched,
// so concurrent adoption wins and a referenced blob stays referenced.
func (g *BlobGC) RegisterPossibleOrphan(ctx context.Context, id string) error {
	if id == "" {
		return nil
	}
	if err := g.repos.Message().RegisterOrphanBlob(ctx, id); err != nil {
		return fmt.Errorf("register orphan blob %s: %w", id, err)
	}
	return nil
}

// reclaimBatchSize bounds one sweep so it cannot hold the write lock for long.
const reclaimBatchSize = 1000

// ReclaimOrphanBlobs removes deduplicated blobs published by writes that never
// produced a part row. Each candidate is locked through its conditional claim
// and unlink, serializing reclamation against writers publishing references.
//
// gracePeriod is how long a tombstone must have existed before it is eligible; it
// matches the retention CleanDeleted already uses. With second-resolution
// tombstones, positive grace periods may be extended by up to one second.
// Cancellation during unlink is returned, although the preceding committed
// claim cannot be rolled back and the file may remain without a tombstone.
func (g *BlobGC) ReclaimOrphanBlobs(ctx context.Context, gracePeriod time.Duration) error {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.ReclaimOrphanBlobs").End()

	log := contextlib.Logger(ctx)

	cutoff := time.Now().Add(-gracePeriod)
	if gracePeriod == 0 {
		// With no grace, include the current second despite its unknown fraction.
		cutoff = cutoff.Add(time.Second)
	}
	externalIDs, err := g.repos.Message().OrphanExternalIDs(ctx, cutoff, reclaimBatchSize)
	if err != nil {
		return fmt.Errorf("fetch orphan blobs: %w", err)
	}

	claimed, removed := 0, 0
	for _, id := range externalIDs {
		wasClaimed, wasRemoved, err := g.reclaimOrphanBlob(ctx, id, cutoff)
		if err != nil {
			return err
		}
		if wasClaimed {
			claimed++
		}
		if wasRemoved {
			removed++
		}
	}
	if claimed > 0 {
		log.Info("reclaimed orphan blobs", zap.Int("claimed", claimed), zap.Int("removed", removed))
	}
	return nil
}

func (g *BlobGC) reclaimOrphanBlob(ctx context.Context, externalID string, cutoff time.Time) (claimed, removed bool, err error) {
	release, err := g.locker.Lock(ctx, externalID)
	if err != nil {
		return false, false, fmt.Errorf("lock blob %s: %w", externalID, err)
	}
	defer func() { err = errors.Join(err, release()) }()

	var ids []string
	err = g.repos.Tx(ctx, nil, func(ctx context.Context, repos repos.Repos) error {
		var err error
		ids, err = repos.Message().ClaimExpiredOrphanExternalIDs(ctx, []string{externalID}, cutoff)
		if err != nil {
			return fmt.Errorf("claim orphan blobs: %w", err)
		}
		return nil
	})
	if err != nil {
		return false, false, err
	}

	if slices.Contains(ids, externalID) {
		claimed = true
	}
	if !claimed {
		return false, false, nil
	}

	err = g.blobStore.Delete(ctx, externalID)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true, false, fmt.Errorf("delete orphan blob %s: %w", externalID, err)
	}
	if err != nil && !blob.IsNotFound(err) {
		contextlib.Logger(ctx).Error("failed to delete orphan blob", zap.String("external_id", externalID), zap.Error(err))
		return true, false, nil
	}
	return true, true, nil
}

// DeleteUnreferencedBlobs claims and unlinks each distinct name in turn under
// its lock, continuing past individual failures.
func (g *BlobGC) DeleteUnreferencedBlobs(ctx context.Context, externalIDs []string) error {
	var deleteErrs error
	seen := make(map[string]struct{}, len(externalIDs))
	for _, id := range externalIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		deleteErrs = errors.Join(deleteErrs, g.claimAndDeleteBlob(ctx, id))
	}

	return deleteErrs
}

func (g *BlobGC) claimAndDeleteBlob(ctx context.Context, id string) (err error) {
	release, err := g.locker.Lock(ctx, id)
	if err != nil {
		return fmt.Errorf("lock blob %s: %w", id, err)
	}
	defer func() { err = errors.Join(err, release()) }()

	var claimed []string
	err = g.repos.Tx(ctx, nil, func(ctx context.Context, repos repos.Repos) error {
		var claimErr error
		claimed, claimErr = repos.Message().ClaimUnreferencedExternalIDs(ctx, []string{id})
		if claimErr != nil {
			return fmt.Errorf("claim external blob %s: %w", id, claimErr)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, name := range claimed {
		if name == id {
			if err := g.blobStore.Delete(ctx, id); err != nil && !blob.IsNotFound(err) {
				deleteErr := fmt.Errorf("delete blob %s: %w", id, err)
				if registerErr := g.repos.Message().RegisterOrphanBlob(context.WithoutCancel(ctx), id); registerErr != nil {
					return errors.Join(deleteErr, fmt.Errorf("restore orphan blob %s: %w", id, registerErr))
				}
				return deleteErr
			}
			break
		}
	}
	return nil
}

var _ Releaser = (*BlobGC)(nil)
