package messageusecase

import (
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/changelog"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
)

const (
	defaultInlineMaxPartSize   = 8192            // 8 KiB
	defaultMemoryBufferMaxSize = 1 * 1024 * 1024 // 1 MiB
	defaultMaxPartNesting      = 10
)

type Config struct {
	InlineMaxPartSize   int
	MemoryBufferMaxSize int64
	MaxPartNesting      int
}

type repoProvider interface {
	Folder() folder.Repo
	IMAPFolder() folder.IMAPRepo
	Message() message.Repo
	ChangeLog() changelog.Repo
	repos.HasTx
}

type Usecase struct {
	cfg       Config
	repos     repoProvider
	searcher  searcher.Searcher
	blobStore blob.Store
	tempStore blob.Store
}

func New(
	cfg Config,
	repos repoProvider,
	searcher searcher.Searcher,
	blobStore blob.Store,
	tempStore blob.Store,
) Usecase {
	uc := Usecase{
		cfg:       cfg,
		repos:     repos,
		searcher:  searcher,
		blobStore: blobStore,
		tempStore: tempStore,
	}
	if uc.cfg.InlineMaxPartSize == 0 {
		uc.cfg.InlineMaxPartSize = defaultInlineMaxPartSize
	}
	if uc.cfg.MemoryBufferMaxSize == 0 {
		uc.cfg.MemoryBufferMaxSize = defaultMemoryBufferMaxSize
	}
	if uc.cfg.MaxPartNesting == 0 {
		uc.cfg.MaxPartNesting = defaultMaxPartNesting
	}
	return uc
}

type CreateData struct {
	Folder *folder.Folder
	IMAP   *folder.IMAPFolder
	Entry  *folder.Entry
	Msg    *message.Msg
}
