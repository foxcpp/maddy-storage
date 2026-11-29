package imap2

import (
	"errors"
	"uuid"

	"github.com/emersion/go-imap/v2"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/mimeutils"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"go.uber.org/zap"
)

func (s *session) asIMAPError(err error) error {
	if err == nil {
		return nil
	}

	// Already a protocol-level response (e.g. errSeqOutOfRange), pass it as is.
	var imapErr *imap.Error
	if errors.As(err, &imapErr) {
		return imapErr
	}

	if errors.Is(err, messageusecase.ErrQuotaExceeded) {
		return &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeOverQuota,
			Text: "Quota exceeded",
		}
	}

	if errors.Is(err, messageusecase.ErrMessageTooLarge) {
		return &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeTooBig,
			Text: "Message exceeds size limit",
		}
	}

	var valid storeerrors.ValidationError
	if errors.As(err, &valid) {
		if s.accountID != (uuid.UUID{}) { // log only for authenticated sessions to prevent log spam
			s.log.Info("client error", zap.Error(err))
		}
		text := valid.Text
		if text == "" {
			text = valid.Error()
		}
		return &imap.Error{
			Type: imap.StatusResponseTypeBad,
			Code: imap.ResponseCodeClientBug,
			Text: text,
		}
	}

	var notFound storeerrors.NotExistsError
	if errors.As(err, &notFound) {
		code := imap.ResponseCodeNonExistent
		if errors.Is(err, folder.ErrNotFound) {
			code = imap.ResponseCodeTryCreate
		}
		return &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: code,
			Text: notFound.Text,
		}
	}

	var alreadyExists storeerrors.AlreadyExistsError
	if errors.As(err, &alreadyExists) {
		return &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeAlreadyExists,
			Text: alreadyExists.Text,
		}
	}

	var logic storeerrors.LogicError
	if errors.As(err, &logic) {
		code := imap.ResponseCodeCannot
		if errors.Is(err, folder.ErrHasChildren) {
			code = imap.ResponseCodeHasChildren
		}
		return &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: code,
			Text: logic.Text,
		}
	}

	if errors.Is(err, mimeutils.ErrUnknownCTE) {
		return &imap.Error{
			Type: imap.StatusResponseTypeNo,
			Code: imap.ResponseCodeUnknownCTE,
			Text: err.Error(),
		}
	}

	s.log.Error("internal server error", zap.Error(err))
	return &imap.Error{
		Type: imap.StatusResponseTypeNo,
		Code: imap.ResponseCodeServerBug,
		Text: "Internal server error, sid: " + s.sid.String(),
	}
}
