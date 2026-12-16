package imap2

import (
	"context"
	"errors"
	"fmt"
	"runtime/trace"
	"strconv"
	"time"
	"uuid"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"go.uber.org/zap"
)

var errIdleStopped = errors.New("idle stopped")

type ExpungeWriter interface {
	WriteExpunge(seqNum uint32) error
}

func (s *session) applyExpungeUpdates(ctx context.Context, w ExpungeWriter, entries []folder.EntryChange) error {
	if len(entries) == 0 {
		return nil
	}

	log := contextlib.Logger(ctx)

	needMaxUIDUpd := false
	newAt := s.mbox.At.DeletesAt

	for i := len(entries) - 1; i >= 0; i-- {
		ent := entries[i].Deleted
		if ent == nil {
			continue
		}

		if newAt < ent.DeletedAtModSeq {
			newAt = ent.DeletedAtModSeq
		}

		if _, ok := s.mbox.SkipExpunges[ent.IMAPUID]; ok {
			delete(s.mbox.SkipExpunges, ent.IMAPUID)
			continue
		}

		// XXX: This can happen if At was advanced by message updates and skipped
		// over message creation. If the message was then removed before we
		// got to see its matching EXISTS, we will have a surplus delete here
		// for a sequence number out of range. Filter it.
		if ent.SeqNum > s.mbox.Msgs {
			log.Debug("skipping surplus expunge",
				zap.Uint32("uid", ent.IMAPUID),
				zap.Uint32("seq", ent.SeqNum),
				zap.Uint64("modseq", uint64(ent.SeqNum)),
			)
			continue
		}

		log.Debug("sending expunge",
			zap.Uint32("uid", ent.IMAPUID),
			zap.Uint32("seqnum", ent.SeqNum),
			zap.Uint64("modseq", uint64(ent.ModSeq)),
			zap.Uint64("created_modseq", uint64(ent.CreatedAtModSeq)),
			zap.Uint64("deleted_moseq", uint64(ent.DeletedAtModSeq)),
		)

		if ent.SeqNum == 0 {
			panic("missing SeqNum for IMAPUID " + strconv.Itoa(int(ent.IMAPUID)))
		}
		if s.mbox.Msgs == 0 {
			panic("sending expunge for empty mailbox view")
		}
		if s.mbox.Msgs < ent.SeqNum {
			panic("sending EXPUNGE for seqnum out of current connection range")
		}

		if err := w.WriteExpunge(ent.SeqNum); err != nil {
			return fmt.Errorf("failed to write expunge: %w", err)
		}

		if ent.IMAPUID == s.mbox.MaxUID {
			needMaxUIDUpd = true
		}
		s.mbox.Msgs--
	}

	if needMaxUIDUpd {
		res, err := s.b.messages.Search(ctx, s.accountID, s.mbox.FolderID, nil, searcher.Opts{
			ReturnMaxUID: true,
			At:           &s.mbox.At,
		})
		if err != nil {
			return fmt.Errorf("search max uid: %w", err)
		}
		s.mbox.MaxUID = res.MaxUID
	}

	s.mbox.At.DeletesAt = newAt

	return nil
}

func (s *session) applyNewMessageUpdates(ctx context.Context, w *imapserver.UpdateWriter, entries []folder.EntryChange) error {
	if len(entries) == 0 {
		return nil
	}

	log := contextlib.Logger(ctx)

	newAt := s.mbox.At
	newMaxUID := s.mbox.MaxUID

	hasNewMessages := false
	for i := len(entries) - 1; i >= 0; i-- {
		ent := entries[i]
		if ent.New == nil {
			continue
		}

		if newAt.CreatesAt < ent.New.CreatedAtModSeq {
			newAt.CreatesAt = ent.New.CreatedAtModSeq
		}
		hasNewMessages = true

		// XXX: ent.New.Seqnum here is incorrect as it is computed before EXPUNGEs are applied.

		log.Debug("new message in mailbox view",
			zap.Uint32("uid", ent.New.IMAPUID),
			zap.Uint64("modseq", uint64(ent.New.ModSeq)),
		)
		if ent.New.IMAPUID > newMaxUID {
			newMaxUID = ent.New.IMAPUID
		}
		s.mbox.Msgs++
	}

	if hasNewMessages {
		log.Debug("sending new messages count", zap.Uint32("msgs_count", s.mbox.Msgs))
		if err := w.WriteNumMessages(s.mbox.Msgs); err != nil {
			return fmt.Errorf("failed to write num messages: %w", err)
		}
	}

	s.mbox.MaxUID = newMaxUID
	// Entries created and deleted since the previous poll were never announced
	// and must not be reported as EXPUNGE once CreatesAt moves past them.
	//
	// This relies on modseq order matching commit order: every deletion with
	// deleted_at_modseq <= CreatesAt must already be visible by now, i.e. it
	// was reported by applyExpungeUpdates above or it belongs to an entry
	// created after the client's snapshot. Repositories guarantee that by
	// allocating the modseq in the same transaction as the write it orders
	// (see messageusecase.DeleteByIDs and message/service/flags Flags); without
	// that, an append could commit a higher modseq while an older deletion is
	// still pending, and this advance would silently discard it.
	if hasNewMessages && newAt.DeletesAt < newAt.CreatesAt {
		newAt.DeletesAt = newAt.CreatesAt
	}
	s.mbox.At = newAt

	return nil
}

