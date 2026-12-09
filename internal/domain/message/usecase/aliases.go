package messageusecase

import (
	"github.com/foxcpp/maddy-storage/internal/domain/message/service/body"
	"github.com/foxcpp/maddy-storage/internal/domain/message/service/flags"
)

// UpdatedMessage is a message whose flags changed, carrying its UID, seqnum and
// the modseq of the change.
type UpdatedMessage = flags.UpdatedMessage

// FlagChangeResult reports the outcome of a flag change, splitting updated from
// rejected messages.
//
// Rejected lists messages the UNCHANGEDSINCE guard kept out, with both the UID
// and the seqnum populated: a sequence STORE reports seqnums in MODIFIED, a UID
// STORE reports UIDs (RFC 7162 §3.1.3).
type FlagChangeResult = flags.FlagChangeResult

// PartSpecifier selects the MIME sections a render writes.
type PartSpecifier = body.PartSpecifier

// WriteOptions controls one render: CTE decoding, the sections to write, header
// field selection and the offset/size range.
type WriteOptions = body.WriteOptions

// Buffer holds the raw octets of a message being staged and may be opened more
// than once.
type Buffer = body.Buffer

// PreparedMessage holds a staged message and its blob locks until commit or
// abort.
type PreparedMessage = body.PreparedMessage

// MessageFormatError is returned when a message cannot be parsed into parts.
type MessageFormatError = body.MessageFormatError

// ErrTooManyNestedParts is returned when a message nests multiparts deeper than
// the configured limit.
var ErrTooManyNestedParts = body.ErrTooManyNestedParts

// PartSpecifier values.
const (
	PartMIME    = body.PartMIME
	PartHeader  = body.PartHeader
	PartBody    = body.PartBody
	PartNone    = body.PartNone
	PartDefault = body.PartDefault
)
