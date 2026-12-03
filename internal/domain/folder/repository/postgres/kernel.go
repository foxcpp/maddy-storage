package folderpostgres

import (
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/kernel"
	ps "github.com/go-jet/jet/v2/postgres"
)

// kern is the PostgreSQL dialect kernel the shared foldercore predicates call
// into. Its ULID/NullBytea come from the shared kernel package and its
// LikeEscape emits ILIKE (design D5).
var kern = postgresKernel{}

// postgresKernel implements foldercore.Kernel for PostgreSQL.
type postgresKernel struct{}

func (postgresKernel) ULID(id uuid.UUID) ps.ByteaExpression {
	return kernel.ULID(id)
}

func (postgresKernel) LikeEscape(col ps.Column, pattern, escape string) ps.BoolExpression {
	return kernel.LikeEscape(col, pattern, escape)
}

func (postgresKernel) NullBytea() ps.ByteaExpression {
	return kernel.NullBytea()
}

var _ foldercore.Kernel = postgresKernel{}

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
