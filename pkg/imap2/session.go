package imap2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime/trace"
	"uuid"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"go.uber.org/zap"
)

type selectedMbox struct {
	FolderID          uuid.UUID
	At                folder.ModSeqState
	Msgs              uint32
	MaxUID            uint32
	Recents           recent.Set
	ReadOnly          bool
	SavedSearchResult imap.UIDSet

	UsedFlags    []string
	UsedFlagsMap map[string]struct{}

	SkipExpunges        map[uint32]struct{}
	SkipFlagUpdateUntil map[uint32]folder.ModSeq
}

func (m *selectedMbox) isOpen() bool {
	return m.FolderID != uuid.UUID{}
}

var errSeqOutOfRange = &imap.Error{
	Type: imap.StatusResponseTypeNo,
	Code: imap.ResponseCodeCannot,
	Text: "Sequence number out ouf range",
}

func (m *selectedMbox) recentsRange() folder.Range {
	rang, err := m.idsAsRange(m.Recents.Set)
	if err != nil {
		panic(err)
	}
	return rang
}

func (m *selectedMbox) idsAsRange(set imap.NumSet) (folder.Range, error) {
	res := folder.Range{
		At: &m.At,
	}
	if imap.IsSearchRes(set) {
		set = m.SavedSearchResult
	}
	switch set := set.(type) {
	case imap.SeqSet:
		res.SeqNum = true
		for _, seq := range set {
			if seq.Start == 0 {
				seq.Start = m.Msgs
			}
			if seq.Stop == 0 {
				seq.Stop = m.Msgs
			}
			if seq.Start > m.Msgs || seq.Stop > m.Msgs {
				return folder.Range{}, errSeqOutOfRange
			}

			if seq.Start == seq.Stop {
				res.Values = append(res.Values, seq.Start)
				continue
			}

			if seq.Stop < seq.Start {
				seq.Start, seq.Stop = seq.Stop, seq.Start
			}
			res.Intervals = append(res.Intervals, folder.NumInterval{Since: seq.Start, Until: seq.Stop})
		}
	case imap.UIDSet:
		for _, seq := range set {
			if seq.Start == 0 {
				seq.Start = imap.UID(m.MaxUID)
			}
			if seq.Stop == 0 {
				seq.Stop = imap.UID(m.MaxUID)
			}

			if seq.Start == seq.Stop {
				res.Values = append(res.Values, uint32(seq.Start))
				continue
			}

			if seq.Stop < seq.Start {
				seq.Start, seq.Stop = seq.Stop, seq.Start
			}
			res.Intervals = append(res.Intervals, folder.NumInterval{
				Since: uint32(seq.Start),
				Until: uint32(seq.Stop),
			})
		}
	default:
		panic("unexpected NumSet type")
	}

	return res, nil
}

// searchIDsAsRange is like idsAsRange, but sequence numbers past the end of the
// mailbox are not an error: SEARCH simply does not match them, the part of a
// range that exists is still matched.
//
// A set where nothing exists is returned as a non-nil empty Values slice, which
// the searcher treats as "match nothing" (as opposed to Range.Empty() ranges
// that mean "no restriction").
func (m *selectedMbox) searchIDsAsRange(set imap.NumSet) (folder.Range, error) {
	seqSet, ok := set.(imap.SeqSet)
	if !ok || imap.IsSearchRes(set) {
		return m.idsAsRange(set)
	}

	clamped := make(imap.SeqSet, 0, len(seqSet))
	for _, seq := range seqSet {
		if seq.Start == 0 {
			seq.Start = m.Msgs
		}
		if seq.Stop == 0 {
			seq.Stop = m.Msgs
		}
		if seq.Stop < seq.Start {
			seq.Start, seq.Stop = seq.Stop, seq.Start
		}
		if seq.Start == 0 || seq.Start > m.Msgs {
			continue
		}
		seq.Stop = min(seq.Stop, m.Msgs)

		clamped = append(clamped, seq)
	}

	if len(clamped) == 0 {
		return folder.Range{
			SeqNum: true,
			Values: []uint32{},
			At:     &m.At,
		}, nil
	}

	return m.idsAsRange(clamped)
}

