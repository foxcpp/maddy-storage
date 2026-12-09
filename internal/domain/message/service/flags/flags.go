package flags

import (
	"context"
	"fmt"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"go.uber.org/zap"
)

type UpdatedMessage struct {
	MsgID uuid.UUID
	UID   uint32
	Seq   uint32
	Flags []string
	At    folder.ModSeq

	PreviousAt         folder.ModSeq
	HadParallelChanges bool
}

// FlagChangeResult reports the outcome of a flag change.
//
// Rejected lists the messages the UNCHANGEDSINCE guard kept out, with both the
// UID and the seqnum populated: a sequence STORE reports the seqnums in
// MODIFIED, a UID STORE reports the UIDs (RFC 7162 §3.1.3).
type FlagChangeResult struct {
	Updated  []UpdatedMessage
	Rejected []UpdatedMessage
}

// Repos is the subset of the repository container the flag service needs.
type Repos interface {
	Folder() folder.Repo
	IMAPFolder() folder.IMAPRepo
	Message() message.Repo
	repos.HasTx
}

// Flags applies flag changes to messages and reports the modseq they were
// recorded at.
type Flags struct {
	repos Repos
}

// New returns a flag service over repos.
//
// The service keeps the Repos it is given, so a caller inside a transaction
// constructs a per-transaction Flags and never retains one across the
// transaction boundary.
func New(repos Repos) *Flags {
	return &Flags{repos: repos}
}

// flagRepoFunc applies a flag change to the messages. It receives the
// transaction-scoped repository so that the modseq allocated for the change
// commits together with the change itself.
//
// It has the shape of a method expression on message.Repo (e.g.
// message.Repo.AddFlags) with the receiver as the first parameter.
type flagRepoFunc func(message.Repo, context.Context, []uuid.UUID, []string, *folder.ModSeq, folder.ModSeq) (message.FlagResult, error)

// modSeqTx runs apply in a transaction, so that the modseq returned by NextModSeq
// commits together with the write it orders.
//
// ModSeq values are a total order of changes: the watcher reports changes with
// modseq greater than the client's cursors and sessions advance those cursors
// monotonically. Allocating a modseq in a separate autocommitted statement
// allows a concurrent write to take a higher modseq and commit first, which
// makes the watcher observe later changes while earlier ones are still
// invisible.
func (f *Flags) modSeqTx(ctx context.Context, accountID uuid.UUID, apply func(ctx context.Context, r repos.Repos, modSeq folder.ModSeq) error) error {
	return f.repos.Tx(ctx, nil, func(ctx context.Context, r repos.Repos) error {
		modSeq, err := r.IMAPFolder().NextModSeq(ctx, accountID)
		if err != nil {
			return fmt.Errorf("next modseq: %w", err)
		}
		return apply(ctx, r, modSeq)
	})
}

func (f *Flags) AddFlagsByIDs(
	ctx context.Context, accountID uuid.UUID, ids []uuid.UUID,
	flags []string,
) error {
	return f.modSeqTx(ctx, accountID, func(ctx context.Context, r repos.Repos, modSeq folder.ModSeq) error {
		_, err := r.Message().AddFlags(ctx, ids, flags, nil, modSeq)
		return err
	})
}

func (f *Flags) SetFlagsByIDs(
	ctx context.Context, accountID uuid.UUID, ids []uuid.UUID,
	flags []string,
) error {
	return f.modSeqTx(ctx, accountID, func(ctx context.Context, r repos.Repos, modSeq folder.ModSeq) error {
		_, err := r.Message().ReplaceFlags(ctx, ids, flags, nil, modSeq)
		return err
	})
}

func (f *Flags) DeleteFlagsByIDs(
	ctx context.Context, accountID uuid.UUID, ids []uuid.UUID,
	flags []string,
) error {
	return f.modSeqTx(ctx, accountID, func(ctx context.Context, r repos.Repos, modSeq folder.ModSeq) error {
		_, err := r.Message().DeleteFlags(ctx, ids, flags, nil, modSeq)
		return err
	})
}

