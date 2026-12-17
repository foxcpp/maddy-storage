package body

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/trace"
	"slices"
	"sort"
	"sync"
	"time"
	"uuid"

	"github.com/emersion/go-message/textproto"
	"github.com/foxcpp/go-mimeiter"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/foxcpp/maddy-storage/internal/domain/locker"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"go.uber.org/zap"
)

// ErrTooManyNestedParts is returned for a message whose multipart nesting
// exceeds Config.MaxPartNesting.
var ErrTooManyNestedParts = errors.New("message: too deeply nested multipart")

// MessageFormatError reports a malformed message that could not be walked.
type MessageFormatError struct{ Reason error }

func (e MessageFormatError) Error() string {
	return e.Reason.Error()
}

func (e MessageFormatError) Unwrap() error {
	return e.Reason
}

// Releaser disposes of a blob that a failed write no longer needs and records
// possible orphans left by unconfirmed publications.
type Releaser interface {
	Release(ctx context.Context, externalID string, deduped, created bool) error
	ReleasePart(ctx context.Context, part *message.NewPart) error
	RegisterPossibleOrphan(ctx context.Context, id string) error
}

// possibleOrphanTimeout bounds possible-orphan registration during failed
// staging cleanup, independent of request cancellation.
const possibleOrphanTimeout = 5 * time.Second

// Stager writes message parts and buffers into a blob store.
type Stager struct {
	cfg       Config
	blobStore blob.Store
	tempStore blob.Store
	locker    locker.Locker
	codec     *compress.Codec
	dedup     dedup.Service
	releaser  Releaser
}

// NewStager returns a stager that writes part blobs with codec, stages external
// content through dedupSvc and releases failed writes through releaser.
func NewStager(
	cfg Config,
	blobStore, tempStore blob.Store,
	locks locker.Locker,
	codec *compress.Codec,
	dedupSvc dedup.Service,
	releaser Releaser,
) *Stager {
	return &Stager{
		cfg:       cfg.withDefaults(),
		blobStore: blobStore,
		tempStore: tempStore,
		locker:    locks,
		codec:     codec,
		dedup:     dedupSvc,
		releaser:  releaser,
	}
}

// PreparedMessage holds blob locks until the message is committed or aborted.
type PreparedMessage struct {
	Message *message.NewMsg

	closeOnce sync.Once
	closeFunc []func() error
	closeErr  error
}

// Close releases all locks in reverse acquisition order. It is idempotent.
func (p *PreparedMessage) Close() error {
	p.closeOnce.Do(func() {
		for _, v := range slices.Backward(p.closeFunc) {
			p.closeErr = errors.Join(p.closeErr, v())
		}
	})
	return p.closeErr
}

type pendingBlob struct {
	partID uuid.UUID
	stage  dedup.Staged
	blob   storedBlob
}

// partStager carries the per-call state of one staging operation. The
// long-lived Stager is embedded, so the shared configuration and stores are
// available without copying them.
type partStager struct {
	*Stager
	pending []pendingBlob
	// fault records a delimiter line the walk could not consume. It belongs to
	// the input, so it is shared by every frame of the message being staged.
	fault delimiterFault
}

func (p *partStager) discard() error {
	var err error
	for _, p := range p.pending {
		err = errors.Join(err, p.stage.Discard())
	}
	return err
}

