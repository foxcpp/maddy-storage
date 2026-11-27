package folder

import (
	"context"
	"errors"
	"time"

	"github.com/oklog/ulid/v2"
)

type ChangeType int

const (
	ChangeNone       ChangeType = 0
	ChangeNewMessage ChangeType = 1 << iota
	ChangeMessageDeleted
	ChangeMessageUpdated
)

const ChangeAllMessage = ChangeNewMessage | ChangeMessageUpdated | ChangeMessageDeleted

func (c ChangeType) Includes(other ChangeType) bool {
	return c&other != 0
}

type EntryChange struct {
	At      ModSeq
	New     *Entry
	Deleted *Entry
	Updated *Entry
}

var ErrSyncTooStale = errors.New("difference between current and provided 'since' state is too large to synchronize")

// Watcher allows to efficiently fetch changed folder entries.
//
// SeqNum is populated only for Deleted entries, where it is the position the
// entry had in the view at the time specified by "since". It is left zero for
// New entries because the correct value depends on the EXPUNGEs of the same
// batch; callers that need seqnums for other entries must recompute them.
//
// Changes are always ordered from oldest to newest.
type Watcher interface {
	Sync(ctx context.Context, folders []ulid.ULID, since ModSeqState, types ChangeType) ([]EntryChange, error)
	Wait(ctx context.Context, folders []ulid.ULID, since ModSeqState, types ChangeType) ([]EntryChange, error)
}

func Poll(
	ctx context.Context, w Watcher, interval time.Duration,
	folders []ulid.ULID, since ModSeqState,
	types ChangeType,
) ([]EntryChange, error) {
	for {
		pending, err := w.Sync(ctx, folders, since, types)
		if err != nil {
			return nil, err
		}
		if len(pending) > 0 {
			return pending, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
			return nil, nil
		}
	}
}
