package messageusecase

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/trace"
	"strconv"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"go.uber.org/zap"
)

func (uc *Usecase) tempBuffer(ctx context.Context, accountID uuid.UUID, size int64, mime io.Reader) (b Buffer, err error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.tempBuffer").End()

	log := contextlib.Logger(ctx)

	if size <= uc.cfg.MemoryBufferMaxSize {
		buf := bytes.Buffer{}
		buf.Grow(int(size))

		if _, err := io.Copy(&buf, mime); err != nil {
			return nil, fmt.Errorf("copy into memory: %w", err)
		}
		log.Debug("message temporary buffer is in memory", zap.Int64("size", size))
		return memoryBuffer{buf: buf, len: buf.Len()}, nil
	}

	key := accountID.String() + "_temp_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	w, err := uc.tempStore.Create(ctx, key)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("create temp buffer: %w", err)}
	}

	size, err = io.Copy(w, mime)
	if err != nil {
		// Abort discards the staged bytes; a failed client read must not leave a
		// truncated buffer behind, and nothing was published, so there is no
		// deletion to fail.
		if aerr := w.Abort(); aerr != nil {
			log.Error("failed to abort temporary store buffer", zap.Error(aerr), zap.String("key", key))
		}
		// no wrapping, there may be both internal (store write) and client I/O errors.
		return nil, fmt.Errorf("copy into temp buffer: %w", err)
	}

	// Nothing is readable under key until Close publishes it, so the buffer a
	// caller gets back is always complete.
	if err := w.Close(); err != nil {
		derr := uc.tempStore.Delete(ctx, key)
		if derr != nil {
			log.Error("failed to delete temporary store buffer", zap.Error(derr), zap.String("key", key))
		}
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("close temp buffer: %w", err)}
	}

	log.Debug("message temporary buffer in temp store", zap.Int64("size", size), zap.String("key", key))

	return storeBuffer{
		len:      int(size),
		store:    uc.tempStore,
		storeKey: key,
	}, nil
}

type storedBlob struct {
	Inline     []byte
	ExternalID string
	Size       int

	Lines    int
	LastByte byte // populated only if countLines=true (Lines!=0), see countingWriter

	// Info describes how Inline / the external blob are encoded. Size, Lines and
	// LastByte always describe the uncompressed octets.
	Info compress.Info

	// See message.Part.Deduped / Created.
	Deduped bool
	Created bool
}

// encodeInline returns how a part too small for external storage is stored: the
// input unchanged with Info{} when the codec is disabled or the input is empty,
// and otherwise the compressed bytes paired with the algorithm that produced
// them.
func (uc *partStager) encodeInline(in []byte) ([]byte, compress.Info, error) {
	if len(in) == 0 || uc.codec.IsNoop() {
		return in, compress.Info{}, nil
	}

	encoded, err := uc.codec.WriteBytes(in)
	if err != nil {
		return nil, compress.Info{}, err
	}
	return encoded, uc.codec.Info(), nil
}

func (uc *partStager) storePartBlob(
	ctx context.Context, accountID, msgID, partID uuid.UUID,
	from io.Reader, countLines, canDeduplicate bool,
) (storedBlob, error) {
	log := contextlib.Logger(ctx)

	// First try to read up to N bytes.
	initial := make([]byte, uc.cfg.InlineMaxPartSize)
	actualSize, err := io.ReadFull(from, initial)
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			log.Debug("keeping the part in RAM (got EOF)", zap.Int("actual_size", actualSize))

			lines := 0
			if countLines {
				lines = bytes.Count(initial[:actualSize], []byte("\r\n"))
			}

			inline, info, err := uc.encodeInline(initial[:actualSize])
			if err != nil {
				return storedBlob{}, fmt.Errorf("compress part %v: %w", partID, err)
			}

			return storedBlob{
				Inline:   inline,
				Info:     info,
				Size:     actualSize,
				Lines:    lines,
				LastByte: initial[actualSize-1],
			}, nil
		}
		if err == io.EOF {
			// Special case: message with empty body. Nothing to compress.
			return storedBlob{Inline: []byte{}}, nil
		}
		// Some I/O error happened, bail out.
		return storedBlob{}, fmt.Errorf("read initial size: %w", err)
	}
	if actualSize < uc.cfg.InlineMaxPartSize {
		log.Debug("keeping the part in RAM (got short read)", zap.Int("actual_size", actualSize))

		lines := 0
		if countLines {
			lines = bytes.Count(initial[:actualSize], []byte("\r\n"))
		}

		inline, info, err := uc.encodeInline(initial[:actualSize])
		if err != nil {
			return storedBlob{}, fmt.Errorf("compress part %v: %w", partID, err)
		}

		return storedBlob{
			Inline:   inline,
			Info:     info,
			Size:     actualSize,
			Lines:    lines,
			LastByte: initial[actualSize-1],
		}, nil
	}

	return uc.storeExternalBlob(ctx, accountID, msgID, partID,
		io.MultiReader(bytes.NewReader(initial[:actualSize]), from), countLines, canDeduplicate)
}