func (p *partStager) finalize(ctx context.Context, msg *message.NewMsg) (_ *PreparedMessage, err error) {
	prepared := &PreparedMessage{Message: msg}
	defer func() {
		if err != nil {
			cleanupCtx := context.WithoutCancel(ctx)
			for i := range msg.Parts {
				part := &msg.Parts[i]
				if part.Created {
					err = errors.Join(err, p.releaser.ReleasePart(cleanupCtx, part))
				}
			}
			err = errors.Join(err, p.discard(), prepared.Close())
		}
	}()

	// Even generated names can be shared by multiple recipient commits. Hold
	// their locks as well so cleanup cannot unlink between those commits.
	names := make(map[string]struct{})
	for _, pending := range p.pending {
		names[pending.stage.ID()] = struct{}{}
	}
	ordered := make([]string, 0, len(names))
	for name := range names {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)
	for _, name := range ordered {
		release, lockErr := p.locker.Lock(ctx, name)
		if lockErr != nil {
			return nil, fmt.Errorf("lock blob %s: %w", name, lockErr)
		}
		prepared.closeFunc = append(prepared.closeFunc, release)
	}

	parts := make(map[uuid.UUID]*message.NewPart, len(msg.Parts))
	for i := range msg.Parts {
		parts[msg.Parts[i].ID] = &msg.Parts[i]
	}
	for _, pending := range p.pending {
		created, publishErr := pending.stage.Publish(ctx)
		if publishErr != nil {
			if errors.Is(publishErr, blob.ErrPublicationUnknown) && pending.stage.IsDeduplicated() {
				regCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), possibleOrphanTimeout)
				regErr := p.releaser.RegisterPossibleOrphan(regCtx, pending.stage.ID())
				cancel()
				if regErr != nil {
					publishErr = errors.Join(publishErr, fmt.Errorf("register possible orphan %s: %w", pending.stage.ID(), regErr))
				}
			}
			return nil, fmt.Errorf("publish blob %s: %w", pending.stage.ID(), publishErr)
		}
		part := parts[pending.partID]
		part.ExternalID = pending.blob.ExternalID
		part.Deduped = pending.blob.Deduped
		part.Created = created
	}
	return prepared, nil
}

// PrepareMessage saves parts without saving the message or initializing ModSeq.
// The caller must release the guard after committing the message, or call
// RemoveDanglingParts on failure. accountID generates temporary identifiers;
// the resulting parts can be saved for multiple accounts.
func (s *Stager) PrepareMessage(
	ctx context.Context,
	accountID uuid.UUID,
	date time.Time, flags []string,
	size int64, mime io.Reader,
) (*PreparedMessage, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.PrepareMessage").End()

	buff, err := s.Buffer(ctx, accountID, size, mime)
	if err != nil {
		return nil, fmt.Errorf("buffer msg: %w", err)
	}
	defer func(buff Buffer) {
		err := buff.Close()
		if err != nil {
			contextlib.Logger(ctx).Error("failed to delete temporary buffer", zap.Error(err))
		}
	}(buff)

	return s.PrepareMessageBuffered(
		ctx,
		accountID,
		date, flags,
		buff,
	)
}

// PrepareMessageBuffered is PrepareMessage over an already filled buffer.
func (s *Stager) PrepareMessageBuffered(
	ctx context.Context,
	accountID uuid.UUID,
	date time.Time, flags []string,
	buffer Buffer,
) (*PreparedMessage, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.PrepareMessageBuffered").End()

	msgID := uuid.NewV7()
	log := contextlib.Logger(ctx).With(zap.Stringer("message_id", msgID))
	ctx = contextlib.WithLogger(ctx, log)

	r, err := buffer.Open(ctx)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("open msg buffer: %w", err)}
	}
	defer r.Close()

	stager := &partStager{Stager: s}

	parts, err := stager.storeParts(ctx, accountID, msgID, bufio.NewReader(r))
	if err != nil {
		originalErr := errors.Join(fmt.Errorf("PrepareMessage: %w", err), stager.discard())

		// r is in indeterminate state, need to reopen.
		r.Close()

		if s.cfg.DisableRawStore {
			return nil, originalErr
		}

		if discardErr := stager.discard(); discardErr != nil {
			return nil, errors.Join(err, discardErr)
		}

		stager = &partStager{Stager: s}
		log.Error("failed to store as message tree, will try storing as raw", zap.Error(err))
		part, err := stager.storeRawPart(ctx, accountID, msgID, buffer)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("store raw part: %w", err), stager.discard())
		}
		parts = []message.NewPart{*part}
	}

	contextlib.Logger(ctx).Info("stored message parts",
		zap.Stringer("msg_id", msgID),
		zap.Int("parts_count", len(parts)),
		zap.Int("size", buffer.Len()),
	)

	return stager.finalize(ctx, &message.NewMsg{
		ID:      msgID,
		Date:    date,
		Flags:   flags,
		Content: &message.ContentData{},
		Parts:   parts,
	})
}

