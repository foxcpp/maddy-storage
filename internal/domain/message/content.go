package message

import (
	"strings"
	"time"

	gomail "github.com/emersion/go-message/mail"
)

type Disposition struct {
	Value  string            `json:"value"`
	Params map[string]string `json:"params,omitempty"`
}

type ContentData struct {
	Envelope *ContentEnvelope `json:"envelope"` // Copy of root part envelope.
}

type Address = gomail.Address

type ContentEnvelope struct {
	Date      time.Time  `json:"date"`
	Subject   string     `json:"subject"`
	From      []*Address `json:"from,omitempty"`
	Sender    []*Address `json:"sender,omitempty"`
	ReplyTo   []*Address `json:"reply_to,omitempty"`
	To        []*Address `json:"to,omitempty"`
	Cc        []*Address `json:"cc,omitempty"`
	Bcc       []*Address `json:"bcc,omitempty"`
	InReplyTo []string   `json:"in_reply_to,omitempty"`
	MessageID string     `json:"message_id"`
}

type ContentPartData struct {
	// Malformed message tree stored as a single part.
	Raw bool `json:"raw,omitempty"`
	// Malformed message tree but root header is readable.
	RawHeader bool `json:"raw_header,omitempty"`

	// True if the part is an immediate child a multipart.
	IsMIMEPart bool `json:"is_mime_part,omitempty"`

	// Populated based on MIME header for the part or root message header.
	Type        string       `json:"type"`                  // Content-Type value (text/plain)
	Disposition *Disposition `json:"disposition,omitempty"` // Content-Disposition

	// Populated based on MIME header for the part or root message header.
	Params      map[string]string `json:"params,omitempty"`      // Content-Type params
	ID          string            `json:"id,omitempty"`          // Content-ID
	Description string            `json:"description,omitempty"` // Content-Description
	Encoding    string            `json:"encoding,omitempty"`    // Content-Transfer-Encoding
	Language    []string          `json:"language,omitempty"`    // Content-Language tags
	Location    string            `json:"location,omitempty"`    // Content-Location link

	// Size of part body in octets, as in stored physically for this part ID.
	// For RFC822-in-MIME part case, this will match the size of inner header (so will be equal to Nested.HeaderSize).
	ContentSize  uint32 `json:"content_size,omitempty"`
	ContentLines int64  `json:"content_lines,omitempty"` // Amount of LFs in body, populated for text/* only.
	// Size of the first header in part (e.g. root RFC822 header, MIME header). For Nested
	// - size of the inner header.
	HeaderSize     uint32 `json:"header_size,omitempty"`
	HeaderLines    int64  `json:"header_num_lines,omitempty"`
	MultipartSize  uint32 `json:"multipart_size,omitempty"` // Size of multipart separators, etc.
	MultipartLines int64  `json:"multipart_lines,omitempty"`

	// Epilogue bytes kept from the multipart frame this part owns.
	Epilogue []byte `json:"epilogue,omitempty"`

	// The exact bytes of the final boundary delimiter line as consumed from the
	// input, including its leading line break, transport padding and trailing
	// line break. Empty for a truncated multipart that never reached a close
	// delimiter. These bytes are already inside MultipartSize, so they change
	// neither TotalSize nor TotalLines.
	CloseDelimiter []byte `json:"close_delimiter,omitempty"`

	// Delimiter bytes consumed after the last child that introduced none: the
	// input ended right after an opening delimiter. Unlike CloseDelimiter this is
	// not a close line, but it was still consumed, so it is kept for the render
	// to replay and counted in MultipartSize. Empty in every other case.
	TrailingDelimiter []byte `json:"trailing_delimiter,omitempty"`

	// The exact bytes of the boundary delimiter line that introduces this part,
	// as consumed from the input, including any leading line break, transport
	// padding and trailing line break. Empty for a part that was not introduced
	// by a delimiter. These bytes are already inside the parent's MultipartSize,
	// so they change neither TotalSize nor TotalLines.
	OpenDelimiter []byte `json:"open_delimiter,omitempty"`

	Nested   *ContentPartData `json:"nested,omitempty"` // Populated only if RFC822 is stored inside MIME part.
	Envelope *ContentEnvelope `json:"envelope,omitempty"`
}

func (c *ContentPartData) TotalSize() uint32 {
	return c.HeaderSize + c.MultipartSize + c.ContentSize
}

func (c *ContentPartData) TotalLines() int64 {
	return c.HeaderLines + c.MultipartLines + c.ContentLines
}

func (c *ContentPartData) HasNestedMessage() bool {
	if c.Raw { // XXX: Broken message is neither, it is a binary blob.
		return false
	}

	return strings.EqualFold(c.Type, "message/rfc822") ||
		strings.EqualFold(c.Type, "message/global")
}

func (c *ContentPartData) IsMessage() bool {
	return c.Envelope != nil
}

func (c *ContentPartData) IsMultipart() bool {
	if c.Raw { // XXX: Broken message is neither, it is a binary blob.
		return false
	}

	contentType, _, ok := strings.Cut(c.Type, "/")
	if !ok {
		return false
	}
	return strings.EqualFold(contentType, "multipart")
}

func (c *ContentPartData) IsText() bool {
	if c.Raw { // XXX: Broken message is neither, it is a binary blob.
		return false
	}

	contentType, _, ok := strings.Cut(c.Type, "/")
	if !ok {
		return false
	}
	return strings.EqualFold(contentType, "text")
}
