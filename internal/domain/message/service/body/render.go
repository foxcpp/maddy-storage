package body

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime/trace"

	"github.com/emersion/go-message/textproto"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/mimeutils"
)

type PartSpecifier int

const (
	PartMIME    PartSpecifier = 1 << iota // MIME part header, invalid for root part.
	PartHeader                            // RFC822 header, valid for root part or message/*.
	PartBody                              // Text body of the message.
	PartNone    = 0
	PartDefault = PartHeader | PartBody
)

func (p PartSpecifier) Includes(other PartSpecifier) bool {
	return p&other != 0
}

type WriteOptions struct {
	DecodeCTE    bool
	EncodeBinary bool

	Specifier          PartSpecifier
	HeaderFields       []string
	HeaderFieldsExcept []string

	Offset int64
	Size   int64
}

func (r *Renderer) writeSize(
	ctx context.Context,
	msg *message.Msg, path message.Path,
	opts WriteOptions,
) (uint32, error) {
	var headerBuf bytes.Buffer
	err := r.WritePart(ctx, msg, path, &headerBuf, opts)
	if err != nil {
		return 0, fmt.Errorf("failed to write part %v: %w", path, err)
	}

	return uint32(headerBuf.Len()), nil
}

// findPartOrRaw looks the part up by path. A message stored through the raw
// fallback keeps its only part at a synthetic path, so the whole-message
// request (the empty path) has no part of its own; that part is returned
// instead so BODY[] describes the bytes that were stored.
func findPartOrRaw(msg *message.Msg, path message.Path) *message.Part {
	if p := msg.FindPart(path); p != nil {
		return p
	}
	if len(path) != 0 {
		return nil
	}
	for i := range msg.Parts {
		p := &msg.Parts[i]
		if !p.Content.IsMIMEPart && p.Content.HeaderSize == 0 {
			return p
		}
	}
	return nil
}

func (r *Renderer) PartSize(
	ctx context.Context,
	msg *message.Msg, path message.Path,
	opts WriteOptions,
) (uint32, error) {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.PartSize").End()

	if opts.DecodeCTE || opts.HeaderFieldsExcept != nil || opts.HeaderFields != nil {
		return r.writeSize(ctx, msg, path, opts)
	}

	rootPart := findPartOrRaw(msg, path)
	if rootPart == nil {
		return 0, nil
	}

	if opts.EncodeBinary && rootPart.Content.Encoding == cteBinary {
		return r.writeSize(ctx, msg, path, opts)
	}

	size := uint32(0)

	if rootPart.Content.IsMIMEPart {
		// MIME header + something.
		if opts.Specifier.Includes(PartMIME) {
			size += rootPart.Content.HeaderSize
		}

		// MIME header + RFC822 header + body (if not rfc822 itself or multipart).
		if rootPart.HasNestedMessage() {
			// Content is inner header + may be body if leaf part
			// so need to consult Nested for exact sizes.
			// (nested only present in this case).
			if opts.Specifier.Includes(PartHeader) {
				size += rootPart.Content.Nested.HeaderSize
			}
		}
	} else if opts.Specifier.Includes(PartHeader) {
		size += rootPart.Content.HeaderSize
	}

	if opts.Specifier.Includes(PartBody) {
		size += rootPart.Content.MultipartSize

		// For nested messages, Content.ContentSize includes the size of the
		// nested header that we already included above.
		if rootPart.HasNestedMessage() {
			if rootPart.Content.IsMIMEPart {
				nested := rootPart.Content.Nested
				if !nested.HasNestedMessage() && !nested.IsMultipart() {
					if opts.Specifier.Includes(PartBody) {
						size += nested.ContentSize
					}
				}
			}
		} else {
			size += rootPart.Content.ContentSize
		}

		for _, p := range msg.Parts {
			if p.Path.IsDescendantOf(rootPart.Path) {
				size += p.TotalSize()
			}
		}
	}

	if opts.Offset != 0 {
		size -= uint32(opts.Offset)
	}
	if opts.Size != 0 {
		size = uint32(min(int64(size), opts.Size))
	}

	return size, nil
}

func (r *Renderer) WritePart(
	ctx context.Context,
	msg *message.Msg, path message.Path, to io.Writer,
	opts WriteOptions,
) error {
	defer trace.StartRegion(ctx, "maddy-storage/message.usecase.WritePart").End()

	rootPart := findPartOrRaw(msg, path)
	if rootPart == nil {
		return nil
	}

	if opts.Offset != 0 || opts.Size != 0 {
		to = &offsetWriter{W: to, Offset: opts.Offset, Size: opts.Size}
	}

	if err := r.writePartTree(ctx, msg, rootPart, to, opts); err != nil {
		return fmt.Errorf("write part tree [%v]: %w", rootPart.Path, err)
	}
	return nil
}