// PrepareMessageBodyBuffered is PrepareMessageBuffered for a caller that has
// already parsed the root RFC822 header.
func (s *Stager) PrepareMessageBodyBuffered(
	ctx context.Context,
	accountID uuid.UUID,
	date time.Time, flags []string,
	header textproto.Header, buffer Buffer,
) (*PreparedMessage, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.PrepareMessageBodyBuffered").End()

	msgID := uuid.NewV7()
	log := contextlib.Logger(ctx).With(zap.Stringer("message_id", msgID))
	ctx = contextlib.WithLogger(ctx, log)

	r, err := buffer.Open(ctx)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("open msg buffer: %w", err)}
	}
	defer r.Close()

	stager := &partStager{Stager: s}
	parts, err := stager.storePartsWithParsedHeader(ctx, accountID, msgID, header, bufio.NewReader(r))
	if err != nil {
		originalErr := errors.Join(fmt.Errorf("PrepareMessage: %w", err), stager.discard())

		// r is in indeterminate state, need to reopen.
		r.Close()

		if s.cfg.DisableRawStore {
			return nil, originalErr
		}

		if discardErr := stager.discard(); discardErr != nil {
			return nil, errors.Join(err, discardErr)
		}

		stager = &partStager{Stager: s}
		log.Error("failed to store as message tree, will try storing as raw", zap.Error(err))
		part, err := stager.storeRawPartWithHeader(ctx, accountID, msgID, header, buffer)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("store raw part: %w", err), stager.discard())
		}

		parts = []message.NewPart{*part}
	}

	contextlib.Logger(ctx).Info("stored message parts",
		zap.Stringer("msg_id", msgID),
		zap.Int("parts_count", len(parts)),
		zap.Int("size", buffer.Len()),
	)

	return stager.finalize(ctx, &message.NewMsg{
		ID:      msgID,
		Date:    date,
		Flags:   flags,
		Content: &message.ContentData{},
		Parts:   parts,
	})
}

// RawMessage stages raw as a message tree without persisting it. A message that
// cannot be parsed into parts is stored as one opaque raw part. The caller owns
// the returned PreparedMessage and must Close it after committing, or pass it to
// RemoveDanglingParts on failure.
//
// The size handed to the buffer is rawSize(raw), which is 0 for a reader that
// cannot report its length, so such a message always takes the in-memory branch
// regardless of MemoryBufferMaxSize.
func (s *Stager) RawMessage(ctx context.Context, accountID uuid.UUID, raw io.Reader) (*PreparedMessage, error) {
	return s.rawMessage(ctx, accountID, time.Time{}, nil, rawSize(raw), raw)
}

// rawMessage is RawMessage with an explicit size, so a caller that knows the
// length buffering decision does not have to guess it. date and flags are the
// message metadata the caller wants recorded; the raw fallback stores them
// exactly like a parsed message so a malformed message does not lose them.
func (s *Stager) rawMessage(
	ctx context.Context,
	accountID uuid.UUID,
	date time.Time, flags []string,
	size int64, raw io.Reader,
) (*PreparedMessage, error) {
	msgID := uuid.NewV7()
	log := contextlib.Logger(ctx).With(zap.Stringer("message_id", msgID))
	ctx = contextlib.WithLogger(ctx, log)

	buff, err := s.Buffer(ctx, accountID, size, raw)
	if err != nil {
		return nil, fmt.Errorf("buffer msg: %w", err)
	}
	defer func(buff Buffer) {
		err := buff.Close()
		if err != nil {
			log.Error("failed to delete temporary buffer", zap.Error(err))
		}
	}(buff)

	r, err := buff.Open(ctx)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("open msg buffer: %w", err)}
	}
	defer r.Close()

	bufR := bufio.NewReader(r)
	stager := &partStager{Stager: s}
	parts, err := stager.storeParts(ctx, accountID, msgID, bufR)
	if err != nil {
		if discardErr := stager.discard(); discardErr != nil {
			return nil, errors.Join(err, discardErr)
		}
		stager = &partStager{Stager: s}
		log.Error("failed to store as message tree, will try storing as raw", zap.Error(err))
		part, err := stager.storeRawPart(ctx, accountID, msgID, buff)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("store raw part: %w", err), stager.discard())
		}
		parts = []message.NewPart{*part}
	}

	return stager.finalize(ctx, &message.NewMsg{
		ID:      msgID,
		Date:    date,
		Flags:   flags,
		Content: &message.ContentData{},
		Parts:   parts,
	})
}