func (b *Backend) newSession(c *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
	sid := uuid.NewV7()

	log := b.log.With(
		zap.Stringer("session_id", sid))
	log.Info("session open",
		zap.Stringer("local_addr", c.NetConn().LocalAddr()),
		zap.Stringer("remote_addr", c.NetConn().RemoteAddr()))

	ctx, sessionCancel := context.WithCancelCause(context.Background())
	ctx = contextlib.WithLogger(ctx, log)
	ctx, task := trace.NewTask(ctx, "maddy-storage/imap2.Session")
	trace.Log(ctx, "session_id", sid.String())

	ctx = contextlib.WithAdditionalMeta(ctx, map[string]string{
		"session_id":  sid.String(),
		"local_addr":  c.NetConn().LocalAddr().String(),
		"remote_addr": c.NetConn().RemoteAddr().String(),
	})

	return &session{
		b:             b,
		c:             c,
		sid:           sid,
		log:           log,
		ctx:           ctx,
		sessionCancel: sessionCancel,
		sessionTask:   task,
	}, &imapserver.GreetingData{
		PreAuth: false,
	}, nil
}

type session struct {
	b   *Backend
	c   *imapserver.Conn
	sid uuid.UUID

	accountID   uuid.UUID
	accountName string // name of the account, also the quota root name
	appendLimit uint32 // cached effective MaxMessageSize, math.MaxUint32 when unlimited
	mbox        selectedMbox
	enabledCaps imap.CapSet // populated after first select

	log           *zap.Logger
	ctx           context.Context
	sessionCancel context.CancelCauseFunc
	sessionTask   *trace.Task

	loginCb func(ctx context.Context, username, password string) error
}

// condStoreEnabled reports whether CONDSTORE is enabled for this connection
// right now. Its scope is the connection, not the command: once any enabling
// command has been seen, every subsequent untagged FETCH must carry MODSEQ.
func (s *session) condStoreEnabled() bool {
	return s.c.EnabledCaps().Has(imap.CapCondStore)
}

func (s *session) UnsetAccountID(ctx context.Context) error {
	if s.mbox.isOpen() {
		if err := s.unselect(ctx); err != nil {
			return err
		}
	}
	s.accountID = uuid.UUID{}
	s.accountName = ""
	s.appendLimit = 0
	s.log.Debug("unauthenticated")
	s.ctx = contextlib.WithAdditionalMeta(ctx, map[string]string{
		"authz_username": "",
	})
	return nil
}

func (s *session) Unauthenticate() error {
	ctx, task := trace.NewTask(s.ctx, "maddy-storage/imap2.Unauthenticate")
	defer task.End()

	return s.UnsetAccountID(ctx)
}

func (s *session) Namespace() (*imap.NamespaceData, error) {
	_, task := trace.NewTask(s.ctx, "maddy-storage/imap2.Namespace")
	defer task.End()

	return &imap.NamespaceData{
		Personal: []imap.NamespaceDescriptor{
			{
				Prefix: "",
				Delim:  rune(folder.PathSeparator[0]),
			},
		},
	}, nil
}

func (s *session) Login(username, password string) error {
	ctx, task := trace.NewTask(s.ctx, "maddy-storage/imap2.Login")
	defer task.End()

	if s.loginCb != nil {
		err := s.loginCb(ctx, username, password)
		if err != nil {
			return err
		}
		if s.accountID == (uuid.UUID{}) {
			panic("imap2: login callback did not set the account ID")
		}
		return nil
	}

	authzAcct, err := s.b.accounts.AuthPlain(ctx, username, password)
	if err != nil {
		if errors.Is(err, accountusecase.ErrInvalidCredentials) ||
			errors.Is(err, account.ErrNotFound) {

			if errors.Is(err, account.ErrNotFound) {
				return s.autoCreateLogin(ctx, username)
			}

			s.log.Info("invalid credentials", zap.String("username", username))
			return imapserver.ErrAuthFailed
		}

		s.log.Error("authentication error", zap.Error(err))
		return &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeUnavailable,
			Text: "internal server error, sid: " + s.sid.String(),
		}
	}

	s.log.Info("authenticated", zap.String("sasl_username", username), zap.Stringer("account_id", authzAcct.ID))
	s.setAccount(authzAcct.ID, authzAcct.Name)
	return s.SetMetadata(s.ctx, map[string]string{
		"authz_username": username,
	})
}

