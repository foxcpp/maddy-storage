package messageusecase

import (
	"context"
	"fmt"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"github.com/oklog/ulid/v2"
	"go.uber.org/zap"
)

type UpdatedMessage struct {
	MsgID ulid.ULID
	UID   uint32
	Seq   uint32
	Flags []string
	At    folder.ModSeq

	PreviousAt         folder.ModSeq
	HadParallelChanges bool
}

// flagRepoFunc applies a flag change to the messages. It receives the
// transaction-scoped repository so that the modseq allocated for the change
// commits together with the change itself.
//
// It has the shape of a method expression on message.Repo (e.g.
// message.Repo.AddFlags) with the receiver as the first parameter.
type flagRepoFunc func(message.Repo, context.Context, []ulid.ULID, []string, folder.ModSeq, folder.ModSeq) (map[ulid.ULID]message.MsgFlags, error)

// modSeqTx runs f in a transaction, so that the modseq returned by NextModSeq
// commits together with the write it orders.
//
// ModSeq values are a total order of changes: the watcher reports changes with
// modseq greater than the client's cursors and sessions advance those cursors
// monotonically. Allocating a modseq in a separate autocommitted statement
// allows a concurrent write to take a higher modseq and commit first, which
// makes the watcher observe later changes while earlier ones are still
// invisible.
func (uc *Usecase) modSeqTx(ctx context.Context, accountID ulid.ULID, f func(ctx context.Context, r repos.Repos, modSeq folder.ModSeq) error) error {
	return uc.repos.Tx(ctx, nil, func(ctx context.Context, r repos.Repos) error {
		modSeq, err := r.IMAPFolder().NextModSeq(ctx, accountID)
		if err != nil {
			return fmt.Errorf("next modseq: %w", err)
		}
		return f(ctx, r, modSeq)
	})
}

func (uc *Usecase) AddFlagsByIDs(
	ctx context.Context, accountID ulid.ULID, ids []ulid.ULID,
	flags []string,
) error {
	return uc.modSeqTx(ctx, accountID, func(ctx context.Context, r repos.Repos, modSeq folder.ModSeq) error {
		_, err := r.Message().AddFlags(ctx, ids, flags, modSeq, modSeq)
		return err
	})
}

func (uc *Usecase) SetFlagsByIDs(
	ctx context.Context, accountID ulid.ULID, ids []ulid.ULID,
	flags []string,
) error {
	return uc.modSeqTx(ctx, accountID, func(ctx context.Context, r repos.Repos, modSeq folder.ModSeq) error {
		_, err := r.Message().ReplaceFlags(ctx, ids, flags, modSeq, modSeq)
		return err
	})
}

func (uc *Usecase) DeleteFlagsByIDs(
	ctx context.Context, accountID ulid.ULID, ids []ulid.ULID,
	flags []string,
) error {
	return uc.modSeqTx(ctx, accountID, func(ctx context.Context, r repos.Repos, modSeq folder.ModSeq) error {
		_, err := r.Message().DeleteFlags(ctx, ids, flags, modSeq, modSeq)
		return err
	})
}

func (uc *Usecase) AddFlags(
	ctx context.Context, accountID, folderID ulid.ULID, numIDs folder.Range,
	flags []string, modSeqLe folder.ModSeq, returnSeq bool,
) ([]UpdatedMessage, error) {
	return uc.flagOp(
		ctx, accountID, folderID, numIDs,
		flags, modSeqLe, returnSeq,
		message.Repo.AddFlags,
	)
}

func (uc *Usecase) SetFlags(
	ctx context.Context, accountID, folderID ulid.ULID, numIDs folder.Range,
	flags []string, modSeqLe folder.ModSeq, returnSeq bool,
) ([]UpdatedMessage, error) {
	return uc.flagOp(
		ctx, accountID, folderID, numIDs,
		flags, modSeqLe, returnSeq,
		message.Repo.ReplaceFlags,
	)
}

func (uc *Usecase) DeleteFlags(
	ctx context.Context, accountID, folderID ulid.ULID, numIDs folder.Range,
	flags []string, modSeqLe folder.ModSeq, returnSeq bool,
) ([]UpdatedMessage, error) {
	return uc.flagOp(
		ctx, accountID, folderID, numIDs,
		flags, modSeqLe, returnSeq,
		message.Repo.DeleteFlags,
	)
}

func (uc *Usecase) flagOp(
	ctx context.Context, accountID, folderID ulid.ULID, numIDs folder.Range,
	flags []string, modSeqLe folder.ModSeq, returnSeq bool,
	repoFunc flagRepoFunc,
) ([]UpdatedMessage, error) {
	log := contextlib.Logger(ctx)

	var updates []UpdatedMessage

	// The entries are resolved inside the transaction as well: their seqnums
	// must be consistent with the modseq and with the flag change that are
	// being committed together.
	err := uc.modSeqTx(ctx, accountID, func(ctx context.Context, r repos.Repos, modSeq folder.ModSeq) error {
		if modSeqLe == 0 {
			modSeqLe = modSeq
		}

		entries, err := r.Folder().GetEntryByRange(ctx, folderID, numIDs, returnSeq)
		if err != nil {
			return err
		}

		entByID := make(map[ulid.ULID]*folder.Entry)
		ids := make([]ulid.ULID, len(entries))
		for i, ent := range entries {
			ids[i] = ent.MsgID
			entByID[ent.MsgID] = &ent
		}

		updatesMap, err := repoFunc(r.Message(), ctx, ids, flags, modSeqLe, modSeq)
		if err != nil {
			return err
		}

		updates = make([]UpdatedMessage, 0, len(updatesMap))
		for msgID, flags := range updatesMap {
			log.Debug("updated flags",
				zap.Stringer("msg_id", msgID),
				zap.Uint64("modseq", uint64(modSeq)),
				zap.Strings("flags", flags.Flags))
			updates = append(updates, UpdatedMessage{
				MsgID: msgID,
				UID:   entByID[msgID].IMAPUID,
				Seq:   entByID[msgID].SeqNum,
				Flags: flags.Flags,
				At:    flags.ModSeq,
			})
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return updates, nil
}
