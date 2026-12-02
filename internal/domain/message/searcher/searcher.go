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

	// ModSeq of the message identified by MinUID/MaxUID. Both are only
	// meaningful when the corresponding boundary was requested
	// (Opts.ReturnMinUID / Opts.ReturnMaxUID), since they are recorded as the
	// boundary moves. RFC 4731 §3.2 needs them: with a single MIN or MAX
	// result option the MODSEQ result option carries that message's modseq
	// rather than the highest among all matches.
	MinModSeq, MaxModSeqOfBound folder.ModSeq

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
		res.MaxModSeqOfBound = ent.ModSeq
	}
	if opts.ReturnMinUID && (res.MinUID > ent.UID || res.MinUID == 0) {
		res.MinUID = ent.UID
		res.MinSeq = ent.SeqNum
		res.MinModSeq = ent.ModSeq
	}
	if opts.ReturnModSeq && (res.MaxModSeq < ent.ModSeq || res.MaxModSeq == 0) {
		res.MaxModSeq = ent.ModSeq
	}
	if opts.ReturnTotalSize {
		res.TotalSize += ent.TotalSize
	}
}

// ModSeq selects the mod-sequence value to report alongside a SEARCH result,
// per RFC 4731 §3.2.
//
// When the command carried result options together with a MODSEQ criterion,
// that section overrides RFC 7162 §3.1.6 and picks the value by what was
// asked for:
//
//   - a single MIN or MAX: the modseq of that found message;
//   - MIN and MAX together without ALL/COUNT: the higher of the two;
//   - otherwise: the highest among all returned messages.
//
// Note that MIN+COUNT and MAX+COUNT fall into the last case: "a single MIN or
// MAX result option" means only that one option was requested, which the
// RFC 4731 §3.2 example a4 ("RETURN (MIN COUNT)") confirms.
func (res *SearchResult) ModSeq(returnMin, returnMax, returnAll, returnCount bool) folder.ModSeq {
	if returnMin && !returnMax && !returnAll && !returnCount {
		return res.MinModSeq
	}
	if returnMax && !returnMin && !returnAll && !returnCount {
		return res.MaxModSeqOfBound
	}
	if returnMin && returnMax && !returnAll && !returnCount {
		return max(res.MinModSeq, res.MaxModSeqOfBound)
	}
	return res.MaxModSeq
}

type Searcher interface {
	Search(ctx context.Context, accountID uuid.UUID, cond *Cond, opts Opts) (SearchResult, error)

	// Optimized shortcuts for IMAP4rev1.

	SearchFolder(ctx context.Context, accountID, folderID uuid.UUID, opts Opts) (SearchResult, error)
	SearchFlag(ctx context.Context, accountID, folderID uuid.UUID, flag string, opts Opts) (SearchResult, error)
	SearchWithoutFlag(ctx context.Context, accountID, folderID uuid.UUID, flag string, opts Opts) (SearchResult, error)

	Tx(ctx context.Context, inTx func(ctx context.Context, s Searcher) error) error
}
