package searchersqlite

import (
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	j "github.com/go-jet/jet/v2/sqlite"
)

// searcherKernel is the SQLite implementation of foldercore.Kernel for the
// shared VisibleAt/SeqNumsWhere predicates. The searcher's own date and flag
// predicates stay here; only the shared foldercore helpers need these three
// members.
type searcherKernel struct{}

func (searcherKernel) ULID(id uuid.UUID) j.BlobExpression {
	return sqlite.ULID(id)
}

func (searcherKernel) LikeEscape(col j.Column, pattern, escape string) j.BoolExpression {
	return sqlite.LikeEscape(col, pattern, escape)
}

func (searcherKernel) NullBytea() j.BlobExpression {
	return j.BlobExp(j.NULL)
}

var _ foldercore.Kernel = searcherKernel{}
