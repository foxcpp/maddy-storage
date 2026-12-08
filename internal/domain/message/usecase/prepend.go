package messageusecase

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
)

// PrependPartInline inserts preamble in front of a part's logical body and
// rewrites the part in place.
func (uc *Usecase) PrependPartInline(ctx context.Context, msg *message.NewMsg, path message.Path, preamble []byte) error {
	var part *message.NewPart
	for i := range msg.Parts {
		if msg.Parts[i].Path.Equals(path) {
			part = &msg.Parts[i]
			break
		}
	}
	if part == nil {
		return storeerrors.LogicError{Text: fmt.Sprintf("message: no part at path %v", path)}
	}
	if part.Content == nil {
		return storeerrors.LogicError{Text: fmt.Sprintf("message: part %v has no content data", path)}
	}

	inlineBlob := part.InlineBlob
	if !part.Compression.IsNoop() {
		decoded, err := uc.codec.ReadBytes(part.Compression, inlineBlob)
		if err != nil {
			return storeerrors.InternalError{Reason: err}
		}
		inlineBlob = decoded
	}

	out := make([]byte, 0, len(preamble)+len(inlineBlob))
	out = append(out, preamble...)
	out = append(out, inlineBlob...)

	if !part.Compression.IsNoop() {
		encoded, err := uc.codec.WriteBytes(out)
		if err != nil {
			return fmt.Errorf("prepend part %v: encode: %w", path, err)
		}

		part.InlineBlob = encoded

		// Info follows the bytes: the current codec rewrote them, and it may
		// differ from the algorithm the part was first stored with.
		part.Compression = uc.codec.Info()
	} else {
		part.InlineBlob = out
	}

	part.Content.HeaderSize += uint32(len(preamble))
	part.Content.HeaderLines += int64(bytes.Count(preamble, []byte("\n")))

	return nil
}

// readPartStored returns the exact stored bytes of a part: its inline half, its
// external blob, or both when one encoded frame spans them.
func (uc *Usecase) readPartStored(ctx context.Context, part *message.NewPart) ([]byte, error) {
	if part.ExternalID == "" {
		return part.InlineBlob, nil
	}

	r, err := uc.blobStore.Open(ctx, part.ExternalID)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("open blob %s: %w", part.ExternalID, err)}
	}
	defer r.Close()

	external, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", part.ExternalID, err)
	}

	return append(append([]byte(nil), part.InlineBlob...), external...), nil
}