func (uc *partStager) storeCompressedExternalBlob(
	ctx context.Context, accountID, msgID, partID uuid.UUID,
	from io.Reader, countLines, canDeduplicate bool,
) (storedBlob, error) {
	// Generated names have to stay byte-identical to the ones produced before
	// deduplication existed: the disabled mode records exactly this name.
	uniqueID := accountID.String() + "_" + msgID.String() + "_" + partID.String()

	// The dedup service owns the writer, so counting has to happen on the input
	// side now. It always counts bytes because the caller needs the size; line
	// counting is optional.
	counter := &countingWriter{countLines: countLines}

	// Compress the stream feeding the dedup service. The counter has to stay
	// upstream of the compressor so it keeps describing the plaintext.
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		cw, werr := uc.codec.Write(pw)
		if werr != nil {
			_ = pw.CloseWithError(werr)
			_ = pr.CloseWithError(werr)
			return
		}
		// counter sees plaintext: it must keep describing what the client wrote.
		if _, werr = io.Copy(cw, io.TeeReader(from, counter)); werr != nil {
			_ = cw.Close()
			_ = pw.CloseWithError(werr)
			return
		}
		if werr = cw.Close(); werr != nil {
			_ = pw.CloseWithError(werr)
			return
		}
		_ = pw.Close()
	}()

	staged, err := uc.dedup.Stage(ctx, uniqueID, pr, canDeduplicate)
	// Always unblock the producer: Stage may return early (I/O error, cancelled
	// context) with the goroutine still writing.
	_ = pr.Close()
	<-done
	if err != nil {
		return storedBlob{}, storeerrors.InternalError{
			Reason: fmt.Errorf("store part %v blob: %w", partID, err),
		}
	}

	result := storedBlob{
		ExternalID: staged.ID(),
		Size:       counter.Size,
		Lines:      counter.Lines,
		LastByte:   counter.LastByte,
		// Info follows the bytes, never the size: the codec emits a frame even
		// for an empty body, and an Info{} would make readers serve that frame
		// as content.
		Info: uc.codec.Info(),
		// A generated name is private to this part; anything else came from the
		// content hash and may be shared.
		Deduped: staged.IsDeduplicated(),
	}
	uc.pending = append(uc.pending, pendingBlob{partID: partID, stage: staged, blob: result})
	return result, nil
}

func (uc *partStager) storeExternalBlob(
	ctx context.Context, accountID, msgID, partID uuid.UUID,
	from io.Reader, countLines, canDeduplicate bool,
) (storedBlob, error) {
	if !uc.codec.IsNoop() {
		return uc.storeCompressedExternalBlob(ctx, accountID, msgID, partID, from, countLines, canDeduplicate)
	}

	uniqueID := accountID.String() + "_" + msgID.String() + "_" + partID.String()
	counter := &countingWriter{countLines: countLines}

	staged, err := uc.dedup.Stage(ctx, uniqueID, io.TeeReader(from, counter), canDeduplicate)
	if err != nil {
		return storedBlob{}, storeerrors.InternalError{
			Reason: fmt.Errorf("store part %v blob: %w", partID, err),
		}
	}

	result := storedBlob{
		ExternalID: staged.ID(),
		Size:       counter.Size,
		Lines:      counter.Lines,
		LastByte:   counter.LastByte,
		Info:       uc.codec.Info(),
		// A generated name is private to this part; anything else came from the
		// content hash and may be shared.
		Deduped: staged.IsDeduplicated(),
	}
	uc.pending = append(uc.pending, pendingBlob{partID: partID, stage: staged, blob: result})
	return result, nil
}
