package folderpostgres

import (
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	ps "github.com/go-jet/jet/v2/postgres"
)

// postgresHelpersImpl is the PostgreSQL dialect helper the shared foldercore predicates call
// into..
var postgresHelpersImpl = postgrsesHelpers{}

// postgrsesHelpers implements foldercore.DBHelpers for PostgreSQL.
type postgrsesHelpers struct{}

func (postgrsesHelpers) ULID(id uuid.UUID) ps.ByteaExpression {
	return postgres.UUID(id)
}

func (postgrsesHelpers) LikeEscape(col ps.Column, pattern, escape string) ps.BoolExpression {
	return postgres.LikeEscape(col, pattern, escape)
}

func (postgrsesHelpers) NullBytes() ps.ByteaExpression {
	return postgres.NullBytea()
}

var _ foldercore.DBHelpers = postgrsesHelpers{}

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
