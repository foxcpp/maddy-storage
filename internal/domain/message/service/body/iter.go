package body

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/foxcpp/go-mimeiter"
)

// newIterator returns an iterator over r that tolerates up to maxNesting
// nested multipart frames. The caller must Free it.
//
// mimeiter counts the root multipart frame in its nesting budget, while the
// path-based limit in storePartsTree does not reach the message root at
// message.EmptyPath(). The library therefore gets one extra frame: it never
// rejects a message that the path check would have admitted, so
// ErrTooManyNestedParts, not the library error, reports excessive nesting.
func newIterator(r io.Reader, maxNesting int) (*mimeiter.Iter, error) {
	iter, err := mimeiter.New(r, mimeiter.WithMaxNesting(maxNesting+1))
	if err != nil {
		return nil, fmt.Errorf("create mime iterator: %w", err)
	}
	return iter, nil
}

// exitMultipart pops the current multipart frame. A truncated epilogue is
// tolerable and reported by the library after it has already popped the frame.
// An unreadable delimiter is tolerable too, but the library leaves the frame
// open: the walk cannot cross the line, so the fault is recorded and the
// remaining frames unwind without touching the iterator again.
//
// Any other error leaves the frame open, so it must be propagated: swallowing it
// would strand the frame and silently drop the enclosing multipart's remaining
// siblings.
func exitMultipart(iter *mimeiter.Iter, fault *delimiterFault) error {
	err := iter.ExitMultipart()
	if err == nil || errors.Is(err, mimeiter.ErrTruncatedMultipart) {
		return nil
	}
	if fault.note(err) {
		return nil
	}
	return err
}

// delimiterSpan reports the length of the leading line break in a raw
// delimiter: 2 for "\r\n", 1 for "\n" and 0 for a bare delimiter. The first
// delimiter of a frame is bare only when the frame has no prologue, because the
// iterator treats the line break before it as framing otherwise.
func delimiterSpan(raw []byte) int {
	switch {
	case bytes.HasPrefix(raw, []byte("\r\n")):
		return 2
	case bytes.HasPrefix(raw, []byte("\n")):
		return 1
	}
	return 0
}

// isSectionEnd reports whether err ends the section the iterator is reading
// rather than failing the walk.
func isSectionEnd(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, mimeiter.ErrTruncatedMultipart)
}

// isUnreadableDelimiter reports whether err is a delimiter line the iterator
// refuses to consume because it exceeds the supported maximum. RFC 2046 leaves
// transport padding unbounded, so such a line is a parse fault at the boundary:
// the bytes before it are the section's content, and nothing after it can be
// framed (design D16).
//
// A truncation is recoverable: the iterator pops the frame and the caller may
// carry on. An unreadable delimiter is not. The frame stays open and every later
// call reports the same error, so the walk must stop where it stands.
func isUnreadableDelimiter(err error) bool {
	return errors.Is(err, mimeiter.ErrDelimiterTooLong)
}

// delimiterFault marks a walk that met a delimiter line it cannot consume. The
// fault belongs to the input, not to one frame: no enclosing frame can make
// progress past the line either, so every frame still on the stack stops at the
// children it has already parsed.
type delimiterFault struct{ hit bool }

// note records err as a fault and reports whether it was one. A faulted walk
// must not touch the iterator again: the frame is left open on purpose, and the
// caller unwinds only the frames it already entered. A nil fault records
// nothing, so a reader built without a walk reports the error as before.
func (f *delimiterFault) note(err error) bool {
	if f == nil || !isUnreadableDelimiter(err) {
		return false
	}
	f.hit = true
	return true
}

// reader wraps r so that an unreadable delimiter ends the section instead of
// failing the read, recording the fault for the frames that have not unwound
// yet. Every other error passes through unchanged, so a genuine I/O failure is
// still reported.
func (f *delimiterFault) reader(r io.Reader) io.Reader {
	return &faultReader{r: r, fault: f}
}

type faultReader struct {
	r     io.Reader
	fault *delimiterFault
}

func (r *faultReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if r.fault.note(err) {
		return n, io.EOF
	}
	return n, err
}

// prologueReader yields a multipart frame's prologue followed by the framing of
// its first delimiter, reading the delimiter lazily once the prologue ends. It
// is meant to be the tail of a part blob: the blob is header || prologue ||
// framing, which is exactly what mimeutils.MultipartWriter reproduces when it
// emits a bare first delimiter.
//
// Two contracts hold for every caller:
//
//   - The first delimiter must be obtained through partBegin. storePartBlob may
//     leave the reader unread on some branches, so Read cannot be relied on to
//     have consumed the delimiter.
//   - The framing served after the prologue is not part of the logical
//     prologue. Whoever counts prologue bytes from the blob must account for it
//     separately rather than counting it twice.
type prologueReader struct {
	iter    *mimeiter.Iter
	fault   *delimiterFault
	framing []byte
	served  bool
	noParts bool
	pb      mimeiter.PartBegin
	havePB  bool
}

