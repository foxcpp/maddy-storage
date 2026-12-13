package body

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/trace"
	"strings"
	"uuid"

	gomessage "github.com/emersion/go-message"
	gomail "github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
	"github.com/foxcpp/go-mimeiter"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/mimeutils"
	"go.uber.org/zap"
)

// storePartsTree dispatches on the part's Content-Type. On entry the iterator
// is positioned at the start of the part's content, just after its header. On
// return it may be positioned anywhere: the caller's next NextPart discards
// whatever remains of the current section.
func (p *partStager) storePartsTree(
	ctx context.Context,
	accountID, msgID uuid.UUID,
	path message.Path, header textproto.Header, iter *mimeiter.Iter,
	orderOffset int, isMIMEPart, isInDigest bool,
) (parts []message.NewPart, err error) {
	if len(path) > p.cfg.MaxPartNesting {
		return nil, ErrTooManyNestedParts
	}

	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.storePartsTree").End()

	// The media type the part is dispatched and stored as, resolved once. The
	// digest default applies only when the part declares no Content-Type, and an
	// explicit Content-Type overrides it (RFC 2046 §5.1.5).
	effectiveType := effectiveMediaType(header, isInDigest)
	isContainer := mimeutils.IsMultipartType(effectiveType) ||
		mimeutils.IsNestedRFC822Type(effectiveType)

	// A container whose body is encoded has no visible delimiters, so descending
	// into it would silently lose the body. RFC 2046 §5.1.1 and §5.2.1 allow only
	// 7bit, 8bit and binary here; the raw fallback stores the message whole.
	if isContainer && containerUnsupportedEncoding(header) {
		return nil, MessageFormatError{
			Reason: fmt.Errorf("part %v: Content-Transfer-Encoding %q is not permitted on a multipart or embedded message body",
				path, strings.TrimSpace(header.Get("Content-Transfer-Encoding"))),
		}
	}

	switch {
	case mimeutils.IsNestedRFC822Type(effectiveType):
		return p.storeRFC822(ctx, accountID, msgID, path, header, iter, orderOffset, isMIMEPart, isInDigest)
	case mimeutils.IsMultipartType(effectiveType):
		return p.storeMultipart(ctx, accountID, msgID, path, header, iter, orderOffset, isMIMEPart)
	}

	return p.storeLeafPart(ctx, accountID, msgID, path, header, iter, orderOffset, isMIMEPart)
}

// effectiveMediaType returns the media type a part is dispatched and stored as.
// A Content-Type that parses yields its bare media type. One that does not is
// opaque, never a container: dispatching on a declared type the header does not
// actually spell would descend into a body that cannot be walked. When the
// header is absent the MIME default applies, message/rfc822 inside
// multipart/digest (RFC 2046 §5.1.5) and text/plain otherwise.
func effectiveMediaType(header textproto.Header, isInDigest bool) string {
	parsed := gomessage.Header{Header: header}
	if _, _, err := parsed.ContentType(); err != nil {
		return "application/octet-stream"
	}
	if mt := mimeutils.MediaType(header); mt != "" {
		return mt
	}
	if isInDigest {
		return "message/rfc822"
	}
	return "text/plain"
}

// cteBinary is the Content-Transfer-Encoding a container may carry and a leaf
// also legitimately carries, so both the container predicate and the renderer
// check share the spelling.
const cteBinary = "binary"

// containerUnsupportedEncoding reports whether a container part declares a
// Content-Transfer-Encoding that hides its delimiters from the parser.
// RFC 2046 §5.1.1 and §5.2.1 permit only 7bit, 8bit and binary for multipart
// and message/* bodies.
func containerUnsupportedEncoding(h textproto.Header) bool {
	switch strings.ToLower(strings.TrimSpace(h.Get("Content-Transfer-Encoding"))) {
	case "", "7bit", "8bit", cteBinary:
		return false
	}
	return true
}