// RemoveDanglingParts releases the parts of a message that will never be
// committed and closes its locks. It must be called on a failed write.
func (s *Stager) RemoveDanglingParts(ctx context.Context, prepared *PreparedMessage) (err error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.RemoveDanglingParts").End()
	defer func() { err = errors.Join(err, prepared.Close()) }()
	ctx = context.WithoutCancel(ctx)

	log := contextlib.Logger(ctx)

	for _, p := range prepared.Message.Parts {
		log.Debug("deleting nested part",
			zap.Stringer("nested_part_id", p.ID),
			zap.Stringer("nested_part_path", p.Path))

		if derr := s.releaser.ReleasePart(ctx, &p); derr != nil {
			log.Error("failed to delete new part", zap.Error(derr))
			err = errors.Join(err, derr)
		}
	}

	return err
}

// PrependPartInline inserts preamble in front of a part's logical body and
// rewrites the part in place.
func (s *Stager) PrependPartInline(ctx context.Context, msg *message.NewMsg, path message.Path, preamble []byte) error {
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
		decoded, err := s.codec.ReadBytes(part.Compression, inlineBlob)
		if err != nil {
			return storeerrors.InternalError{Reason: err}
		}
		inlineBlob = decoded
	}

	out := make([]byte, 0, len(preamble)+len(inlineBlob))
	out = append(out, preamble...)
	out = append(out, inlineBlob...)

	if !part.Compression.IsNoop() {
		encoded, err := s.codec.WriteBytes(out)
		if err != nil {
			return fmt.Errorf("prepend part %v: encode: %w", path, err)
		}

		part.InlineBlob = encoded

		// Info follows the bytes: the current codec rewrote them, and it may
		// differ from the algorithm the part was first stored with.
		part.Compression = s.codec.Info()
	} else {
		part.InlineBlob = out
	}

	part.Content.HeaderSize += uint32(len(preamble))
	part.Content.HeaderLines += int64(bytes.Count(preamble, []byte("\n")))

	return nil
}

// rawSize reports how many bytes raw can supply when that is known without
// consuming it. An unknown size is reported as 0, which keeps the buffer in
// memory; guessing too high here would only change where the buffer lives.
func rawSize(raw io.Reader) int64 {
	if lr, ok := raw.(interface{ Len() int }); ok {
		return int64(lr.Len())
	}
	return 0
}

type storedBlob struct {
	Inline     []byte
	ExternalID string
	Size       int

	Lines int

	// Info describes how Inline / the external blob are encoded. Size and Lines
	// always describe the uncompressed octets.
	Info compress.Info

	// See message.Part.Deduped / Created.
	Deduped bool
	Created bool
}

func (p *partStager) storeRawPart(
	ctx context.Context, accountID uuid.UUID,
	msgID uuid.UUID, tempBuf Buffer,
) (part *message.NewPart, err error) {
	rc, err := tempBuf.Open(ctx)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("open tempbuf: %v", err)}
	}
	defer rc.Close()

	rcBuffered := bufio.NewReader(rc)
	// Attempt header recovery (corrupted data may be in the body, header may be fine and we may
	// be able to extract at least envelope metadata)
	header, err := textproto.ReadHeader(rcBuffered)
	if err == nil {
		contextlib.Logger(ctx).Info("header recovered for broken message, using it for metadata extraction")
		return p.storeRawOpenPartWithHeader(ctx, accountID, msgID, header, rcBuffered)
	}

	// We need to re-open the reader since we just consumed arbitrary unknown
	// amount of data. Original defer still applies, we also defer close for new
	// reader.
	rc, err = tempBuf.Open(ctx)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("open tempbuf: %v", err)}
	}
	defer rc.Close()

	// The raw fallback stores a message that failed MIME tree parsing as one
	// opaque blob. It has no part data to judge a disposition from, so it is
	// never offered to deduplication: eligible=false keeps the generated name
	// private, and cleanup can delete it outright, exactly as before the feature
	// existed. A failed write is cleaned up by the service itself, which owns the
	// writer.
	blob, err := p.storePartBlob(ctx, accountID, msgID, msgID, rc, false, false)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("store raw part: %v", err)}
	}

	return &message.NewPart{
		ID:          msgID,
		Path:        message.EmptyPath(),
		Content:     &message.ContentPartData{Raw: true, ContentSize: uint32(blob.Size)},
		InlineBlob:  blob.Inline,
		ExternalID:  blob.ExternalID,
		Compression: blob.Info,
		Deduped:     blob.Deduped,
		Created:     blob.Created,
	}, nil
}

