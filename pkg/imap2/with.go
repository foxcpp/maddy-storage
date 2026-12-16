package imap2

import (
	"context"

	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-sasl"
)

func (s *session) Conn() *imapserver.Conn {
	return s.c
}

// SetLoginCallback replaces the Login implementation with the provided callback.
//
// The callback should call SetAccount to set used account on success. Failure to
// do so results in panic.
func (s *session) SetLoginCallback(callback func(ctx context.Context, username, password string) error) {
	s.loginCb = callback
}

type saslSession struct {
	*session
	mechanisms []string
	cb         func(mech string) (sasl.Server, error)
}

// WithSASL creates session object that implements SessionSASL using provided callback and mechanisms list.
//
// The returned object shares state with s - it is the same underlying session.
// Successful completion of SASL authentication flow should set account via
// SetAccount.
func (s *session) WithSASL(mechanisms []string, cb func(mech string) (sasl.Server, error)) imapserver.SessionSASL {
	return &saslSession{
		session:    s,
		mechanisms: mechanisms,
		cb:         cb,
	}
}

func (s saslSession) AuthenticateMechanisms() []string {
	return s.mechanisms
}

func (s saslSession) Authenticate(mech string) (sasl.Server, error) {
	return s.cb(mech)
}
