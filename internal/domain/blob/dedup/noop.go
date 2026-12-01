package dedup

import (
	"context"
	"io"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
)

// noop implements the disabled case: write straight to the generated name.
type noop struct{ blobStore blob.Store }

func (n noop) Store(ctx context.Context, uniqueID string, r io.Reader, _ bool) (string, bool, error) {
	return storeStaged(ctx, n, uniqueID, r, false)
}

func (n noop) Stage(ctx context.Context, uniqueID string, r io.Reader, _ bool) (Staged, error) {
	return stageDirect(ctx, n.blobStore, uniqueID, r)
}