func (p *partStager) storeRawPartWithHeader(
	ctx context.Context, accountID uuid.UUID,
	msgID uuid.UUID, header textproto.Header, tempBuf Buffer,
) (part *message.NewPart, err error) {
	rc, err := tempBuf.Open(ctx)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("open tempbuf: %v", err)}
	}
	defer rc.Close()

	return p.storeRawOpenPartWithHeader(ctx, accountID, msgID, header, rc)
}

func (p *partStager) storeRawOpenPartWithHeader(
	ctx context.Context, accountID uuid.UUID,
	msgID uuid.UUID, header textproto.Header, r io.Reader,
) (part *message.NewPart, err error) {
	var headerBytes bytes.Buffer
	if err := textproto.WriteHeader(&headerBytes, header); err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("write header: %v", err)}
	}

	content := &message.ContentPartData{Raw: true, RawHeader: true}
	// If we have header data available, we can try best-effort metadata extraction.
	p.fillEnvelopeFromHeader(ctx, header, content)
	p.fillPartDataFromHeader(ctx, header, content, false)

	blob, err := p.storePartBlob(ctx, accountID, msgID, msgID, io.MultiReader(bytes.NewReader(headerBytes.Bytes()), r), true, false)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("store raw part: %v", err)}
	}

	content.HeaderLines = int64(bytes.Count(headerBytes.Bytes(), []byte("\r\n")))
	content.HeaderSize = uint32(headerBytes.Len())
	content.ContentSize = uint32(blob.Size) - content.HeaderSize
	content.ContentLines = int64(blob.Lines) - content.HeaderLines

	return &message.NewPart{
		ID:          msgID,
		Path:        message.EmptyPath(),
		Content:     content,
		InlineBlob:  blob.Inline,
		ExternalID:  blob.ExternalID,
		Compression: blob.Info,
		Deduped:     blob.Deduped,
		Created:     blob.Created,
	}, nil
}

func (p *partStager) storePartsWithParsedHeader(
	ctx context.Context, accountID uuid.UUID,
	msgID uuid.UUID, header textproto.Header, bodyReader *bufio.Reader,
) ([]message.NewPart, error) {
	log := contextlib.Logger(ctx)
	log.Debug("reusing root message header", zap.Int("fields_count", header.Len()))

	iter, err := newIterator(bodyReader, p.cfg.MaxPartNesting)
	if err != nil {
		return nil, err
	}
	defer iter.Free()

	parts, err := p.storePartsTree(ctx, accountID, msgID, message.EmptyPath(),
		header, iter, 0, false, false)
	if err != nil {
		return nil, fmt.Errorf("store parts tree: %w", err)
	}

	log.Debug("mime parts saved", zap.Int("parts_count", len(parts)))

	return parts, nil
}

func (p *partStager) storeParts(ctx context.Context, accountID uuid.UUID, msgID uuid.UUID, reader *bufio.Reader) ([]message.NewPart, error) {
	log := contextlib.Logger(ctx)

	header, err := textproto.ReadHeader(reader)
	if err != nil {
		// TODO: Make it possible to distinguish malformed header errors (upstream issue)
		return nil, fmt.Errorf("read header: %w", err)
	}

	log.Debug("read root message header", zap.Int("fields_count", header.Len()))

	iter, err := newIterator(reader, p.cfg.MaxPartNesting)
	if err != nil {
		return nil, err
	}
	defer iter.Free()

	parts, err := p.storePartsTree(ctx, accountID, msgID, message.EmptyPath(),
		header, iter, 0, false, false)
	if err != nil {
		return nil, fmt.Errorf("store parts tree: %w", err)
	}

	log.Debug("mime parts saved", zap.Int("parts_count", len(parts)))

	return parts, nil
}

// encodeInline returns how a part too small for external storage is stored: the
// input unchanged with Info{} when the codec is disabled or the input is empty,
// and otherwise the compressed bytes paired with the algorithm that produced
// them.
func (p *partStager) encodeInline(in []byte) ([]byte, compress.Info, error) {
	if len(in) == 0 || p.codec.IsNoop() {
		return in, compress.Info{}, nil
	}

	encoded, err := p.codec.WriteBytes(in)
	if err != nil {
		return nil, compress.Info{}, err
	}
	return encoded, p.codec.Info(), nil
}

// truncationTolerant turns the iterator's end-of-section signal for a frame
// that never closed into a clean end of stream. A truncated multipart is stored
// with the bytes it delivered, whether the part body fits in RAM or is streamed
// to external storage.
type truncationTolerant struct{ r io.Reader }

