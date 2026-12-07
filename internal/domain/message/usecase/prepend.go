package messageusecase

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
)

// PrependPartInline inserts preamble in front of a part's logical body and
// rewrites the part in place.
//
// A part stored verbatim (Info zero) keeps today's behaviour exactly: the
// preamble is written in front of the part's inline half, and any external blob
// reference is left alone, so the body still reads as inline + blob. This is
// the path a deployment without compression always takes, and its bytes must not
// change.
//
// A part stored encoded cannot be glued onto at the front, because the preamble
// is plaintext and the stored bytes are a frame. Its whole logical body is read
// (inline plus external blob, since one frame spans both), decoded with the part
// Info, prefixed, and re-encoded with the current codec. The part then records
// what that codec wrote, so Info always describes the stored bytes: re-encoding
// while compression is off yields plaintext with zero Info. The part is
// materialized inline either way, because the body was rebuilt as one piece; the
// old blob is not deleted, as sibling copies may still reference it and
// reference counting reclaims it.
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

	if part.Info == (compress.Info{}) {
		// Verbatim storage: exactly the prefix concatenation that existed before
		// compression, including leaving the external blob reference untouched.
		out := make([]byte, 0, len(preamble)+len(part.InlineBlob))
		out = append(out, preamble...)
		out = append(out, part.InlineBlob...)
		part.InlineBlob = out
	} else {
		stored, err := uc.readPartStored(ctx, part)
		if err != nil {
			return fmt.Errorf("prepend part %v: %w", path, err)
		}
		plain, err := uc.codec.ReadBytes(part.Info, stored)
		if err != nil {
			return fmt.Errorf("prepend part %v: decode: %w", path, err)
		}

		body := make([]byte, 0, len(preamble)+len(plain))
		body = append(body, preamble...)
		body = append(body, plain...)

		encoded, err := uc.codec.WriteBytes(body)
		if err != nil {
			return fmt.Errorf("prepend part %v: encode: %w", path, err)
		}

		part.InlineBlob = encoded
		part.ExternalID = ""
		part.Deduped = false
		// Info follows the bytes: the current codec rewrote them, and it may
		// differ from the algorithm the part was first stored with.
		part.Info = uc.codec.Info()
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