func (p *partStager) storeLeafPart(
	ctx context.Context,
	accountID uuid.UUID, msgID uuid.UUID,
	path message.Path,
	header textproto.Header, iter *mimeiter.Iter,
	orderOffset int, isMIMEpart bool,
) ([]message.NewPart, error) {
	log := contextlib.Logger(ctx).WithLazy(zap.Stringer("part_path", path))
	ctx = contextlib.WithLogger(ctx, log)

	partID := uuid.NewV7()
	partData := &message.ContentPartData{
		IsMIMEPart: isMIMEpart,
	}
	p.fillPartDataFromHeader(ctx, header, partData, false)
	if !isMIMEpart {
		p.fillEnvelopeFromHeader(ctx, header, partData)
	}

	var headerBlob bytes.Buffer
	if err := textproto.WriteHeader(&headerBlob, header); err != nil {
		return nil, MessageFormatError{
			Reason: fmt.Errorf("write part %v header: %w", path, err),
		}
	}
	partData.HeaderSize = uint32(headerBlob.Len())
	partData.HeaderLines = int64(bytes.Count(headerBlob.Bytes(), []byte("\n")))
	log.Debug("serialized leaf (mime/rfc822) header",
		zap.Int("header_size", headerBlob.Len()),
		zap.Int("fields_count", header.Len()))

	blob, err := p.storePartBlob(ctx, accountID, msgID, partID,
		io.MultiReader(bytes.NewReader(headerBlob.Bytes()), p.fault.reader(iter)),
		true, p.canDeduplicate(partData))
	if err != nil {
		return nil, fmt.Errorf("store leaf part %v blob: %w", path, err)
	}

	if blob.Lines == 0 && blob.Size > 0 {
		blob.Lines = 1
	}
	partData.ContentLines = int64(blob.Lines) - partData.HeaderLines
	partData.ContentSize = uint32(blob.Size) - uint32(headerBlob.Len())

	log.Debug("stored leaf part",
		zap.Stringer("part_id", partID),
		zap.Int("order", orderOffset),
		zap.Any("content", partData))

	return []message.NewPart{{
		ID:          partID,
		Order:       orderOffset,
		Path:        path,
		Content:     partData,
		InlineBlob:  blob.Inline,
		ExternalID:  blob.ExternalID,
		Compression: blob.Info,
		Deduped:     blob.Deduped,
		Created:     blob.Created,
	}}, nil
}