func (f *Flags) AddFlags(
	ctx context.Context, accountID, folderID uuid.UUID, numIDs folder.Range,
	flags []string, modSeqLe *folder.ModSeq, returnSeq bool,
) (FlagChangeResult, error) {
	return f.flagOp(
		ctx, accountID, folderID, numIDs,
		flags, modSeqLe, returnSeq,
		message.Repo.AddFlags,
	)
}

func (f *Flags) SetFlags(
	ctx context.Context, accountID, folderID uuid.UUID, numIDs folder.Range,
	flags []string, modSeqLe *folder.ModSeq, returnSeq bool,
) (FlagChangeResult, error) {
	return f.flagOp(
		ctx, accountID, folderID, numIDs,
		flags, modSeqLe, returnSeq,
		message.Repo.ReplaceFlags,
	)
}

func (f *Flags) DeleteFlags(
	ctx context.Context, accountID, folderID uuid.UUID, numIDs folder.Range,
	flags []string, modSeqLe *folder.ModSeq, returnSeq bool,
) (FlagChangeResult, error) {
	return f.flagOp(
		ctx, accountID, folderID, numIDs,
		flags, modSeqLe, returnSeq,
		message.Repo.DeleteFlags,
	)
}

func (f *Flags) flagOp(
	ctx context.Context, accountID, folderID uuid.UUID, numIDs folder.Range,
	flags []string, modSeqLe *folder.ModSeq, returnSeq bool,
	repoFunc flagRepoFunc,
) (FlagChangeResult, error) {
	log := contextlib.Logger(ctx)

	var res FlagChangeResult

	// The entries are resolved inside the transaction as well: their seqnums
	// must be consistent with the modseq and with the flag change that are
	// being committed together.
	err := f.modSeqTx(ctx, accountID, func(ctx context.Context, r repos.Repos, modSeq folder.ModSeq) error {
		entries, err := r.Folder().GetEntryByRange(ctx, folderID, numIDs, returnSeq)
		if err != nil {
			return err
		}

		entByID := make(map[uuid.UUID]*folder.Entry)
		ids := make([]uuid.UUID, len(entries))
		for i, ent := range entries {
			ids[i] = ent.MsgID
			entByID[ent.MsgID] = &ent
		}

		updatesMap, err := repoFunc(r.Message(), ctx, ids, flags, modSeqLe, modSeq)
		if err != nil {
			return err
		}

		res.Updated = make([]UpdatedMessage, 0, len(updatesMap.Changed))
		for msgID, flags := range updatesMap.Changed {
			log.Debug("updated flags",
				zap.Stringer("msg_id", msgID),
				zap.Uint64("modseq", uint64(modSeq)),
				zap.Strings("flags", flags.Flags))
			res.Updated = append(res.Updated, UpdatedMessage{
				MsgID: msgID,
				UID:   entByID[msgID].IMAPUID,
				Seq:   entByID[msgID].SeqNum,
				Flags: flags.Flags,
				At:    flags.ModSeq,
				// PreviousAt is the modseq the message carried before this
				// change. The adapter compares it with the session's snapshot
				// to detect a message that changed under the client's feet.
				PreviousAt: flags.PreviousModSeq,
			})
		}

		// A rejected message outside the resolved range cannot be named to the
		// client, so it is left out: naming it would need a sequence number the
		// range never produced.
		res.Rejected = make([]UpdatedMessage, 0, len(updatesMap.Rejected))
		for _, msgID := range updatesMap.Rejected {
			ent := entByID[msgID]
			if ent == nil {
				continue
			}
			res.Rejected = append(res.Rejected, UpdatedMessage{
				MsgID: msgID,
				UID:   ent.IMAPUID,
				Seq:   ent.SeqNum,
			})
		}

		return nil
	})
	if err != nil {
		return FlagChangeResult{}, err
	}

	return res, nil
}
