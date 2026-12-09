package body

import (
	"context"
	"fmt"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/locker"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
)

// OrphanRepo is the subset of the repository container the release half of the
// blob lifecycle needs: a registrar for tombstones and transactions.
type OrphanRepo interface {
	Message() message.Repo
	repos.HasTx
}

// BlobGC disposes of blobs written by an operation that is now failing or being
// rolled back.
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

var _ Releaser = (*BlobGC)(nil)
