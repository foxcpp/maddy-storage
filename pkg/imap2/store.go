package imap2

import (
	"runtime/trace"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"go.uber.org/zap"
)

func flagsAsStringList(flags []imap.Flag) []string {
	res := make([]string, 0, len(flags))
	for _, flag := range flags {
		res = append(res, string(flag))
	}
	return res
}

func stringListAsFlags(flags []string) []imap.Flag {
	res := make([]imap.Flag, 0, len(flags))
	for _, flag := range flags {
		res = append(res, imap.Flag(flag))
	}
	return res
}

func (s *session) Store(w *imapserver.FetchWriter, numSet imap.NumSet, flags *imap.StoreFlags, options *imap.StoreOptions) (*imap.StoreData, error) {
	ctx, task := trace.NewTask(s.ctx, "maddy-storage/imap2.Store")
	defer task.End()

	if s.mbox.ReadOnly {
		return nil, &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeClientBug,
			Text: "Cannot STORE in a read-only mailbox",
		}
	}

	ctx = contextlib.WithLogger(ctx, s.log.WithLazy(
		zap.String("imap_command", "STORE"),
		zap.Stringer("imap_numset", numSet),
		zap.Stringer("folder_id", s.mbox.FolderID)))

	numIDs, err := s.mbox.idsAsRange(numSet)
	if err != nil {
		return nil, s.asIMAPError(err)
	}
	var guard *folder.ModSeq
	if options.UnchangedSince != nil {
		le := folder.ModSeq(*options.UnchangedSince)
		guard = &le
	}

	var (
		upds messageusecase.FlagChangeResult
	)
	switch flags.Op {
	case imap.StoreFlagsDel:
		upds, err = s.b.messages.DeleteFlags(ctx, s.accountID, s.mbox.FolderID, numIDs,
			flagsAsStringList(flags.Flags), guard, true)
	case imap.StoreFlagsAdd:
		upds, err = s.b.messages.AddFlags(ctx, s.accountID, s.mbox.FolderID, numIDs,
			flagsAsStringList(flags.Flags), guard, true)
	case imap.StoreFlagsSet:
		upds, err = s.b.messages.SetFlags(ctx, s.accountID, s.mbox.FolderID, numIDs,
			flagsAsStringList(flags.Flags), guard, true)
	default:
		panic("unknown STORE operation")
	}
	if err != nil {
		return nil, s.asIMAPError(err)
	}

	hasNewFlags := false
	for _, upd := range upds.Updated {
		// Record the skip for every changed message, not only for the ones
		// answered here: a .SILENT store must not be re-reported by the Poll
		// that follows the command, and that Poll cannot tell an answered
		// update from a suppressed one.
		//
		// Prevent Poll, Idle from duplicating our update
		// TODO: Consider just always sending UID and relying on
		// Poll to generate updates. This will reduce duplicated code
		// including flag update handling.
		s.mbox.SkipFlagUpdateUntil[upd.UID] = upd.At

		// A message is reported even under .SILENT when it changed concurrently,
		// i.e. when its pre-change modseq is newer than the last flag-change
		// snapshot this session took. At.CreatesAt is the message-creation cursor
		// and never moves on a flag change, so it cannot express this;
		// At.UpdatesAt (the MAX(messages.modseq) flag-change cursor) is the right
		// one.
		needUpdate := !flags.Silent ||
			s.condStoreEnabled() ||
			upd.PreviousAt > s.mbox.At.UpdatesAt

		if !needUpdate {
			continue
		}

		msgW := w.CreateMessage(upd.Seq)
		if !numIDs.SeqNum {
			msgW.WriteUID(imap.UID(upd.UID))
		}
		if s.condStoreEnabled() {
			msgW.WriteModSeq(uint64(upd.At))
		}
		if !flags.Silent || !s.condStoreEnabled() {
			msgW.WriteFlags(stringListAsFlags(upd.Flags))
		}
		if err := msgW.Close(); err != nil {
			return nil, s.asIMAPError(err)
		}

		for _, flag := range upd.Flags {
			if _, alreadyUsed := s.mbox.UsedFlagsMap[flag]; !alreadyUsed {
				s.mbox.UsedFlagsMap[flag] = struct{}{}
				s.mbox.UsedFlags = append(s.mbox.UsedFlags, flag)
				hasNewFlags = true
			}
		}
	}

	if hasNewFlags {
		// TODO(go-imap): needs a way to write FLAGS update.
	}

	// MODIFIED must name the rejected messages in the kind the client used:
	// sequence numbers for STORE, UIDs for UID STORE (RFC 7162 section 3.1.3).
	// The kind follows the command, not the Go type of numSet: numIDs is the
	// range the change was actually applied to, and idsAsRange already resolved
	// SEARCHRES to whichever kind it produces, so MODIFIED cannot disagree with
	// what was modified.
	var modified imap.NumSet
	if len(upds.Rejected) > 0 {
		if numIDs.SeqNum {
			set := imap.SeqSet{}
			for _, r := range upds.Rejected {
				if r.Seq != 0 {
					set.AddNum(r.Seq)
				}
			}
			modified = set
		} else {
			set := imap.UIDSet{}
			for _, r := range upds.Rejected {
				if r.UID != 0 {
					set.AddNum(imap.UID(r.UID))
				}
			}
			modified = set
		}
	}

	return &imap.StoreData{Modified: modified}, nil
}
