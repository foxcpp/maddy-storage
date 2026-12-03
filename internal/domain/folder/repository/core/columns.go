package foldercore

import (
	"uuid"

	j "github.com/go-jet/jet/v2/sqlite"
)

// FoldersColumns is the subset of the folders table the predicates and the
// order keys need.
//
// Generated columns are aliased into internal/jet identically by both dialect
// packages (constraint 4 in core-contracts.md), so either dialect's table
// package can fill this struct. That is why core works with columns rather
// than with a Table.
type FoldersColumns struct {
	ID, ParentID, AccountID j.ColumnBlob
	Name, Path              j.ColumnString
	Role                    j.ColumnString // nullable
	Subscribed              j.ColumnInteger
	SortOrder, CreatedAt    j.ColumnInteger
}

// EntryColumns is the subset of folder_entries the modseq visibility and
// sequence-number predicates need.
type EntryColumns struct {
	FolderID, MessageID          j.ColumnBlob
	UID, ModSeq, CreatedAtModSeq j.ColumnInteger
	DeletedAtModSeq              j.ColumnInteger // nullable
}

// Kernel is the three dialect-specific primitives the shared predicates need.
// Each member genuinely differs between SQLite and PostgreSQL; everything else
// is dialect-neutral and lives in this package.
type Kernel interface {
	// ULID renders a UUID as the dialect's 16-byte binary literal:
	// sqlite j.Blob(id[:]), postgres ps.Bytea(id[:]).
	ULID(id uuid.UUID) j.BlobExpression
	// LikeEscape builds "col <LIKE|ILIKE> pattern ESCAPE <esc>".
	// PostgreSQL must emit ILIKE (design D5); SQLite emits LIKE.
	LikeEscape(col j.Column, pattern, escape string) j.BoolExpression
	// NullBytea is a typed SQL NULL for a bytea column:
	// sqlite j.BlobExp(j.NULL), postgres ps.ByteaExp(ps.NULL).
	NullBytea() j.BlobExpression
}