func (p *partStager) storeMultipart(
	ctx context.Context,
	accountID uuid.UUID, msgID uuid.UUID,
	path message.Path,
	header textproto.Header, iter *mimeiter.Iter,
	orderOffset int, isMIMEPart bool,
) ([]message.NewPart, error) {
	log := contextlib.Logger(ctx).WithLazy(zap.Stringer("part_path", path))
	originalCtx := ctx // To prevent part_path from being duplicated in recursive calls.
	ctx = contextlib.WithLogger(ctx, log)

	partID := uuid.NewV7()
	partData := &message.ContentPartData{
		IsMIMEPart: isMIMEPart,
	}
	p.fillPartDataFromHeader(ctx, header, partData, false)
	if !isMIMEPart {
		p.fillEnvelopeFromHeader(ctx, header, partData)
	}

	var headerBlob bytes.Buffer
	if err := textproto.WriteHeader(&headerBlob, header); err != nil {
		return nil, MessageFormatError{
			Reason: fmt.Errorf("write part %v header: %w", path, err),
		}
	}
	partData.HeaderSize = uint32(headerBlob.Len())
	partData.HeaderLines = int64(bytes.Count(headerBlob.Bytes(), []byte("\n")))
	log.Debug("serialized multipart root header",
		zap.Int("header_size", headerBlob.Len()),
		zap.Int("fields_count", header.Len()))

	boundary, ok := partData.Params["boundary"]
	if !ok {
		return nil, MessageFormatError{Reason: fmt.Errorf("missing boundary param in content-type of nested rfc822 multipart")}
	}

	if err := iter.EnterMultipart(boundary); err != nil {
		return nil, fmt.Errorf("enter multipart %v: %w", path, err)
	}

	// The blob is header || prologue: every delimiter byte belongs to a child or
	// to the multipart's own close, so the prologue reader stops before the
	// first delimiter rather than folding its line break in (design D5).
	pr := &prologueReader{iter: iter, fault: &p.fault}
	blob, err := p.storePartBlob(ctx, accountID, msgID, partID,
		io.MultiReader(bytes.NewReader(headerBlob.Bytes()), pr),
		true, p.canDeduplicate(partData))
	if err != nil {
		return nil, fmt.Errorf("store multipart root part %vblob: %w", path, err)
	}

	first, haveFirst, err := pr.partBegin()
	if err != nil {
		return nil, fmt.Errorf("read multipart %v first delimiter: %w", path, err)
	}

	span, subparts, err := p.storeMultipartChildren(originalCtx, accountID, msgID, path, iter,
		first, haveFirst, orderOffset, log, strings.EqualFold(partData.Type, "multipart/digest"))
	if err != nil {
		return nil, err
	}

	// Prologue size and line count are the stored blob's, less the part's own
	// header (design D3). The delimiters are no longer inside the prologue, so
	// every one of them is counted in full by the span (design D4).
	//
	// A truncated epilogue makes TotalSize smaller than the input: only the kept
	// bytes are counted, which keeps RFC822.SIZE consistent with BODY[] (D6).
	prologueSize := uint32(blob.Size) - partData.HeaderSize
	prologueLines := int64(blob.Lines) - partData.HeaderLines
	partData.MultipartSize = prologueSize + span.delimiterSize + uint32(len(span.epilogue))
	partData.MultipartLines = prologueLines + span.delimiterLines + int64(bytes.Count(span.epilogue, []byte("\r\n")))
	partData.Epilogue = span.epilogue
	partData.CloseDelimiter = span.closeDelimiter
	partData.TrailingDelimiter = span.trailingDelimiter

	parts := make([]message.NewPart, 0, 1+len(subparts))
	parts = append(parts, message.NewPart{
		ID:          partID,
		Order:       orderOffset,
		Path:        path,
		Content:     partData,
		InlineBlob:  blob.Inline,
		ExternalID:  blob.ExternalID,
		Compression: blob.Info,
		Deduped:     blob.Deduped,
		Created:     blob.Created,
	})
	parts = append(parts, subparts...)

	log.Debug("stored multipart",
		zap.Stringer("part_id", partID),
		zap.Int("order", orderOffset),
		zap.Any("content", partData))

	return parts, nil
}

// multipartSpan accumulates the framing a multipart frame owns beyond its
// prologue: every delimiter that introduces a child, the close delimiter and the
// epilogue bytes kept.
type multipartSpan struct {
	delimiterSize  uint32
	delimiterLines int64
	epilogue       []byte
	// closeDelimiter is the raw close-delimiter line, leading line break and
	// transport padding included. It is nil for a frame that never closed.
	closeDelimiter []byte
	// trailingDelimiter is an opening delimiter consumed with no bytes after it:
	// the input ended immediately after a delimiter, so it introduced no child.
	// It is kept so the render can replay the consumed bytes.
	trailingDelimiter []byte
}