func (s *session) applyFlagUpdates(ctx context.Context, w *imapserver.UpdateWriter, entries []folder.EntryChange) error {
	log := contextlib.Logger(ctx)
	newAt := s.mbox.At

	fetchFlagsID := make([]uint32, 0, len(entries))
	for i := len(entries) - 1; i >= 0; i-- {
		ent := entries[i]
		if ent.Updated == nil {
			continue
		}

		// ent.At is the message modseq (entry modseq never changes on flag updates).
		if newAt.UpdatesAt < ent.At {
			newAt.UpdatesAt = ent.At
		}
		if s.mbox.SkipFlagUpdateUntil[ent.Updated.IMAPUID] >=
			ent.At {
			log.Debug("skipped flag update",
				zap.Stringer("msg_id", ent.Updated.MsgID),
				zap.Uint64("modseq", uint64(ent.Updated.ModSeq)))
			continue
		}
		fetchFlagsID = append(fetchFlagsID, ent.Updated.IMAPUID)
	}
	if len(fetchFlagsID) != 0 {
		log.Debug("fetching updated flags",
			zap.Any("msg_ids", fetchFlagsID),
			zap.Stringer("at", newAt),
		)

		fetched, err := s.b.messages.Fetch(ctx, s.accountID, s.mbox.FolderID, folder.Range{
			Values: fetchFlagsID,
			At:     &newAt,
		}, 0, true, message.PartialMsgFlags)
		if err != nil {
			return fmt.Errorf("failed to fetch changes: %w", err)
		}

		if err := s.updateUsedFlags(ctx, w, fetched); err != nil {
			return fmt.Errorf("failed to update used flags: %w", err)
		}

		for _, msg := range fetched {
			err := w.WriteMessageFlags(msg.Entry.SeqNum, imap.UID(msg.Entry.IMAPUID), stringListAsFlags(msg.Msg.Flags), uint64(msg.Msg.ModSeq))
			if err != nil {
				return fmt.Errorf("failed to write flags: %w", err)
			}
		}
	}

	s.mbox.SkipFlagUpdateUntil = map[uint32]folder.ModSeq{}
	s.mbox.At = newAt

	return nil
}

func (s *session) updateUsedFlags(_ context.Context, w *imapserver.UpdateWriter, from []messageusecase.FetchedMessage) error {
	hasNewFlags := false

	for _, msg := range from {
		for _, flag := range msg.Msg.Flags {
			_, alreadyUsed := s.mbox.UsedFlagsMap[flag]
			if !alreadyUsed {
				s.mbox.UsedFlags = append(s.mbox.UsedFlags, flag)
				s.mbox.UsedFlagsMap[flag] = struct{}{}
				hasNewFlags = true
			}
		}
	}

	// As an optimization, we never check for removed flags
	// that would require running a search for each flag in usedFlags separately.
	// while RFC doesn't prohibit having stale flags there.

	if hasNewFlags {
		if err := w.WriteMailboxFlags(stringListAsFlags(s.mbox.UsedFlags)); err != nil {
			return fmt.Errorf("failed to write updated flags: %w", err)
		}
	}

	return nil
}

