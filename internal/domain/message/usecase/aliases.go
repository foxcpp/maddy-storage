package messageusecase

import (
	"github.com/foxcpp/maddy-storage/internal/domain/message/service/body"
	"github.com/foxcpp/maddy-storage/internal/domain/message/service/flags"
)

type UpdatedMessage = flags.UpdatedMessage
type FlagChangeResult = flags.FlagChangeResult

type PartSpecifier = body.PartSpecifier
type WriteOptions = body.WriteOptions

type Buffer = body.Buffer
type PreparedMessage = body.PreparedMessage

// MessageFormatError and ErrTooManyNestedParts stay exported here so a caller
// that matched them against the write path keeps compiling; the staging code
// that returns them lives in body.
type MessageFormatError = body.MessageFormatError

var ErrTooManyNestedParts = body.ErrTooManyNestedParts

const (
	PartMIME    = body.PartMIME
	PartHeader  = body.PartHeader
	PartBody    = body.PartBody
	PartNone    = body.PartNone
	PartDefault = body.PartDefault
)
