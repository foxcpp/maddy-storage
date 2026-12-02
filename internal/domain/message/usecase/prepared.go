package messageusecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
)

// PreparedMessage holds blob locks until the message is committed or aborted.
type PreparedMessage struct {
	Message *message.NewMsg

	closeOnce sync.Once
	closeFunc []func() error
	closeErr  error
}

// Close releases all locks in reverse acquisition order. It is idempotent.
func (p *PreparedMessage) Close() error {
	p.closeOnce.Do(func() {
		for _, v := range slices.Backward(p.closeFunc) {
			p.closeErr = errors.Join(p.closeErr, v())
		}
	})
	return p.closeErr
}

type pendingBlob struct {
	partID uuid.UUID
	stage  dedup.Staged
	blob   storedBlob
}

type partStager struct {
	*Usecase
	pending []pendingBlob
}

func (uc *partStager) discard() error {
	var err error
	for _, p := range uc.pending {
		err = errors.Join(err, p.stage.Discard())
	}
	return err
}

func (uc *partStager) finalize(ctx context.Context, msg *message.NewMsg) (_ *PreparedMessage, err error) {
	p := &PreparedMessage{Message: msg}
	defer func() {
		if err != nil {
			cleanupCtx := context.WithoutCancel(ctx)
			for i := range msg.Parts {
				part := &msg.Parts[i]
				if part.Created {
					err = errors.Join(err, uc.deleteNewPart(cleanupCtx, part))
				}
			}
			err = errors.Join(err, uc.discard(), p.Close())
		}
	}()

	// Even generated names can be shared by multiple recipient commits. Hold
	// their locks as well so cleanup cannot unlink between those commits.
	names := make(map[string]struct{})
	for _, pending := range uc.pending {
		names[pending.stage.ID()] = struct{}{}
	}
	ordered := make([]string, 0, len(names))
	for name := range names {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)
	for _, name := range ordered {
		release, lockErr := uc.blobLocker.Lock(ctx, name)
		if lockErr != nil {
			return nil, fmt.Errorf("lock blob %s: %w", name, lockErr)
		}
		p.closeFunc = append(p.closeFunc, release)
	}

	parts := make(map[uuid.UUID]*message.NewPart, len(msg.Parts))
	for i := range msg.Parts {
		parts[msg.Parts[i].ID] = &msg.Parts[i]
	}
	for _, pending := range uc.pending {
		created, publishErr := pending.stage.Publish(ctx)
		if publishErr != nil {
			return nil, fmt.Errorf("publish blob %s: %w", pending.stage.ID(), publishErr)
		}
		part := parts[pending.partID]
		part.ExternalID = pending.blob.ExternalID
		part.Deduped = pending.blob.Deduped
		part.Created = created
	}
	return p, nil
}
