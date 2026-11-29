package imap2

import (
	"crypto/tls"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const defaultAppendLimit = 100 * 1024 * 1024 // 100 MiB

type Config struct {
	ConnLogLevel zapcore.Level
	IODump       bool

	TLS          *tls.Config
	InsecureAuth bool

	// If SetAccountID is used or authentication is successful - create
	// account if it does not exist yet.
	AutoCreateAccounts bool

	DefaultAppendLimit uint32
}

type Backend struct {
	cfg Config
	log *zap.Logger

	accounts accountusecase.Account
	folders  folderusecase.Folder
	messages messageusecase.Usecase
	recents  recent.Tracker
	watcher  folder.Watcher
}

func New(
	cfg Config,
	log *zap.Logger,
	accounts accountusecase.Account,
	folders folderusecase.Folder,
	messages messageusecase.Usecase,
	recents recent.Tracker,
	watcher folder.Watcher,
) *Backend {
	if cfg.DefaultAppendLimit == 0 {
		cfg.DefaultAppendLimit = defaultAppendLimit
	}
	if cfg.ConnLogLevel == 0 {
		cfg.ConnLogLevel = zapcore.InfoLevel
	}

	return &Backend{
		cfg: cfg,
		log: log,

		accounts: accounts,
		folders:  folders,
		messages: messages,
		recents:  recents,
		watcher:  watcher,
	}
}

func (b *Backend) Options() *imapserver.Options {
	opts := &imapserver.Options{
		NewSession: b.newSession,
		Caps: imap.CapSet{
			imap.CapIMAP4rev1:    {},
			imap.CapIMAP4rev2:    {},
			imap.CapLiteralPlus:  {},
			imap.CapNamespace:    {},
			imap.CapUIDPlus:      {},
			imap.CapESearch:      {},
			imap.CapSearchRes:    {},
			imap.CapListExtended: {},
			imap.CapListStatus:   {},
			imap.CapMove:         {},
			imap.CapStatusSize:   {},
			imap.CapSASLIR:       {},
			imap.CapEnable:       {},
			imap.CapUnselect:     {},
			imap.CapIdle:         {},
			imap.CapCondStore:    {},

			imap.CapCreateSpecialUse: {},
			imap.CapUnauthenticate:   {},
		},
		Logger: IMAPLogger{
			Zap:   b.log,
			Level: b.cfg.ConnLogLevel,
		},
		TLSConfig:    b.cfg.TLS,
		InsecureAuth: b.cfg.InsecureAuth,
	}

	if b.cfg.IODump {
		opts.DebugWriter = IMAPLogger{
			Zap:   b.log,
			Level: b.cfg.ConnLogLevel,
		}
	}

	return opts
}
