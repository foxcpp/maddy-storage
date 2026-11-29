package messageusecase

import (
	"context"
	"fmt"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
)

type InfoOpts struct {
	At *folder.ModSeqState

	ReturnNamespace bool
	ReturnIMAPMeta  bool
	ReturnMaxUID    bool
	CountMsgs       bool
	CountDeleted    bool
	CountUnseen     bool
	CountSize       bool
	UsedFlags       bool
	ReturnModSeq    bool
}

type FolderInfo struct {
	Folder    *folder.Folder
	Namespace *folder.Namespace
	IMAP      *folder.IMAPFolder
	UsedFlags []string

	MaxUID      uint32
	Msgs        uint32
	Size        int64
	DeletedMsgs uint32
	DeletedSize int64
	UnseenMsgs  uint32

	ModSeq folder.ModSeqState
}

func (uc *Usecase) fetchFolderInfo(ctx context.Context, f *folder.Folder, opts InfoOpts) (FolderInfo, error) {
	info := FolderInfo{
		Folder: f,
	}

	if opts.At == nil || opts.ReturnModSeq {
		modSeq, err := uc.repos.Folder().CurrentModSeq(ctx, f.ID)
		if err != nil {
			return FolderInfo{}, fmt.Errorf("fetch current mod seq: %w", err)
		}

		if opts.At == nil {
			opts.At = &modSeq
		}
		info.ModSeq = modSeq
	}

	if opts.ReturnIMAPMeta {
		imap, err := uc.repos.IMAPFolder().GetIMAPFolder(ctx, f.ID)
		if err != nil {
			return FolderInfo{}, fmt.Errorf("get imap folder: %w", err)
		}
		info.IMAP = &imap
	}

	if opts.UsedFlags {
		flags, err := uc.repos.Folder().UsedFlags(ctx, f.ID, &info.ModSeq)
		if err != nil {
			return FolderInfo{}, fmt.Errorf("failed to get used flags (%v): %w",
				f.ID, err)
		}
		info.UsedFlags = flags
	}

	var folderStats, unseenStats, deletedStats searcher.SearchResult
	if opts.CountMsgs || opts.CountDeleted || opts.CountUnseen || opts.CountSize || opts.ReturnMaxUID {
		var err error
		folderStats, err = uc.searcher.SearchFolder(
			ctx, f.AccountID, f.ID,
			searcher.Opts{
				At:              opts.At,
				ReturnMaxUID:    opts.ReturnMaxUID,
				ReturnCount:     opts.CountMsgs,
				ReturnTotalSize: opts.CountSize,
			})
		if err != nil {
			return FolderInfo{}, fmt.Errorf("failed to fetch folder stats: %w", err)
		}

		if opts.CountUnseen {
			unseenStats, err = uc.searcher.SearchWithoutFlag(
				ctx, f.AccountID,
				f.ID, "\\Seen", searcher.Opts{
					At:          opts.At,
					ReturnCount: true,
				})
			if err != nil {
				return FolderInfo{}, fmt.Errorf("failed to fetch unseen stats: %w", err)
			}
		}
		if opts.CountDeleted {
			deletedStats, err = uc.searcher.SearchFlag(
				ctx, f.AccountID,
				f.ID, "\\Deleted", searcher.Opts{
					At:              opts.At,
					ReturnCount:     true,
					ReturnTotalSize: true,
				})
			if err != nil {
				return FolderInfo{}, fmt.Errorf("failed to fetch deleted stats: %w", err)
			}
		}
	}

	if opts.CountMsgs {
		info.Msgs = folderStats.Count
	}
	if opts.CountDeleted {
		info.DeletedMsgs = deletedStats.Count
		info.DeletedSize = deletedStats.TotalSize
	}
	if opts.CountUnseen {
		info.UnseenMsgs = unseenStats.Count
	}
	if opts.CountSize {
		info.Size = folderStats.TotalSize
	}
	if opts.ReturnMaxUID {
		info.MaxUID = folderStats.MaxUID
	}

	return info, nil
}

func (uc *Usecase) FetchFolderInfoByID(
	ctx context.Context, accountID, folderID uuid.UUID,
	opts InfoOpts,
) (FolderInfo, error) {
	f, err := uc.repos.Folder().GetByID(ctx, folderID)
	if err != nil {
		return FolderInfo{}, fmt.Errorf("failed to get folder (%v, %v): %w",
			accountID, folderID, err)
	}

	return uc.fetchFolderInfo(ctx, f, opts)
}

func (uc *Usecase) FetchFolderInfo(
	ctx context.Context, accountID uuid.UUID, folderPath string,
	opts InfoOpts,
) (FolderInfo, error) {
	f, err := uc.repos.Folder().GetByPath(ctx, accountID, folderPath)
	if err != nil {
		return FolderInfo{}, fmt.Errorf("failed to get folder (%v, %v): %w",
			accountID, folderPath, err)
	}

	return uc.fetchFolderInfo(ctx, f, opts)
}
