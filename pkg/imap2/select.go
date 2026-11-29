package imap2

import (
	"context"
	"runtime/trace"

	"github.com/emersion/go-imap/v2"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"go.uber.org/zap"
)

var predefinedFlags = []imap.Flag{
	imap.FlagDeleted, imap.FlagFlagged, imap.FlagAnswered,
	imap.FlagDraft, imap.FlagSeen,
}

func (s *session) Select(mailbox string, options *imap.SelectOptions) (*imap.SelectData, error) {
	ctx, task := trace.NewTask(s.ctx, "maddy-storage/imap2.Select")
	defer task.End()

	log := s.log.WithLazy(
		zap.String("imap_command", "SELECT"),
		zap.String("imap_mailbox", mailbox),
		zap.Any("imap_opts", options))
	ctx = contextlib.WithLogger(ctx, log)

	s.enabledCaps = s.c.EnabledCaps()

	if s.mbox.isOpen() {
		if err := s.unselect(ctx); err != nil {
			log.Error("unselect failed", zap.Error(err))
			return nil, s.c.Bye("Unselect failed, connection is in unknown state")
		}
	}

	info, err := s.b.messages.FetchFolderInfo(ctx, s.accountID, mailbox,
		messageusecase.InfoOpts{
			CountMsgs:      true,
			ReturnIMAPMeta: true,
			ReturnMaxUID:   true,
			ReturnModSeq:   true,
			UsedFlags:      true,
		})
	if err != nil {
		return nil, s.asIMAPError(err)
	}

	folderFlags := make([]string, 0, len(predefinedFlags)+len(info.UsedFlags))
	usedFlagsMap := make(map[string]struct{}, len(info.UsedFlags))
	for _, flag := range predefinedFlags {
		folderFlags = append(folderFlags, string(flag))
		usedFlagsMap[string(flag)] = struct{}{}
	}
	for _, val := range info.UsedFlags {
		if _, ok := usedFlagsMap[val]; ok {
			continue
		}
		folderFlags = append(folderFlags, val)
		usedFlagsMap[val] = struct{}{}
	}

	var recents recent.Set
	if !s.enabledCaps.Has(imap.CapIMAP4rev2) {
		if options.ReadOnly {
			recents, err = s.b.recents.GetRecents(ctx, info.Folder.ID, info.ModSeq.CreatesAt)
		} else {
			recents, err = s.b.recents.PopRecents(ctx, info.Folder.ID, info.ModSeq.CreatesAt)
		}
		if err != nil {
			log.Error("failed to read recents, no flags will be set for this session", zap.Error(err))
		}
	}

	s.mbox = selectedMbox{
		FolderID:          info.Folder.ID,
		At:                info.ModSeq,
		Msgs:              info.Msgs,
		MaxUID:            info.MaxUID,
		Recents:           recents,
		ReadOnly:          options.ReadOnly,
		SavedSearchResult: imap.UIDSetNum(),
		UsedFlags:         folderFlags,
		UsedFlagsMap:      usedFlagsMap,

		SkipExpunges:        map[uint32]struct{}{},
		SkipFlagUpdateUntil: map[uint32]folder.ModSeq{},
	}

	log.Info(
		"folder open",
		zap.Stringer("folder_id", s.mbox.FolderID),
		zap.Stringer("at", info.ModSeq),
	)

	// TODO: Use read-only flag for optimizations.

	data := &imap.SelectData{
		Flags:          stringListAsFlags(folderFlags),
		PermanentFlags: stringListAsFlags(append(folderFlags, `\*`)),
		NumMessages:    info.Msgs,
		NumRecent:      uint32(recents.Len()),
		UIDNext:        imap.UID(info.IMAP.UIDNext),
		UIDValidity:    info.IMAP.UIDValidity,
		List: &imap.ListData{
			Attrs:   nil,
			Delim:   rune(folder.PathSeparator[0]),
			Mailbox: info.Folder.Path,
		},
	}

	// NoModSeq is deliberately left false: this storage always has modseq data.
	if s.condStoreEnabled() && info.IMAP != nil {
		data.HighestModSeq = uint64(info.IMAP.HighestModSeq)
	}

	return data, nil
}

func (s *session) Unselect() error {
	ctx, task := trace.NewTask(s.ctx, "maddy-storage/imap2.Unselect")
	defer task.End()

	return s.unselect(ctx)
}

func (s *session) unselect(_ context.Context) error {
	s.mbox = selectedMbox{}
	return nil
}