func (s *session) SetMetadata(ctx context.Context, md map[string]string) error {
	s.ctx = contextlib.WithAdditionalMeta(ctx, md)
	return nil
}

func (s *session) autoCreateLogin(ctx context.Context, username string) error {
	if !s.b.cfg.AutoCreateAccounts {
		s.log.Info("no such account", zap.String("username", username))
		return imapserver.ErrAuthFailed
	}

	s.log.Info("no such account, will create", zap.String("username", username))
	acct, err := s.b.accounts.Create(ctx, username)
	if err != nil {
		s.log.Error("account auto-create failed", zap.Error(err))
		return &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeUnavailable,
			Text: "internal server error, sid: " + s.sid.String(),
		}
	}

	s.log.Info("authenticated", zap.String("username", username), zap.Stringer("account_id", acct.ID))
	s.setAccount(acct.ID, acct.Name)
	return nil
}

func (s *session) SetAccount(ctx context.Context, username string) error {
	ctx, task := trace.NewTask(s.ctx, "maddy-storage/imap2.SetAccount")
	defer task.End()

	acct, err := s.b.accounts.GetByName(ctx, username)
	if err != nil {
		if errors.Is(err, account.ErrNotFound) {
			return s.autoCreateLogin(ctx, username)
		}
		s.log.Error("authentication error", zap.Error(err))
		return &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeUnavailable,
			Text: "internal server error, sid: " + s.sid.String(),
		}
	}

	s.log.Info("authenticated via SetAccount", zap.String("username", username), zap.Stringer("account_id", acct.ID))
	s.setAccount(acct.ID, acct.Name)

	return s.SetMetadata(s.ctx, map[string]string{
		"authz_username": username,
	})
}

func (s *session) Close() error {
	s.sessionTask.End()
	s.sessionCancel(fmt.Errorf("connection closed"))
	s.log.Info("session close")
	if s.mbox.isOpen() {
		if err := s.unselect(s.ctx); err != nil {
			s.log.Error("unselect failed", zap.Error(err))
		}
	}
	return nil
}

// AppendLimit implements imapserver.SessionAppendLimit.
//
// The limit is read once, when the account is selected, and advertised in
// the capability list and in LIST/STATUS responses. RFC 7889 permits a
// cached limit for the duration of the connection.
func (s *session) AppendLimit() uint32 {
	if s.accountID == (uuid.UUID{}) {
		return math.MaxUint32
	}
	return s.appendLimit
}

// setAccount records the authenticated account and caches its append limit.
func (s *session) setAccount(accountID uuid.UUID, name string) {
	s.accountID = accountID
	s.accountName = name
	s.appendLimit = s.lookupAppendLimit(accountID)
}

// lookupAppendLimit reads the account's effective MaxMessageSize.
//
// A failure is not fatal for the session: the account is treated as
// unlimited, so a quota storage problem cannot lock a user out of APPEND.
// The message use case re-checks the limit anyway, inside the write
// transaction, so the cached value only governs what the client is told.
func (s *session) lookupAppendLimit(accountID uuid.UUID) uint32 {
	eff, err := s.b.quota.GetQuotaAtFolder(s.ctx, accountID, "")
	if err != nil {
		s.log.Error("failed to read account quota, treating as unlimited", zap.Error(err))
		return math.MaxUint32
	}

	if eff.MaxMessageSize == 0 {
		return math.MaxUint32
	}
	return eff.MaxMessageSize
}
