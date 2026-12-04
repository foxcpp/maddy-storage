package foldersqlite

import (
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
)

// dbHelpersImpl is the SQLite implementation of foldercore.DBHelpers.
type dbHelpersImpl struct{}

func (dbHelpersImpl) ULID(id uuid.UUID) j.BlobExpression {
	return sqlite.ULID(id)
}

func (dbHelpersImpl) LikeEscape(col j.Column, pattern, escape string) j.BoolExpression {
	return sqlite.LikeEscape(col, pattern, escape)
}

func (dbHelpersImpl) NullBytes() j.BlobExpression {
	return j.BlobExp(j.NULL)
}

// columnsFrom fills the dialect-neutral column struct from the generated table.
// It is the only place in this package that names table.Folders.
func columnsFrom(t *table.FoldersTable) foldercore.FoldersColumns {
	return foldercore.FoldersColumns{
		ID:         t.ID,
		ParentID:   t.ParentID,
		AccountID:  t.AccountID,
		Name:       t.Name,
		Path:       t.Path,
		Role:       t.Role,
		Subscribed: t.Subscribed,
		SortOrder:  t.SortOrder,
		CreatedAt:  t.CreatedAt,
	}
}

// entryColumnsFrom fills the dialect-neutral entry column struct.
func entryColumnsFrom(e *table.FolderEntriesTable) foldercore.EntryColumns {
	return foldercore.EntryColumns{
		FolderID:        e.FolderID,
		MessageID:       e.MessageID,
		UID:             e.UID,
		ModSeq:          e.Modseq,
		CreatedAtModSeq: e.CreatedAtModseq,
		DeletedAtModSeq: e.DeletedAtModseq,
	}
}