type offsetWriter struct {
	W            io.Writer
	Offset       int64
	Size         int64
	ShortCircuit bool

	written int64
}

var errNoMoreDataNeeded = errors.New("offsetWriter finished writing necessary section")

func (o *offsetWriter) Write(p []byte) (n int, err error) {
	origLen := len(p)

	startSection := o.Offset
	endSection := o.Offset + o.Size

	pStart := startSection - o.written
	pEnd := endSection - o.written

	if pStart < 0 {
		if o.ShortCircuit {
			return 0, errNoMoreDataNeeded
		}
		return origLen, nil
	}
	if pStart > int64(len(p)) {
		pStart = int64(len(p))
	}
	if pEnd < 0 {
		if o.ShortCircuit {
			return 0, errNoMoreDataNeeded
		}
		pEnd = 0
	}
	if pEnd > int64(len(p)) {
		pEnd = int64(len(p))
	}

	p = p[pStart:pEnd]
	if len(p) == 0 {
		return origLen, nil
	}

	o.written += int64(len(p))

	_, err = o.W.Write(p)
	return origLen, err
}

func (r *Renderer) writePartTree(
	ctx context.Context,
	msg *message.Msg, part *message.Part,
	to io.Writer, opts WriteOptions,
) error {
	reader, err := r.Open(ctx, part)
	if err != nil {
		return fmt.Errorf("open part: %w", err)
	}
	defer reader.Close()
	buffered := bufio.NewReader(reader)

	if part.Content.IsMIMEPart {
		if opts.Specifier.Includes(PartMIME) {
			if opts.EncodeBinary && part.Content.Encoding == cteBinary && part.Content.IsMIMEPart && !part.HasNestedMessage() {
				hdr, err := textproto.ReadHeader(buffered)
				if err != nil {
					return fmt.Errorf("read header: %w", err)
				}
				hdr.Set("Content-Transfer-Encoding", "base64")
				if err := textproto.WriteHeader(to, hdr); err != nil {
					return fmt.Errorf("write header: %w", err)
				}
			} else {
				err := mimeutils.HeaderCopy(buffered, to)
				if err != nil {
					return fmt.Errorf("mime header copy: %w", err)
				}
			}
		} else {
			if err := mimeutils.SkipHeader(buffered); err != nil {
				return fmt.Errorf("skip mime header: %w", err)
			}
		}
	}

	// A part stored through the raw fallback was never split into header and
	// body, so it has no header block to copy or skip; the whole blob is body.
	rawFallback := !part.Content.IsMIMEPart && part.Content.HeaderSize == 0

	if !rawFallback && (!part.Content.IsMIMEPart || part.HasNestedMessage()) {
		if opts.Specifier.Includes(PartHeader) {
			if opts.EncodeBinary && part.Content.Encoding == cteBinary {
				hdr, err := textproto.ReadHeader(buffered)
				if err != nil {
					return fmt.Errorf("read header: %w", err)
				}
				hdr.Set("Content-Transfer-Encoding", "base64")
				err = mimeutils.FilterHeaderCopyParsed(hdr, to, opts.HeaderFields, opts.HeaderFieldsExcept)
				if err != nil {
					return fmt.Errorf("rfc822 header copy [%v, %v]: %w",
						opts.HeaderFields, opts.HeaderFieldsExcept, err)
				}
			} else {
				err := mimeutils.FilterHeaderCopy(buffered, to, opts.HeaderFields, opts.HeaderFieldsExcept)
				if err != nil {
					return fmt.Errorf("rfc822 header copy [%v, %v]: %w",
						opts.HeaderFields, opts.HeaderFieldsExcept, err)
				}
			}
		} else {
			if err := mimeutils.SkipHeader(buffered); err != nil {
				return fmt.Errorf("rfc822 header skip: %w", err)
			}
		}
	}

	if !opts.Specifier.Includes(PartBody) {
		return nil
	}

	if err := r.writePartBody(ctx, msg, part, to, opts, buffered); err != nil {
		return fmt.Errorf("write part body: %w", err)
	}
	return nil
}