// ensure consumes the frame's first delimiter once. It is safe to call
// repeatedly. A frame that ends before any delimiter reports no parts, which
// partBegin passes through as havePB == false.
func (r *prologueReader) ensure() error {
	if r.havePB || r.noParts {
		return nil
	}

	pb, err := r.iter.NextPart()
	if err != nil {
		// A first delimiter the iterator cannot consume is no delimiter: the
		// frame delivered nothing and the walk ends here.
		if r.fault != nil && r.fault.note(err) {
			r.noParts = true
			return nil
		}
		if isSectionEnd(err) {
			r.noParts = true
			return nil
		}
		return fmt.Errorf("read first multipart delimiter: %w", err)
	}

	// RawDelimiter aliases iterator scratch space that the next ReadHeader or
	// NextPart overwrites, and partBegin hands it back to the caller.
	pb.RawDelimiter = bytes.Clone(pb.RawDelimiter)
	r.pb = pb
	r.havePB = true
	// Only an opening delimiter needs its leading line break in the prologue: a
	// bare first delimiter is what MultipartWriter emits for the first child.
	// A close-delimiter is replayed verbatim from ContentPartData.CloseDelimiter,
	// so folding it here would double its leading line break.
	if !pb.Final {
		r.framing = pb.RawDelimiter[:delimiterSpan(pb.RawDelimiter)]
	}
	return nil
}

// partBegin returns the frame's first delimiter, consuming it when Read has not
// reached the prologue end. havePB is false for a frame that delivered no
// delimiter.
func (r *prologueReader) partBegin() (mimeiter.PartBegin, bool, error) {
	if err := r.ensure(); err != nil {
		return mimeiter.PartBegin{}, false, err
	}
	return r.pb, r.havePB, nil
}

// Read serves prologue bytes from the iterator and then, once the prologue ends,
// the framing of the first delimiter. The framing is served from memory: as soon
// as the first delimiter is resolved the iterator sits in the first child's body,
// so asking it again would copy child bytes into the part blob.
func (r *prologueReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.served {
		return 0, io.EOF
	}
	if r.havePB || r.noParts {
		return r.readFraming(p)
	}

	n, err := r.iter.Read(p)
	if n > 0 {
		if err == nil {
			return n, nil
		}
		if r.fault != nil && r.fault.note(err) {
			// The prologue ran into a delimiter the iterator cannot consume.
			// The bytes before it are the prologue; nothing else is reachable.
			return n, nil
		}
		if !isSectionEnd(err) {
			return n, err
		}
		// The prologue ended exactly at this byte. Report it now and serve the
		// framing on the next call, which sees (0, io.EOF) from the iterator.
		return n, nil
	}
	if err != nil {
		if r.fault != nil && r.fault.note(err) {
			r.noParts = true
			return r.readFraming(p)
		}
		if !isSectionEnd(err) {
			return 0, err
		}
	}

	if err := r.ensure(); err != nil {
		return 0, err
	}
	return r.readFraming(p)
}

// readFraming serves the first delimiter's framing bytes that belong to the
// blob, and ends the reader once they are exhausted. It never consults the
// iterator: the delimiter it would return is already consumed.
func (r *prologueReader) readFraming(p []byte) (int, error) {
	if len(r.framing) == 0 {
		r.served = true
		return 0, io.EOF
	}
	n := copy(p, r.framing)
	r.framing = r.framing[n:]
	if len(r.framing) == 0 {
		r.served = true
	}
	return n, nil
}

// readEpilogue reads at most max bytes of the epilogue at the iterator's
// current position, just past a close-delimiter. It reports whether further
// epilogue bytes were discarded, which the caller warns about. The read is
// bounded and streamed: the epilogue is attacker-controlled and RFC 2046 does
// not limit it.
//
// fault, when non-nil, turns an unreadable delimiter encountered while reading
// the epilogue into a normal end: the kept bytes are the epilogue, in the same
// way a truncation ends it.
func readEpilogue(r io.Reader, max int, fault *delimiterFault) (kept []byte, truncated bool, err error) {
	if max <= 0 {
		var probe [1]byte
		n, readErr := r.Read(probe[:])
		if n > 0 {
			return nil, true, nil
		}
		if readErr != nil && !fault.note(readErr) && !isSectionEnd(readErr) {
			return nil, false, readErr
		}
		return nil, false, nil
	}

	buf := make([]byte, max)
	n, err := io.ReadFull(r, buf)
	if n == 0 {
		kept = nil
	} else {
		kept = buf[:n]
	}

	switch {
	case err == nil:
	case fault.note(err), isSectionEnd(err), errors.Is(err, io.ErrUnexpectedEOF):
		return kept, false, nil
	default:
		return kept, false, err
	}

	// The cap filled exactly: one more byte decides whether anything is lost.
	var probe [1]byte
	m, readErr := r.Read(probe[:])
	if m > 0 {
		return kept, true, nil
	}
	if readErr != nil && !fault.note(readErr) && !isSectionEnd(readErr) {
		return kept, false, readErr
	}
	return kept, false, nil
}