// storeMultipartChildren walks the children of an entered multipart frame,
// starting from the delimiter that opens the first child. haveFirst is false
// when the frame produced no delimiter at all. The frame is popped before
// returning, so the caller may continue with the enclosing frame.
//
// Every delimiter is recorded on the child it introduces, as OpenDelimiter, and
// counted in full: after the prologue fold was dropped no delimiter byte sits in
// the parent's blob. The close delimiter stays on the parent, and so does an
// opening delimiter the input ended on without a child behind it.
//
// A terminal error ends the child list instead of failing: a truncated
// multipart keeps the parts it delivered (design D16).
func (p *partStager) storeMultipartChildren(
	ctx context.Context,
	accountID, msgID uuid.UUID,
	path message.Path, iter *mimeiter.Iter,
	first mimeiter.PartBegin, haveFirst bool,
	orderOffset int, log *zap.Logger, isDigest bool,
) (multipartSpan, []message.NewPart, error) {
	var (
		span     multipartSpan
		parts    []message.NewPart
		childLen int
		partPath message.Path
	)

	pb, loopErr := first, error(nil)
	if !haveFirst {
		loopErr = mimeiter.ErrTruncatedMultipart
	}
	for loopErr == nil {
		// The close-delimiter reports Final instead of opening a part: the next
		// Read serves the epilogue, so the child list ends here. Its bytes are
		// kept on the parent so the renderer can replay them: an enclosing
		// frame's close delimiter may have claimed the line break before this
		// one, which a synthesized line cannot reproduce.
		if pb.Final {
			span.delimiterSize += uint32(len(pb.RawDelimiter))
			span.delimiterLines += int64(bytes.Count(pb.RawDelimiter, []byte("\r\n")))
			span.closeDelimiter = bytes.Clone(pb.RawDelimiter)
			break
		}

		if partPath == nil {
			partPath = path.FirstChild()
		} else {
			partPath = partPath.NextSibling()
		}

		// RawDelimiter aliases iterator scratch that ReadHeader and NextPart
		// overwrite, so the bytes this child owns are copied before either runs.
		rawDelimiter := bytes.Clone(pb.RawDelimiter)

		childHeader, hdrErr := iter.ReadHeader()
		if p.fault.note(hdrErr) {
			// The header position itself meets the unreadable delimiter: the
			// child has no readable header, so it is dropped and the list ends.
			log.Warn("multipart delimiter line too long, ending the child list",
				zap.Stringer("part_path", partPath))
			break
		}
		if hdrErr != nil {
			return multipartSpan{}, nil, fmt.Errorf("read multipart part header %v: %w", partPath, hdrErr)
		}
		// ReadHeader reports an empty block by consuming nothing, which is also
		// what end-of-input right after the delimiter looks like. Whether a child
		// exists is settled by NextPart below; a real header always leaves bytes
		// behind, even the "\r\n" of an empty one. Captured before the child is
		// stored because a nested walk replaces RawHeader.
		noHeaderBytes := len(iter.RawHeader()) == 0

		childParts, storeErr := p.storePartsTree(ctx, accountID, msgID,
			partPath, childHeader, iter,
			orderOffset+1+childLen, true, isDigest)
		if storeErr != nil {
			// The caller discards every stage when traversal fails.
			return multipartSpan{}, nil, fmt.Errorf("store multipart part %v (%v): %w", partPath, childHeader.Get("Content-Type"), storeErr)
		}

		next, nextErr := iter.NextPart()
		faulted := p.fault.note(nextErr)
		if faulted {
			// A delimiter line past the supported maximum ends the child list
			// like a truncation does: the parts already parsed are kept, no
			// epilogue is read (none was reached), and the enclosing frames
			// unwind at the fault check below.
			log.Warn("multipart delimiter line too long, ending the child list",
				zap.Stringer("part_path", path))
		}

		// The delimiter belongs to this frame whether or not it introduced a
		// child, so its bytes are framed either way.
		span.delimiterSize += uint32(len(rawDelimiter))
		span.delimiterLines += int64(bytes.Count(rawDelimiter, []byte("\r\n")))

		if !faulted && noHeaderBytes && errors.Is(nextErr, mimeiter.ErrTruncatedMultipart) {
			// End of input directly after the delimiter: it introduced nothing.
			// The part just stored is the empty-header leaf synthesized for a
			// block that consumed no bytes; it is all inline, so dropping it
			// leaves no staged blob behind and invents no bytes. Its delimiter is
			// still consumed input, so it is kept for the renderer to replay.
			log.Debug("multipart ends after an opening delimiter, no child",
				zap.Stringer("part_path", partPath))
			span.trailingDelimiter = rawDelimiter
			break
		}

		childParts[0].Content.OpenDelimiter = rawDelimiter
		parts = append(parts, childParts...)
		childLen += len(childParts)

		if faulted {
			break
		}
		pb, loopErr = next, nextErr
	}

	// A frame that ended early owns no epilogue: the remaining bytes are part
	// content the child already consumed, or a broken section exitMultipart
	// reports. Only a close-delimiter leaves an epilogue to keep. A faulted walk
	// has no frame left to read one from either.
	if loopErr == nil && !p.fault.hit {
		// The epilogue is attacker-controlled and RFC 2046 gives it no bound, so
		// it is streamed into a capped buffer. Whatever exceeds the cap is
		// discarded by ExitMultipart below (design D6).
		epilogue, truncated, readErr := readEpilogue(iter, p.cfg.MaxEpilogueSize, &p.fault)
		if readErr != nil {
			return multipartSpan{}, nil, fmt.Errorf("read multipart %v epilogue: %w", path, readErr)
		}
		span.epilogue = epilogue
		if truncated {
			log.Warn("multipart epilogue truncated",
				zap.Int("kept", len(epilogue)),
				zap.Int("limit", p.cfg.MaxEpilogueSize))
		}
	}

	// A faulted frame is left open on purpose. ExitMultipart would meet the same
	// unreadable delimiter again and there is no way to make progress past it,
	// so the frames simply unwind and the iterator is freed with the message.
	if p.fault.hit {
		return span, parts, nil
	}

	if err := exitMultipart(iter, &p.fault); err != nil {
		return multipartSpan{}, nil, fmt.Errorf("exit multipart %v: %w", path, err)
	}

	return span, parts, nil
}