func (r *Renderer) writePartBody(ctx context.Context, msg *message.Msg, part *message.Part, to io.Writer, opts WriteOptions, buffered *bufio.Reader) error {
	if opts.DecodeCTE && opts.EncodeBinary {
		panic("opts.DecodeCTE conflicts with opts.EncodeBinary")
	}

	// Copy message body (if non-multipart) or prologue (multipart).
	if opts.DecodeCTE {
		if _, err := mimeutils.DecodedCopy(to, buffered, part.Content.Encoding); err != nil {
			if errors.Is(err, errNoMoreDataNeeded) {
				return nil
			}
			return fmt.Errorf("decoded copy: %w", err)
		}
	} else if opts.EncodeBinary && part.Content.Encoding == cteBinary {
		if _, err := mimeutils.EncodedCopy(to, buffered, "base64"); err != nil {
			if errors.Is(err, errNoMoreDataNeeded) {
				return nil
			}
			return fmt.Errorf("decoded copy: %w", err)
		}
	} else {
		if _, err := io.Copy(to, buffered); err != nil {
			if errors.Is(err, errNoMoreDataNeeded) {
				return nil
			}
			return fmt.Errorf("body copy: %w", err)
		}
	}

	// Multipart inside RFC822 or other container.
	if part.IsMultipart() || (part.Content.Nested != nil && part.Content.Nested.IsMultipart()) {
		return r.writeMultipartBody(ctx, msg, part, to, opts)
	}

	if part.HasNestedMessage() {
		if part.IsMIMEPart() {
			if part.Content.Nested.IsMultipart() {
				return r.writeMultipartBody(ctx, msg, part, to, opts)
			} else if part.Content.Nested.HasNestedMessage() {
				return r.writeNestedRFC822Body(ctx, msg, part, to, opts)
			}
		} else {
			return r.writeNestedRFC822Body(ctx, msg, part, to, opts)
		}
	}

	return nil
}

func (r *Renderer) writeNestedRFC822Body(ctx context.Context, msg *message.Msg, part *message.Part, to io.Writer, opts WriteOptions) error {
	var nestedPart *message.Part
	for _, p := range msg.Parts {
		if p.Path.IsChildOf(part.Path) {
			nestedPart = &p
			break
		}
	}
	if nestedPart == nil {
		return fmt.Errorf("writeNestedRFC822Body: nested message without corresponding child part")
	}

	return r.writePartTree(ctx, msg, nestedPart, to, WriteOptions{
		Specifier: PartHeader | PartBody,
	})
}

func (r *Renderer) writeMultipartBody(ctx context.Context, msg *message.Msg, part *message.Part, to io.Writer, opts WriteOptions) error {
	// Every child carries the delimiter that introduced it, and the part carries
	// the frame's own close delimiter. Replaying those bytes is the only way the
	// rendered output can match the input: a synthesized line gets the leading
	// line break, transport padding and bare-delimiter shape wrong.
	for _, subPart := range msg.Parts {
		if !subPart.Path.IsChildOf(part.Path) {
			continue
		}

		if len(subPart.Content.OpenDelimiter) != 0 {
			if _, err := to.Write(subPart.Content.OpenDelimiter); err != nil {
				return fmt.Errorf("write delimiter before subpart [%v]: %w", subPart.Path, err)
			}
		}

		if err := r.writePartTree(ctx, msg, &subPart, to, WriteOptions{
			Specifier: PartMIME | PartHeader | PartBody,
			DecodeCTE: opts.DecodeCTE,
		}); err != nil {
			return fmt.Errorf("write subpart tree [%v]: %w", subPart.Path, err)
		}
	}

	// The prologue was already copied with the part blob; the close delimiter and
	// the epilogue follow the children, so only this function can place them. A
	// truncated frame recorded no close delimiter: replaying the truncation as it
	// was keeps the rendered length equal to the recorded size. A trailing
	// delimiter is an opening delimiter the input ended on, so it is replayed
	// after the children it did not introduce.
	if _, err := to.Write(part.Content.TrailingDelimiter); err != nil {
		return fmt.Errorf("write multipart trailing delimiter: %w", err)
	}
	if len(part.Content.CloseDelimiter) != 0 {
		if _, err := to.Write(part.Content.CloseDelimiter); err != nil {
			return fmt.Errorf("write multipart close delimiter: %w", err)
		}
	}
	if len(part.Content.Epilogue) != 0 {
		if _, err := to.Write(part.Content.Epilogue); err != nil {
			return fmt.Errorf("write multipart epilogue: %w", err)
		}
	}

	return nil
}
