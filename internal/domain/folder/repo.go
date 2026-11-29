package folder

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
)

var (
	ErrNotFound           = storeerrors.NotExistsError{Text: "no such folder"}
	ErrAlreadyExists      = storeerrors.AlreadyExistsError{Text: "folder with such name already exists"}
	ErrHasChildren        = storeerrors.LogicError{Text: "cannot delete folder while children folders exist"}
	ErrEntryNotFound      = storeerrors.NotExistsError{Text: "no such folder entry"}
	ErrEntryAlreadyExists = storeerrors.AlreadyExistsError{Text: "folder entry already exists"}
	ErrDanglingEntry      = storeerrors.NotExistsError{Text: "folder entry refers to non-existing message or folder"}
)

type Range struct {
	Values    []uint32
	Intervals []NumInterval
	SeqNum    bool

	At *ModSeqState
}

func (r Range) String() string {
	if r.At != nil {
		return r.stringValues()
	}

	return r.stringValues() + " at " + r.At.String()
}

func (r Range) stringValues() string {
	builder := new(strings.Builder)
	if r.Values != nil {
		builder.WriteRune('[')
		for i, v := range r.Values {
			if i > 0 {
				builder.WriteRune(',')
			}
			builder.WriteString(strconv.FormatUint(uint64(v), 10))
		}
		builder.WriteRune(']')
	}
	if r.Intervals != nil {
		builder.WriteRune('[')
		for i, v := range r.Intervals {
			if i > 0 {
				builder.WriteRune(',')
			}
			builder.WriteString(v.String())
		}
	}
	if r.SeqNum {
		builder.WriteString("(seq)")
	}
	return builder.String()
}

func (r Range) Empty() bool {
	return len(r.Values) == 0 && len(r.Intervals) == 0
}

// MaxUID returns the highest IMAP UID a range can match. It returns 0 when the
// range is expressed in sequence numbers rather than UIDs, or when it does not
// limit UIDs at all.
func (r Range) MaxUID() uint32 {
	if r.SeqNum {
		return 0
	}

	var res uint32
	for _, v := range r.Values {
		res = max(res, v)
	}
	for _, inter := range r.Intervals {
		res = max(res, inter.Until)
	}
	return res
}

func (r Range) Includes(num uint32) bool {
	if slices.Contains(r.Values, num) {
		return true
	}
	for _, id := range r.Intervals {
		if num >= id.Since && num <= id.Until {
			return true
		}
	}

	return false
}

type NumInterval struct {
	Since uint32 // inclusive, != 0
	Until uint32 // inclusive, != 0
}

func (r NumInterval) String() string {
	return fmt.Sprintf("%d:%d", r.Since, r.Until)
}

type Filter struct {
	PathRegex    []*regexp.Regexp // Must be POSIX-compatible
	NameContains *string
	Path         *string // exact match
	PathPrefix   *string
	ParentID     *uuid.UUID
	ParentPath   *string
	Subscribed   *bool
	HasRole      *bool
	Role         *Role
}

type Order int

const (
	OrderBySortOrder Order = iota + 1
	OrderBySortOrderDesc
	OrderByCreatedAt
	OrderByCreatedAtDesc
	OrderByName
	OrderByNameDesc
)

func (o Order) Less(lhs, rhs *Folder) bool {
	switch o {
	case OrderBySortOrder:
		return lhs.SortOrder < rhs.SortOrder
	case OrderBySortOrderDesc:
		return lhs.SortOrder >= rhs.SortOrder
	case OrderByCreatedAt:
		return lhs.CreatedAt.Before(rhs.CreatedAt)
	case OrderByCreatedAtDesc:
		return !lhs.CreatedAt.Before(rhs.CreatedAt)
	case OrderByName:
		return strings.Compare(lhs.Name, rhs.Name) == -1
	case OrderByNameDesc:
		return strings.Compare(lhs.Name, rhs.Name) != -1
	default:
		panic("unknown sort order")
	}
}

func (o Order) Compare(lhs, rhs *Folder) int {
	switch o {
	case OrderBySortOrder:
		return cmp.Compare(lhs.SortOrder, rhs.SortOrder)
	case OrderBySortOrderDesc:
		return cmp.Compare(lhs.SortOrder, rhs.SortOrder)
	case OrderByCreatedAt:
		return lhs.CreatedAt.Compare(rhs.CreatedAt)
	case OrderByCreatedAtDesc:
		return rhs.CreatedAt.Compare(lhs.CreatedAt)
	case OrderByName:
		return strings.Compare(lhs.Name, rhs.Name)
	case OrderByNameDesc:
		return strings.Compare(lhs.Name, rhs.Name)
	default:
		panic("unknown sort order")
	}
}