func (t truncationTolerant) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if errors.Is(err, mimeiter.ErrTruncatedMultipart) {
		err = io.EOF
	}
	return n, err
}

func (p *partStager) storePartBlob(
	ctx context.Context, accountID, msgID, partID uuid.UUID,
	from io.Reader, countLines, canDeduplicate bool,
) (storedBlob, error) {
	log := contextlib.Logger(ctx)

	// First try to read up to N bytes.
	initial := make([]byte, p.cfg.InlineMaxPartSize)
	actualSize, err := io.ReadFull(from, initial)
	if err != nil {
		// ErrTruncatedMultipart is the iterator's end of a section whose frame
		// never closed. It replaces the io.ErrUnexpectedEOF textproto returned in
		// the same position, so a truncated message keeps the bytes it delivered.
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, mimeiter.ErrTruncatedMultipart) {
			log.Debug("keeping the part in RAM (got EOF)", zap.Int("actual_size", actualSize))

			lines := 0
			if countLines {
				lines = bytes.Count(initial[:actualSize], []byte("\r\n"))
			}

			inline, info, err := p.encodeInline(initial[:actualSize])
			if err != nil {
				return storedBlob{}, fmt.Errorf("compress part %v: %w", partID, err)
			}

			return storedBlob{
				Inline: inline,
				Info:   info,
				Size:   actualSize,
				Lines:  lines,
			}, nil
		}
		if err == io.EOF {
			// Special case: message with empty body. Nothing to compress.
			return storedBlob{Inline: []byte{}}, nil
		}
		// Some I/O error happened, bail out.
		return storedBlob{}, fmt.Errorf("read initial size: %w", err)
	}
	if actualSize < p.cfg.InlineMaxPartSize {
		log.Debug("keeping the part in RAM (got short read)", zap.Int("actual_size", actualSize))

		lines := 0
		if countLines {
			lines = bytes.Count(initial[:actualSize], []byte("\r\n"))
		}

		inline, info, err := p.encodeInline(initial[:actualSize])
		if err != nil {
			return storedBlob{}, fmt.Errorf("compress part %v: %w", partID, err)
		}

		return storedBlob{
			Inline: inline,
			Info:   info,
			Size:   actualSize,
			Lines:  lines,
		}, nil
	}

	return p.storeExternalBlob(ctx, accountID, msgID, partID,
		truncationTolerant{io.MultiReader(bytes.NewReader(initial[:actualSize]), from)}, countLines, canDeduplicate)
}

func (p *partStager) storeCompressedExternalBlob(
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
		cw, werr := p.codec.Write(pw)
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

	staged, err := p.dedup.Stage(ctx, uniqueID, pr, canDeduplicate)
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
		// Info follows the bytes, never the size: the codec emits a frame even
		// for an empty body, and an Info{} would make readers serve that frame
		// as content.
		Info: p.codec.Info(),
		// A generated name is private to this part; anything else came from the
		// content hash and may be shared.
		Deduped: staged.IsDeduplicated(),
	}
	p.pending = append(p.pending, pendingBlob{partID: partID, stage: staged, blob: result})
	return result, nil
}

func (p *partStager) storeExternalBlob(
	ctx context.Context, accountID, msgID, partID uuid.UUID,
	from io.Reader, countLines, canDeduplicate bool,
) (storedBlob, error) {
	if !p.codec.IsNoop() {
		return p.storeCompressedExternalBlob(ctx, accountID, msgID, partID, from, countLines, canDeduplicate)
	}

	uniqueID := accountID.String() + "_" + msgID.String() + "_" + partID.String()
	counter := &countingWriter{countLines: countLines}

	staged, err := p.dedup.Stage(ctx, uniqueID, io.TeeReader(from, counter), canDeduplicate)
	if err != nil {
		return storedBlob{}, storeerrors.InternalError{
			Reason: fmt.Errorf("store part %v blob: %w", partID, err),
		}
	}

	result := storedBlob{
		ExternalID: staged.ID(),
		Size:       counter.Size,
		Lines:      counter.Lines,
		Info:       p.codec.Info(),
		// A generated name is private to this part; anything else came from the
		// content hash and may be shared.
		Deduped: staged.IsDeduplicated(),
	}
	p.pending = append(p.pending, pendingBlob{partID: partID, stage: staged, blob: result})
	return result, nil
}
