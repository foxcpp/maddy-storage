package mimeutils

import (
	"bufio"
	"fmt"
	"io"
	"strings"

	"github.com/emersion/go-message/textproto"
)

func SkipHeader(r *bufio.Reader) error {
	for {
		line, err := r.ReadSlice('\n')
		if err != nil {
			return fmt.Errorf("SkipHeader: %w", err)
		}
		// If line is empty (message uses LF delim) or contains only CR (messages uses CRLF delim)
		if len(line) == 0 || (len(line) == 1 || line[0] == '\r') {
			break
		}
	}
	return nil
}

func HeaderCopy(r *bufio.Reader, to io.Writer) error {
	for {
		line, err := r.ReadSlice('\n')
		if err != nil {
			return fmt.Errorf("HeaderCopy: %w", err)
		}
		if _, err := to.Write(line); err != nil {
			return fmt.Errorf("HeaderCopy: %w", err)
		}
		if len(line) == 0 || (len(line) == 1 || line[0] == '\r') {
			break
		}
	}
	return nil
}

func FilterHeaderCopyParsed(parsed textproto.Header, to io.Writer, include []string, exclude []string) error {
	iter := parsed.Fields()
	for iter.Next() {
		if include != nil {
			included := false
			for _, key := range include {
				if strings.EqualFold(iter.Key(), key) {
					included = true
					break
				}
			}
			if !included {
				iter.Del()
				continue
			}
		}
		if exclude != nil {
			excluded := false
			for _, key := range exclude {
				if strings.EqualFold(iter.Key(), key) {
					excluded = true
					break
				}
			}
			if excluded {
				iter.Del()
				continue
			}
		}
	}

	return textproto.WriteHeader(to, parsed)
}

func FilterHeaderCopy(r *bufio.Reader, to io.Writer, include []string, exclude []string) error {
	if len(include) == 0 && len(exclude) == 0 {
		// Simple copy, copy lines until we reach empty line.
		return HeaderCopy(r, to)
	}

	parsed, err := textproto.ReadHeader(r)
	if err != nil {
		return err
	}
	return FilterHeaderCopyParsed(parsed, to, include, exclude)
}

// IsMultipart reports whether h declares a multipart. The media type is read
// from the raw header value, so a Content-Type that does not parse still counts
// as multipart when it starts with the prefix.
func IsMultipart(h textproto.Header) bool {
	return IsMultipartType(MediaType(h))
}

// MediaType returns the bare media type of a Content-Type header value: the
// value up to the first ';', trimmed. A folded value is cut at the first ';'
// too, which is enough because the parameter section always follows it; the
// trim then removes the fold's leading whitespace if no parameter follows. It
// returns "" when the header is absent or empty, so the caller supplies the
// MIME default.
func MediaType(h textproto.Header) string {
	raw := h.Get("Content-Type")
	base, _, _ := strings.Cut(raw, ";")
	return strings.TrimSpace(base)
}

// IsMultipartType reports whether a bare media type names a multipart.
func IsMultipartType(mediaType string) bool {
	return strings.HasPrefix(strings.ToLower(mediaType), "multipart/")
}

// IsNestedRFC822Type reports whether a bare media type names an embedded
// message.
func IsNestedRFC822Type(mediaType string) bool {
	return strings.EqualFold(mediaType, "message/rfc822") ||
		strings.EqualFold(mediaType, "message/global")
}

// HasNestedRFC822 reports whether h declares an embedded message. Only the
// media type is compared, so parameters do not hide it, matching IsMultipart.
func HasNestedRFC822(h textproto.Header) bool {
	return IsNestedRFC822Type(MediaType(h))
}
