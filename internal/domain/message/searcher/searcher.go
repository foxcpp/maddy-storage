package searcher

import (
	"context"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
)

type FoundMsg struct {
	FolderID  uuid.UUID
	SeqNum    uint32 // requires Opts.ReturnSeqNums
	UID       uint32
	ModSeq    folder.ModSeq
	MessageID uuid.UUID
	UpdatedAt time.Time
	TotalSize int64
	DeletedAt time.Time // May be set if used with Opts.At/DeletesAt, means that the message was actually removed.
}

type Opts struct {
	ReturnAll       bool
	ReturnCount     bool
	ReturnMaxUID    bool
	ReturnMinUID    bool
	ReturnTotalSize bool
	ReturnModSeq    bool
	GroupByFolder   bool // Return aggregated results per folder.

	// Calculate and return per-folder message sequence numbers
	// based on folder state at given point in time.
	ReturnSeqNums bool
	At            *folder.ModSeqState

	Sort []SortKey // Only used with ReturnAll
}

type SearchResult struct {
	All            []FoundMsg
	Count          uint32
	MinUID, MaxUID uint32
	MinSeq, MaxSeq uint32
	TotalSize      int64
	MaxModSeq      folder.ModSeq

	ByFolder map[uuid.UUID]*SearchResult
}

func (res *SearchResult) Add(opts *Opts, ent FoundMsg) {
	res.add(opts, ent)
	if opts.GroupByFolder {
		if res.ByFolder == nil {
			res.ByFolder = make(map[uuid.UUID]*SearchResult)
		}

		subRes := res.ByFolder[ent.FolderID]
		if subRes == nil {
			subRes = &SearchResult{}
			res.ByFolder[ent.FolderID] = subRes
		}
		subRes.add(opts, ent)
	}
}

func (res *SearchResult) add(opts *Opts, ent FoundMsg) {
	if opts.ReturnAll {
		res.All = append(res.All, ent)
	}
	if opts.ReturnCount {
		res.Count++
	}
	if opts.ReturnMaxUID && (res.MaxUID < ent.UID || res.MaxUID == 0) {
		res.MaxUID = ent.UID
		res.MaxSeq = ent.SeqNum
	}
	if opts.ReturnMinUID && (res.MinUID > ent.UID || res.MinUID == 0) {
		res.MinUID = ent.UID
		res.MinSeq = ent.SeqNum
	}
	if opts.ReturnModSeq && (res.MaxModSeq < ent.ModSeq || res.MaxModSeq == 0) {
		res.MaxModSeq = ent.ModSeq
	}
	if opts.ReturnTotalSize {
		res.TotalSize += ent.TotalSize
	}
}

type Searcher interface {
	Search(ctx context.Context, accountID uuid.UUID, cond *Cond, opts Opts) (SearchResult, error)

	// Optimized shortcuts for IMAP4rev1.

	SearchFolder(ctx context.Context, accountID, folderID uuid.UUID, opts Opts) (SearchResult, error)
	SearchFlag(ctx context.Context, accountID, folderID uuid.UUID, flag string, opts Opts) (SearchResult, error)
	SearchWithoutFlag(ctx context.Context, accountID, folderID uuid.UUID, flag string, opts Opts) (SearchResult, error)

	Tx(ctx context.Context, inTx func(ctx context.Context, s Searcher) error) error
}