func (p *partStager) storeRFC822InMIME(
	ctx context.Context,
	accountID uuid.UUID, msgID uuid.UUID,
	path message.Path,
	mimeHeader textproto.Header, iter *mimeiter.Iter,
	orderOffset int, isInDigest bool,
) ([]message.NewPart, error) {
	log := contextlib.Logger(ctx).WithLazy(zap.Stringer("part_path", path))
	originalCtx := ctx // To prevent part_path from being duplicated in recursive calls.
	ctx = contextlib.WithLogger(ctx, log)

	// MIME part information.
	partID := uuid.NewV7()
	partData := &message.ContentPartData{
		IsMIMEPart: true,
	}
	p.fillPartDataFromHeader(ctx, mimeHeader, partData, isInDigest)

	// MIME header.
	var mimeHeaderBlob bytes.Buffer
	if err := textproto.WriteHeader(&mimeHeaderBlob, mimeHeader); err != nil {
		return nil, MessageFormatError{
			Reason: fmt.Errorf("write part %v mime header: %w", path, err),
		}
	}
	partData.HeaderSize = uint32(mimeHeaderBlob.Len())
	partData.HeaderLines = int64(bytes.Count(mimeHeaderBlob.Bytes(), []byte("\n")))
	log.Debug("serialized mime header",
		zap.Int("header_size", mimeHeaderBlob.Len()),
		zap.Int("fields_count", mimeHeader.Len()))

	// Inner RFC822 header.
	nestedHeader, err := iter.ReadHeader()
	if err != nil {
		return nil, MessageFormatError{
			Reason: fmt.Errorf("read nested message %v header: %w", path, err),
		}
	}
	var nestedHeaderBlob bytes.Buffer

	// Nested message data.
	nestedData := &message.ContentPartData{}
	p.fillPartDataFromHeader(ctx, nestedHeader, nestedData, false)
	p.fillEnvelopeFromHeader(ctx, nestedHeader, nestedData)

	if err := textproto.WriteHeader(&nestedHeaderBlob, nestedHeader); err != nil {
		return nil, MessageFormatError{
			Reason: fmt.Errorf("write part %v nested rfc822 header: %w", path, err),
		}
	}
	nestedData.HeaderSize = uint32(nestedHeaderBlob.Len())
	nestedData.HeaderLines = int64(bytes.Count(nestedHeaderBlob.Bytes(), []byte("\n")))
	log.Debug("serialized nested rfc822 header",
		zap.Int("header_size", nestedHeaderBlob.Len()),
		zap.Int("fields_count", nestedHeader.Len()))

	partData.Nested = nestedData
	partData.ContentSize = nestedData.HeaderSize
	partData.ContentLines = nestedData.HeaderLines

	// One predicate decides whether this part is a multipart: the raw header.
	// nestedData.Type comes from the parsed parameters, so it degrades to
	// application/octet-stream with no params when the Content-Type does not
	// parse. A boundary-less multipart cannot be walked, so that is a format
	// error here, exactly as in storeMultipart, and the raw fallback stores the
	// message whole. Deciding twice would take the non-multipart arm and leave
	// pr nil for the multipart arm below.
	var body io.Reader = bytes.NewReader(nil)
	multipartBody := mimeutils.IsMultipart(nestedHeader)
	var pr *prologueReader
	switch {
	case multipartBody:
		boundary := nestedData.Params["boundary"]
		if boundary == "" {
			return nil, MessageFormatError{
				Reason: fmt.Errorf("missing boundary param in content-type %q of nested rfc822 multipart %v",
					nestedHeader.Get("Content-Type"), path),
			}
		}
		// The nested multipart's framing is stored with this message/rfc822
		// part: its blob already holds the nested header, and render resolves
		// the boundary from Nested but writes the children from here (D2).
		if err := iter.EnterMultipart(boundary); err != nil {
			return nil, fmt.Errorf("enter nested multipart %v: %w", path, err)
		}
		pr = &prologueReader{iter: iter, fault: &p.fault}
		body = pr
	case nestedData.HasNestedMessage():
		// A nested message/rfc822 is parsed by the recursive call below, which
		// reads its header from the iterator itself.
	default:
		body = p.fault.reader(iter)
	}

	blob, err := p.storePartBlob(ctx, accountID, msgID, partID,
		io.MultiReader(
			bytes.NewReader(mimeHeaderBlob.Bytes()),
			bytes.NewReader(nestedHeaderBlob.Bytes()),
			body,
		), true, p.canDeduplicate(partData))
	if err != nil {
		return nil, fmt.Errorf("store part header %v blob: %w", path, err)
	}

	// For a nested multipart the stored blob also carries its prologue, so the
	// nested message's own content is only what remains besides the two headers.
	prologueSize := uint32(blob.Size) - partData.HeaderSize - nestedData.HeaderSize
	prologueLines := int64(blob.Lines) - partData.HeaderLines - nestedData.HeaderLines
	if multipartBody {
		nestedData.ContentSize = 0
		nestedData.ContentLines = 0
	} else {
		nestedData.ContentSize = prologueSize
		nestedData.ContentLines += prologueLines
	}
	partData.ContentSize = nestedData.HeaderSize + nestedData.ContentSize
	partData.ContentLines = nestedData.HeaderLines + nestedData.ContentLines

	// Outer message. CT: message/rfc822.
	parts := []message.NewPart{{
		ID:          partID,
		Order:       orderOffset,
		Path:        path,
		Content:     partData,
		InlineBlob:  blob.Inline,
		ExternalID:  blob.ExternalID,
		Compression: blob.Info,
		Deduped:     blob.Deduped,
		Created:     blob.Created,
	}}

	if multipartBody {
		first, haveFirst, err := pr.partBegin()
		if err != nil {
			return nil, fmt.Errorf("read nested multipart %v first delimiter: %w", path, err)
		}

		// RFC 2046 §5.1.5: a digest body part defaults to message/rfc822, so the
		// flag comes from the nested multipart's own media type.
		span, subparts, err := p.storeMultipartChildren(originalCtx, accountID, msgID, path, iter,
			first, haveFirst, orderOffset, log, strings.EqualFold(nestedData.Type, "multipart/digest"))
		if err != nil {
			return nil, err
		}
		parts = append(parts, subparts...)

		partData.MultipartSize = prologueSize + span.delimiterSize + uint32(len(span.epilogue))
		partData.MultipartLines = prologueLines + span.delimiterLines + int64(bytes.Count(span.epilogue, []byte("\r\n")))
		partData.Epilogue = span.epilogue
		partData.CloseDelimiter = span.closeDelimiter
		partData.TrailingDelimiter = span.trailingDelimiter
	} else if mimeutils.HasNestedRFC822(nestedHeader) {
		var rfc822Part []message.NewPart
		rfc822Part, err = p.storePartsTree(originalCtx, accountID, msgID,
			path.FirstChild(), nestedHeader,
			iter, orderOffset+1, false,
			false)
		if err != nil {
			return nil, fmt.Errorf("store nested rfc822 part %v: %w", path, err)
		}
		parts = append(parts, rfc822Part...)
	}

	return parts, nil
}