type RenamedFolder struct {
	ID      uuid.UUID
	OldPath string
	NewPath string
}

type DeletedFolder struct {
	ID   uuid.UUID
	Path string
}

// ModSeqState is a client's view of a folder: only entries created at or
// before CreatesAt, not deleted at or before DeletesAt and not updated at or
// before UpdatesAt are visible through it.
//
// The cursors depend on modseq order matching commit order: a consumer advances
// them monotonically, so a change that commits with a lower modseq after one
// with a higher modseq has already been observed is invisible forever. Every
// repository that allocates a modseq with NextModSeq must therefore commit the
// allocation together with the change it orders, in one transaction.
type ModSeqState struct {
	CreatesAt ModSeq
	UpdatesAt ModSeq
	DeletesAt ModSeq
}

func (s ModSeqState) String() string {
	return fmt.Sprintf("%d:%d:%d", s.CreatesAt, s.UpdatesAt, s.DeletesAt)
}

type Repo interface {
	GetByID(ctx context.Context, id uuid.UUID) (*Folder, error)
	GetByPath(ctx context.Context, accountID uuid.UUID, path string) (*Folder, error)
	GetByAccount(ctx context.Context, accountID uuid.UUID, f Filter, order Order) ([]Folder, error)
	CountByAccount(ctx context.Context, accountID uuid.UUID, f Filter) (int, error)

	Create(ctx context.Context, folder *Folder) error
	Update(ctx context.Context, folder *Folder) error
	Delete(ctx context.Context, folderID uuid.UUID) error
	RenameMove(
		ctx context.Context, accountID uuid.UUID,
		oldParent, newParent *Folder,
		oldName, newName string,
	) ([]RenamedFolder, error)
	DeleteTree(ctx context.Context, accountID uuid.UUID, root string) ([]DeletedFolder, error)

	CountEntryByRange(ctx context.Context, folderID uuid.UUID, ranges Range) (int, error)
	GetEntryByRange(ctx context.Context, folderID uuid.UUID, ranges Range, returnSeq bool) ([]Entry, error)
	GetEntryByIDs(ctx context.Context, folderID uuid.UUID, msgIDs []uuid.UUID) ([]Entry, error)
	CreateEntry(ctx context.Context, entry ...Entry) error
	ReplaceEntries(ctx context.Context, old []Entry, new []Entry, modSeq ModSeq) error
	DeleteEntryByIDs(ctx context.Context, folderID uuid.UUID, ids []uuid.UUID, modSeq ModSeq) ([]Entry, error)
	DeleteEntryByRange(ctx context.Context, folderID uuid.UUID, ranges Range, returnSeq bool, modSeq ModSeq) ([]Entry, error)
	TouchEntries(ctx context.Context, folderID uuid.UUID, ids []uuid.UUID, modSeq ModSeq) (map[uuid.UUID]ModSeq, error)
	CurrentModSeq(ctx context.Context, folderID uuid.UUID) (ModSeqState, error)

	// EntryTotals returns the number of live (not soft-deleted) entries in the
	// given folders and the sum of their messages' total_size. It runs on the
	// receiver's transaction, so it can join a caller's write transaction.
	EntryTotals(ctx context.Context, folderIDs []uuid.UUID) (count uint32, size uint64, err error)

	DeletedEntries(ctx context.Context, folderID uuid.UUID, deletedLt time.Time, limit int) ([]Entry, error)

	// PurgeDeletedEntries permanently removes the tombstones of the given UIDs
	// that are still deleted and whose deletion is older than deletedLt, and
	// returns them. Expired tombstones have to disappear eventually: keeping
	// them makes DeletedEntries select the same rows forever.
	PurgeDeletedEntries(ctx context.Context, folderID uuid.UUID, uids []uint32, deletedLt time.Time) ([]Entry, error)

	UsedFlags(ctx context.Context, folderID uuid.UUID, at *ModSeqState) ([]string, error)

	Tx(ctx context.Context, readOnly bool, f func(r Repo) error) error
}
