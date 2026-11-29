package message

import (
	"context"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
)

var ErrNotFound = storeerrors.NotExistsError{Text: "message: no such message"}

type MsgFlags struct {
	ID             uuid.UUID
	Flags          []string
	ModSeq         folder.ModSeq
	PreviousModSeq folder.ModSeq
}

// FlagResult reports the outcome of a flag change.
//
// Changed contains the messages that were actually modified. Rejected lists
// the ids that did not pass the UNCHANGEDSINCE guard, in input order, so that
// the caller can report them in a MODIFIED response (RFC 7162 §3.1.3).
type FlagResult struct {
	Changed  map[uuid.UUID]MsgFlags
	Rejected []uuid.UUID
}

type Repo interface {
	GetByID(ctx context.Context, partial PartialMsgMask, id uuid.UUID) (*Msg, error)
	GetByIDs(ctx context.Context, modSeqGt folder.ModSeq, partial PartialMsgMask, ids ...uuid.UUID) ([]Msg, error)
	Create(ctx context.Context, m ...Msg) error

	// DeleteUnreferencedByIDs deletes the messages among ids that no folder
	// entry references anymore and returns their IDs. Message parts and flags
	// cascade with the row. Callers must only reclaim blobs of the returned
	// messages: an id left out is still owned by a folder entry, which a
	// unconditional delete would silently detach (message_id becomes NULL).
	//
	// This is the only message deletion path on purpose. Removing a message behind
	// a live folder entry destroys data for every other folder referencing it.
	DeleteUnreferencedByIDs(ctx context.Context, ids ...uuid.UUID) ([]uuid.UUID, error)

	AddFlags(ctx context.Context, ids []uuid.UUID, flags []string, modSeqLe *folder.ModSeq, newModSeq folder.ModSeq) (FlagResult, error)
	ReplaceFlags(ctx context.Context, ids []uuid.UUID, flags []string, modSeqLe *folder.ModSeq, newModSeq folder.ModSeq) (FlagResult, error)
	DeleteFlags(ctx context.Context, ids []uuid.UUID, flags []string, modSeqLe *folder.ModSeq, newModSeq folder.ModSeq) (FlagResult, error)

	TouchMsgs(ctx context.Context, ids []uuid.UUID, newModSeq folder.ModSeq) error

	// ClaimUnreferencedExternalIDs deletes the counter rows of ids that are not
	// referenced (copies = 0) and returns the ids it claimed. Only the caller
	// that claims an id may delete its blob, so a single DELETE decides
	// ownership rather than a read followed by a write.
	ClaimUnreferencedExternalIDs(ctx context.Context, ids []string) ([]string, error)

	// ClaimExpiredOrphanExternalIDs atomically claims only zero-reference rows
	// whose non-null tombstone timestamp is definitely before olderThan.
	// Timestamp precision may conservatively delay eligibility.
	ClaimExpiredOrphanExternalIDs(ctx context.Context, ids []string, olderThan time.Time) ([]string, error)

	// OrphanExternalIDs returns tombstoned ids (copies = 0) whose grace period
	// started definitely before olderThan, up to limit. Timestamp precision may
	// conservatively delay eligibility.
	OrphanExternalIDs(ctx context.Context, olderThan time.Time, limit int) ([]string, error)

	// RegisterOrphanBlob records id as an unreferenced external blob so the
	// reclamation pass removes it after the grace period. It does nothing if a
	// counter row already exists, which is what makes a concurrent adoption win.
	RegisterOrphanBlob(ctx context.Context, id string) error

	DanglingMsgIDs(ctx context.Context, limit int) ([]uuid.UUID, error)
}
