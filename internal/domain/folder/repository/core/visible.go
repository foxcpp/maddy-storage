package foldercore

import (
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	j "github.com/go-jet/jet/v2/sqlite"
)

// VisibleAt limits entries to the ones existing at the account state
// identified by "at" and "deletesAt" modseqs.
//
// It is shared by the folder repository and the metaonly searcher: the two
// copies had already drifted, and the sequence-number logic is where a
// divergence is silent data corruption rather than a compile error.
func VisibleAt(c EntryColumns, at *folder.ModSeqState) j.BoolExpression {
	if at == nil {
		// nil, not j.Bool(true), would panic when ANDed; a true predicate is
		// the identity for AND and serializes no stray placeholder.
		return j.Bool(true)
	}

	deletesAt := at.DeletesAt
	if deletesAt == 0 {
		deletesAt = at.CreatesAt
	}

	// TODO: We need a separate ModSeq for tracking message deletion since message
	// can be updated in a session that still has it available, incorrectly bringing
	// the EXPUNGEd message back into view of a connection that should not see it.

	return c.CreatedAtModSeq.LT_EQ(j.Int(int64(at.CreatesAt))).
		AND(c.DeletedAtModSeq.IS_NULL().OR(c.DeletedAtModSeq.GT(j.Int(int64(deletesAt)))))
}

// SeqNumsWhere builds the WHERE clause of the sequence-number window. If
// folders is empty, all folders are numbered; otherwise the window is scoped to
// those folders. The folder repository passes a single-element slice (one folder
// equals the EQ it emitted before), the searcher passes zero or many.
//
// maxUID, when non-zero, stops the numbering at that UID. Sequence numbers are
// positional (the count of visible entries with a lower UID), so entries above
// the highest UID the query can match cannot affect any sequence number the
// caller receives. Bounding the window this way keeps a fetch of a handful of
// entries from numbering the whole folder.
//
// The caller must have set at; a nil state is a programming error because
// sequence numbers are defined only against a snapshot.
func SeqNumsWhere(c EntryColumns, folders []uuid.UUID, at *folder.ModSeqState, maxUID uint32, k DBHelpers) j.BoolExpression {
	if at == nil {
		panic("ranges.At must be set to use ranges.SeqNum or returnSeq")
	}

	where := VisibleAt(c, at)
	if len(folders) != 0 {
		ids := make([]j.Expression, len(folders))
		for i, id := range folders {
			ids[i] = k.ULID(id)
		}
		where = c.FolderID.IN(ids...).AND(where)
	}
	if maxUID != 0 {
		where = where.AND(c.UID.LT_EQ(j.Int(int64(maxUID))))
	}

	return where
}