func (p *partStager) storeRFC822(
	ctx context.Context,
	accountID uuid.UUID, msgID uuid.UUID,
	path message.Path,
	header textproto.Header, iter *mimeiter.Iter,
	orderOffset int, isMIMEPart, isInDigest bool,
) ([]message.NewPart, error) {
	if isMIMEPart {
		return p.storeRFC822InMIME(
			ctx,
			accountID, msgID,
			path,
			header, iter,
			orderOffset, isInDigest,
		)
	}

	log := contextlib.Logger(ctx).WithLazy(zap.Stringer("part_path", path))
	originalCtx := ctx // To prevent part_path from being duplicated in recursive calls.
	ctx = contextlib.WithLogger(ctx, log)

	partID := uuid.NewV7()
	partData := &message.ContentPartData{
		IsMIMEPart: isMIMEPart,
	}
	p.fillPartDataFromHeader(ctx, header, partData, false)
	p.fillEnvelopeFromHeader(ctx, header, partData)

	// Outer RFC822 header.
	var headerBlob bytes.Buffer
	if err := textproto.WriteHeader(&headerBlob, header); err != nil {
		return nil, MessageFormatError{
			Reason: fmt.Errorf("write part %v header: %w", path, err),
		}
	}
	partData.HeaderSize = uint32(headerBlob.Len())
	partData.HeaderLines = int64(bytes.Count(headerBlob.Bytes(), []byte("\n")))
	log.Debug("serialized rfc822 header",
		zap.Int("header_size", headerBlob.Len()),
		zap.Int("fields_count", header.Len()))

	// Inner RFC822 header.
	nestedHeader, err := iter.ReadHeader()
	if err != nil {
		return nil, MessageFormatError{
			Reason: fmt.Errorf("read nested message %v header: %w", path, err),
		}
	}

	blob, err := p.storePartBlob(ctx, accountID, msgID, partID,
		bytes.NewReader(headerBlob.Bytes()), false, p.canDeduplicate(partData))
	if err != nil {
		return nil, fmt.Errorf("store part header %v blob: %w", path, err)
	}

	// Outer message. CT: message/rfc822.
	parts := []message.NewPart{{
		ID:          partID,
		Order:       orderOffset,
		Path:        path,
		Content:     partData,
		InlineBlob:  blob.Inline,
		ExternalID:  blob.ExternalID,
		Compression: blob.Info,
		Deduped:     blob.Deduped,
		Created:     blob.Created,
	}}

	// Inner message. CT: whatever.
	rfc822Part, err := p.storePartsTree(originalCtx, accountID, msgID,
		path.FirstChild(), nestedHeader,
		iter, orderOffset+1, false,
		false)
	if err != nil {
		return nil, fmt.Errorf("store nested rfc822 part %v: %w", path, err)
	}
	parts = append(parts, rfc822Part...)

	log.Debug("stored nested rfc822 part",
		zap.Stringer("part_id", partID),
		zap.Int("order", orderOffset),
		zap.Any("content", partData),
		zap.Int("subparts_count", len(parts)-1))

	return parts, nil
}