func (s *session) updateRecents(ctx context.Context, w *imapserver.UpdateWriter) error {
	if s.enabledCaps.Has(imap.CapIMAP4rev2) {
		return nil
	}
	var (
		newRecents recent.Set
		err        error
	)

	log := contextlib.Logger(ctx)

	if s.mbox.ReadOnly {
		newRecents, err = s.b.recents.GetRecents(ctx, s.mbox.FolderID, s.mbox.At.CreatesAt)
	} else {
		newRecents, err = s.b.recents.PopRecents(ctx, s.mbox.FolderID, s.mbox.At.CreatesAt)
	}
	if err != nil {
		log.Error("failed to fetch new recents", zap.Error(err))
	} else if newRecents.Len() > 0 {
		log.Debug("added new recent entries", zap.Int("count", newRecents.Len()))
		s.mbox.Recents.MergeWith(&newRecents)

		// Validate that all entries still exist. if they are gone - we should remove them
		// from the list.
		msgs, err := s.b.messages.Fetch(
			ctx, s.accountID, s.mbox.FolderID, s.mbox.recentsRange(), 0, false,
			message.PartialMsgMinimal,
		)
		if err != nil {
			return fmt.Errorf("failed to fetch new recents: %w", err)
		}
		newSet := recent.Set{}
		for _, msg := range msgs {
			newSet.Add(msg.Entry.IMAPUID)
		}
		s.mbox.Recents = newSet

		if err := w.WriteNumRecent(uint32(s.mbox.Recents.Len())); err != nil {
			return err
		}
	}

	return nil
}

func (s *session) applyUpdates(ctx context.Context, w *imapserver.UpdateWriter, entries []folder.EntryChange, allowExpunge bool) error {
	log := contextlib.Logger(ctx)
	initialAt := s.mbox.At

	if allowExpunge {
		if err := s.applyExpungeUpdates(ctx, w, entries); err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return fmt.Errorf("applyExpungeUpdates: %w", err)
		}
	}

	if err := s.applyNewMessageUpdates(ctx, w, entries); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return fmt.Errorf("applyNewMessageUpdates: %w", err)
	}

	if err := s.applyFlagUpdates(ctx, w, entries); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return fmt.Errorf("applyFlagUpdates: %w", err)
	}

	if err := s.updateRecents(ctx, w); err != nil {
		log.Error("error in updateRecents", zap.Error(err))
		return s.c.Bye("Poll failed, terminating connection to prevent corruption")
	}

	log.Debug("synchronized",
		zap.Stringer("initial", initialAt),
		zap.Stringer("new", s.mbox.At))
	return nil
}

func (s *session) Poll(w *imapserver.UpdateWriter, allowExpunge bool) error {
	if !s.mbox.isOpen() {
		return nil
	}

	ctx, task := trace.NewTask(s.ctx, "maddy-storage/imap2.Poll")
	defer task.End()

	log := contextlib.Logger(ctx).WithLazy(
		zap.Stringer("imap_selected_id", s.mbox.FolderID),
		zap.Uint32("msgs_count", s.mbox.Msgs),
	)
	ctx = contextlib.WithLogger(ctx, log)

	changeMask := folder.ChangeMessageUpdated
	if allowExpunge {
		changeMask |= folder.ChangeNewMessage | folder.ChangeMessageDeleted
	}
	entries, err := s.b.watcher.Sync(
		ctx, []uuid.UUID{s.mbox.FolderID},
		s.mbox.At, changeMask,
	)
	if err != nil {
		if errors.Is(err, folder.ErrSyncTooStale) {
			log.Error("connection state is too stale to correctly synchronize")
			return s.c.Bye("Connection state is too stale to correctly synchronize with current server state")
		}
		if errors.Is(err, context.Canceled) {
			log.Debug("session context cancelled, interrupting sync", zap.Error(err))
			return nil
		}
		log.Error("watcher error, ignoring updates", zap.Error(err))
		return nil
	}

	if err := s.applyUpdates(ctx, w, entries, allowExpunge); err != nil {
		log.Error("failed to apply updates", zap.Error(err))
		return s.c.Bye("Poll failed, dropping connection to avoid synchronization issues")
	}

	return nil
}

func (s *session) Idle(w *imapserver.UpdateWriter, stop <-chan struct{}) error {
	ctx, task := trace.NewTask(s.ctx, "maddy-storage/imap2.Idle")
	defer task.End()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	log := contextlib.Logger(ctx).WithLazy(
		zap.String("imap_command", "IDLE"),
		zap.Stringer("imap_selected_id", s.mbox.FolderID),
	)
	ctx = contextlib.WithLogger(ctx, log)

	go func() {
		<-stop
		cancel(errIdleStopped)
	}()

	for {
		entries, err := s.b.watcher.Wait(
			ctx, []uuid.UUID{s.mbox.FolderID},
			s.mbox.At,
			folder.ChangeAllMessage,
		)
		if err != nil {
			log.Error("watcher error, ignoring updates", zap.Error(err))
			time.Sleep(5 * time.Second)
			continue
		}

		err = s.applyUpdates(ctx, w, entries, true)
		if err != nil {
			log.Error("failed to apply updates", zap.Error(err))
			return s.c.Bye("IDLE failed, dropping connection to avoid synchronization issues")
		}
	}
}
