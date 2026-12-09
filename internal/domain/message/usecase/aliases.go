package messageusecase

import (
	"github.com/foxcpp/maddy-storage/internal/domain/message/service/body"
	"github.com/foxcpp/maddy-storage/internal/domain/message/service/flags"
)

type UpdatedMessage = flags.UpdatedMessage
type FlagChangeResult = flags.FlagChangeResult

type PartSpecifier = body.PartSpecifier
type WriteOptions = body.WriteOptions

const (
	PartMIME    = body.PartMIME
	PartHeader  = body.PartHeader
	PartBody    = body.PartBody
	PartNone    = body.PartNone
	PartDefault = body.PartDefault
)