func (s *Stager) fillEnvelopeFromHeader(ctx context.Context, header textproto.Header, data *message.ContentPartData) {
	log := contextlib.Logger(ctx)
	parsedHeader := gomail.Header{Header: gomessage.Header{Header: header}}

	envelope := &message.ContentEnvelope{}

	var err error

	envelope.Date, err = parsedHeader.Date()
	if err != nil {
		log.Error("failed to parse Date header", zap.Error(err))
	}
	envelope.Subject = header.Get("Subject")

	addrList := func(key string) ([]*message.Address, error) {
		v := header.Get(key)
		if v == "" {
			return nil, nil
		}
		return mimeutils.ParseAddressList(v)
	}

	envelope.From, err = addrList("From")
	if err != nil {
		log.Error("failed to parse From header", zap.Error(err))
	}
	envelope.Sender, err = addrList("Sender")
	if err != nil {
		log.Error("failed to parse Sender header", zap.Error(err))
	}
	envelope.ReplyTo, err = addrList("Reply-To")
	if err != nil {
		log.Error("failed to parse Reply-To header", zap.Error(err))
	}
	envelope.To, err = addrList("To")
	if err != nil {
		log.Error("failed to parse To header", zap.Error(err))
	}
	envelope.Cc, err = addrList("Cc")
	if err != nil {
		log.Error("failed to parse Cc header", zap.Error(err))
	}
	envelope.Bcc, err = addrList("Bcc")
	if err != nil {
		log.Error("failed to parse Bcc header", zap.Error(err))
	}
	envelope.InReplyTo, err = parsedHeader.MsgIDList("In-Reply-To")
	if err != nil {
		log.Error("failed to parse In-Reply-To header", zap.Error(err))
	}
	envelope.MessageID, err = parsedHeader.MessageID()
	if err != nil {
		log.Error("failed to parse Message-ID header", zap.Error(err))
	}

	if len(envelope.ReplyTo) == 0 {
		envelope.ReplyTo = envelope.From
	}
	if len(envelope.Sender) == 0 {
		envelope.Sender = envelope.From
	}

	data.Envelope = envelope
}

