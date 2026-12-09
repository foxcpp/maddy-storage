package messageusecase

import (
	"context"

	"github.com/foxcpp/maddy-storage/internal/domain/message"
)

// PrependPartInline inserts preamble in front of a part's logical body and
// rewrites the part in place.
func (uc *Usecase) PrependPartInline(ctx context.Context, msg *message.NewMsg, path message.Path, preamble []byte) error {
	return uc.stager.PrependPartInline(ctx, msg, path, preamble)
}
