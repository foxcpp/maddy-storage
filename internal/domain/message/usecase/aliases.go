package messageusecase

import (
	"github.com/foxcpp/maddy-storage/internal/domain/message/service/body"
	"github.com/foxcpp/maddy-storage/internal/domain/message/service/flags"
)

// UpdatedMessage is a message whose flags changed, carrying its UID, seqnum and
// the modseq of the change; an alias re-exported so adapters keep compiling
// against messageusecase while the implementation lives in flags.
type UpdatedMessage = flags.UpdatedMessage

// FlagChangeResult reports the outcome of a flag change, splitting updated from
// rejected messages; an alias re-exported so adapters keep compiling against
// messageusecase while the implementation lives in flags.
//
// Rejected lists messages the UNCHANGEDSINCE guard kept out, with both the UID
// and the seqnum populated: a sequence STORE reports seqnums in MODIFIED, a UID
// STORE reports UIDs (RFC 7162 §3.1.3).
type FlagChangeResult = flags.FlagChangeResult

// PartSpecifier selects the MIME sections a render writes; an alias re-exported
// so adapters keep compiling against messageusecase while the implementation
// lives in body.
type PartSpecifier = body.PartSpecifier

// WriteOptions controls one render: CTE decoding, the sections to write, header
// field selection and the offset/size range; an alias re-exported so adapters
// keep compiling against messageusecase while the implementation lives in body.
type WriteOptions = body.WriteOptions

// Buffer holds the raw octets of a message being staged and may be opened more
// than once; an alias re-exported so adapters keep compiling against
// messageusecase while the implementation lives in body.
type Buffer = body.Buffer

// PreparedMessage holds a staged message and its blob locks until commit or
// abort; an alias re-exported so adapters keep compiling against messageusecase
// while the implementation lives in body.
type PreparedMessage = body.PreparedMessage

// MessageFormatError and ErrTooManyNestedParts stay exported here so a caller
// that matched them against the write path keeps compiling; the staging code
// that returns them lives in body.
type MessageFormatError = body.MessageFormatError

var ErrTooManyNestedParts = body.ErrTooManyNestedParts

// PartSpecifier values re-exported so adapters keep compiling against
// messageusecase while the implementation lives in body.
const (
	PartMIME    = body.PartMIME
	PartHeader  = body.PartHeader
	PartBody    = body.PartBody
	PartNone    = body.PartNone
	PartDefault = body.PartDefault
)