func (s *Stager) fillPartDataFromHeader(
	ctx context.Context, header textproto.Header, data *message.ContentPartData,
	defaultToRFC822 bool,
) {
	log := contextlib.Logger(ctx)

	parsedHeader := gomessage.Header{Header: header}

	_, ctParams, err := parsedHeader.ContentType()
	if err != nil {
		log.Error("failed to parse message content type", zap.Error(err), zap.String("header_value", header.Get("Content-Type")))
		ctParams = nil
	}

	data.Type = effectiveMediaType(header, defaultToRFC822)
	data.Params = ctParams
	if len(data.Params) == 0 {
		data.Params = nil
	}

	if parsedHeader.Has("Content-Disposition") {
		disposition, dispositionParams, err := parsedHeader.ContentDisposition()
		if err != nil {
			log.Error("failed to parse message part disposition",
				zap.Error(err),
				zap.String("header_value", header.Get("Content-Disposition")))
			disposition = ""
			dispositionParams = nil
		}
		data.Disposition = &message.Disposition{
			Value:  disposition,
			Params: dispositionParams,
		}
	}

	data.Language = mimeutils.GetContentLanguage(parsedHeader)
	data.Location = parsedHeader.Get("Content-Location")
	data.ID = parsedHeader.Get("Content-ID")
	data.Description = parsedHeader.Get("Content-Description")
	data.Encoding = parsedHeader.Get("Content-Transfer-Encoding")
}

// canDeduplicate reports whether the deduplication configuration admits the part at
// all. Only the disposition is decided here; the size threshold belongs to the
// dedup service, which only knows the final size after the copy.
func (s *Stager) canDeduplicate(data *message.ContentPartData) bool {
	if !s.cfg.Deduplicate.Enabled {
		return false
	}
	if !s.cfg.Deduplicate.AttachmentsOnly {
		return true
	}
	return data.Disposition != nil && strings.EqualFold(data.Disposition.Value, "attachment")
}

// countingWriter tallies what passes through it while the dedup service consumes
// the part. Size is always recorded because every caller needs it; Lines is only
// recorded when countLines asks for it.
type countingWriter struct {
	countLines bool
	Lines      int
	Size       int
	// pendingCR reports that the previous chunk ended with '\r', so a leading
	// '\n' in the next chunk completes a CRLF split across the two writes.
	pendingCR bool
}

func (c *countingWriter) Write(p []byte) (n int, err error) {
	n = len(p)
	if c.countLines {
		c.Lines += bytes.Count(p, []byte("\r\n"))
		if c.pendingCR && n > 0 && p[0] == '\n' {
			c.Lines++
		}
		if n > 0 {
			c.pendingCR = p[n-1] == '\r'
		}
	}
	c.Size += n
	return
}
