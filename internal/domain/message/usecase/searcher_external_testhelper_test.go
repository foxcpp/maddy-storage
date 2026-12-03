package messageusecase_test

import (
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	metaonlypostgres "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/postgres"
	searchersqlite "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
)

// newSearcher builds the metaonly searcher for the backend selected by
// -test.db, so these external tests exercise the same production path on both
// arms.
func newSearcher(db sqlcommon.DB) searcher.Searcher {
	if testrepos.DBImplementation() == "postgres" {
		return metaonlypostgres.New(db, metaonlypostgres.Cfg{})
	}
	return searchersqlite.New(db, searchersqlite.Cfg{})
}
