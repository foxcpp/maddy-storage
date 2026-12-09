package messageusecase

import (
	"fmt"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/locker"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	"github.com/foxcpp/maddy-storage/internal/domain/message/service/body"
	"github.com/foxcpp/maddy-storage/internal/domain/message/service/flags"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
)

const (
	defaultInlineMaxPartSize     = 8192            // 8 KiB
	defaultMemoryBufferMaxSize   = 1 * 1024 * 1024 // 1 MiB
	defaultMaxPartNesting        = 10
	defaultDeletedEntryRetention = time.Hour
)

type Config struct {
	InlineMaxPartSize   int
	MemoryBufferMaxSize int64
	MaxPartNesting      int

	// How long a soft-deleted folder entry keeps its message alive after
	// EXPUNGE before cleanup may remove the entry and, if
	// nothing else references it, the message.
	DeletedEntryRetention time.Duration

	// Deduplicate controls content-addressed storage of external parts. The zero
	// value disables it and reproduces the behaviour of a build without the
	// feature.
	Deduplicate dedup.Config

	// Compress controls how newly stored part bodies are encoded. The zero
	// value disables it and stores bodies verbatim.
	Compress compress.Config

	// DefaultQuotas are the account-wide limits used when an account has no
	// override. The composition layer copies them from the single configured
	// default so no use case owns the policy.
	DefaultQuotas quota.EffectiveQuota
}

// bodyConfig projects the part-staging limits into the body service. It is
// idempotent because New already applied the defaults to the receiver.
func (c Config) bodyConfig() body.Config {
	return body.Config{
		InlineMaxPartSize:   c.InlineMaxPartSize,
		MemoryBufferMaxSize: c.MemoryBufferMaxSize,
		MaxPartNesting:      c.MaxPartNesting,
		Deduplicate:         c.Deduplicate,
	}
}

var (
	ErrQuotaExceeded   = quota.ErrQuotaExceeded
	ErrMessageTooLarge = quota.ErrMessageTooLarge
)

type repoProvider interface {
	Folder() folder.Repo
	IMAPFolder() folder.IMAPRepo
	Message() message.Repo
	Quota() quota.Repo
	repos.HasTx
}

// The use case's repository container is a superset of what the services need,
// so the same value wires all of them.
var (
	_ flags.Repos     = repoProvider(nil)
	_ body.OrphanRepo = repoProvider(nil)
)

type Usecase struct {
	cfg      Config
	repos    repoProvider
	searcher searcher.Searcher

	// blobStore, tempStore and blobLocker are the dependencies New builds the
	// body services from. No production code reads them directly anymore; the
	// test helpers that rewire the services do.
	blobStore  blob.Store
	tempStore  blob.Store
	blobLocker locker.Locker

	flagOps  *flags.Flags
	renderer *body.Renderer
	stager   *body.Stager
	gc       *body.BlobGC
}

func New(
	cfg Config,
	repos repoProvider,
	searcher searcher.Searcher,
	blobStore blob.Store,
	tempStore blob.Store,
	blobLocker locker.Locker,
) (Usecase, error) {
	codec, err := compress.New(cfg.Compress)
	if err != nil {
		return Usecase{}, fmt.Errorf("init part codec: %w", err)
	}

	dedupStore, err := dedup.New(cfg.Deduplicate, blobStore, tempStore)
	if err != nil {
		return Usecase{}, err
	}

	uc := Usecase{
		cfg:        cfg,
		repos:      repos,
		searcher:   searcher,
		blobStore:  blobStore,
		tempStore:  tempStore,
		blobLocker: blobLocker,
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
	if uc.cfg.DeletedEntryRetention == 0 {
		uc.cfg.DeletedEntryRetention = defaultDeletedEntryRetention
	}

	uc.flagOps = flags.New(repos)
	uc.renderer = body.NewRenderer(blobStore, codec)
	uc.gc = body.NewBlobGC(blobStore, blobLocker, repos)
	uc.stager = body.NewStager(uc.cfg.bodyConfig(), blobStore, tempStore, blobLocker, codec, dedupStore, uc.gc)
	return uc, nil
}

type CreateData struct {
	Folder *folder.Folder
	IMAP   *folder.IMAPFolder
	Entry  *folder.Entry
	Msg    *message.Msg
}
