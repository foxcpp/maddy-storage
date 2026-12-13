package mimeutils

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/emersion/go-message/textproto"
	"github.com/stretchr/testify/require"
)

// TestHasNestedRFC822 pins that only the media type is compared: a part is an
// embedded message whatever its parameters say, exactly as IsMultipart treats a
// parametrised multipart. Comparing the whole header value instead would store
// such a part as an opaque leaf.
func TestHasNestedRFC822(t *testing.T) {
	header := func(key, value string) textproto.Header {
		var h textproto.Header
		h.Set(key, value)
		return h
	}

	cases := []struct {
		name string
		h    textproto.Header
		want bool
	}{
		{name: "bare rfc822", h: header("Content-Type", "message/rfc822"), want: true},
		{name: "bare global", h: header("Content-Type", "message/global"), want: true},
		{
			name: "parametrised rfc822",
			h:    header("Content-Type", `message/rfc822; name="x"`),
			want: true,
		},
		{
			name: "folded parametrised rfc822",
			h:    header("Content-Type", "message/rfc822;\r\n name=\"x\""),
			want: true,
		},
		{
			name: "folded parametrised global",
			h:    header("Content-Type", "message/global;\r\n name=\"x\""),
			want: true,
		},
		{name: "mixed case rfc822", h: header("Content-Type", "Message/Rfc822"), want: true},
		{name: "mixed case parametrised global", h: header("Content-Type", `MESSAGE/GLOBAL; name="x"`), want: true},
		{
			name: "surrounding space",
			h:    header("Content-Type", "  message/rfc822  "),
			want: true,
		},
		{name: "multipart with boundary", h: header("Content-Type", "multipart/mixed; boundary=foo"), want: false},
		{name: "text plain with parameter", h: header("Content-Type", `text/plain; charset="utf-8"`), want: false},
		{name: "similar message subtype", h: header("Content-Type", "message/partial"), want: false},
		{name: "empty content type", h: header("Content-Type", ""), want: false},
		{name: "absent content type", h: textproto.Header{}, want: false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, HasNestedRFC822(c.h), "Content-Type %q", c.h.Get("Content-Type"))
		})
	}
}

func TestSkipHeader(t *testing.T) {
	msgTextLF := `From: User4 <user4@domain.org>
Date: Sat, 24 Mar 2007 23:00:00 +0200
Subject: s4444

body4444`
	msgTextCRLF := strings.ReplaceAll(msgTextLF, "\n", "\r\n")

	r := bufio.NewReader(strings.NewReader(msgTextCRLF))
	if err := SkipHeader(r); err != nil {
		t.Fatal(err)
	}
	var remainder bytes.Buffer
	if _, err := io.Copy(&remainder, r); err != nil {
		t.Fatal(err)
	}
	require.Equal(t, "body4444", remainder.String())

	t.Run("lf", func(t *testing.T) {
		r := bufio.NewReader(strings.NewReader(msgTextLF))
		if err := SkipHeader(r); err != nil {
			t.Fatal(err)
		}
		var remainder bytes.Buffer
		if _, err := io.Copy(&remainder, r); err != nil {
			t.Fatal(err)
		}
		require.Equal(t, "body4444", remainder.String())
	})
}

func TestSkipHeaders(t *testing.T) {
	msgTestLF := `Message-ID: <msg@id>
In-Reply-To: <reply@to.id>
Date: Thu, 15 Feb 2007 01:02:03 +0200
Subject: subject header
From: From Real <fromuser@fromdomain.org>
To: To Real <touser@todomain.org>
Cc: Cc Real <ccuser@ccdomain.org>
Bcc: Bcc Real <bccuser@bccdomain.org>
Sender: Sender Real <senderuser@senderdomain.org>
Reply-To: ReplyTo Real <replytouser@replytodomain.org>

body`
	msgTestCRLF := strings.ReplaceAll(msgTestLF, "\n", "\r\n")

	cases := []struct {
		Name    string
		Out     string
		Include []string
		Exclude []string
	}{
		{
			Name: "no filter",
			Out:  msgTestCRLF,
		},
		{
			Name:    "from header",
			Out:     "From: From Real <fromuser@fromdomain.org>\r\n\r\nbody",
			Include: []string{"From"},
		},
		{
			Name: "no from to header",
			Out: strings.ReplaceAll(`Message-ID: <msg@id>
In-Reply-To: <reply@to.id>
Date: Thu, 15 Feb 2007 01:02:03 +0200
Subject: subject header
Cc: Cc Real <ccuser@ccdomain.org>
Bcc: Bcc Real <bccuser@bccdomain.org>
Sender: Sender Real <senderuser@senderdomain.org>
Reply-To: ReplyTo Real <replytouser@replytodomain.org>

body`, "\n", "\r\n"),
			Exclude: []string{"From", "To"},
		},
		{
			Name: "to only",
			Out: strings.ReplaceAll(`To: To Real <touser@todomain.org>

body`, "\n", "\r\n"),
			Include: []string{"From", "To"},
			Exclude: []string{"From"},
		},
	}

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			r := bufio.NewReader(strings.NewReader(msgTestCRLF))
			var output bytes.Buffer
			if err := FilterHeaderCopy(r, &output, c.Include, c.Exclude); err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(&output, r); err != nil {
				t.Fatal(err)
			}
			require.Equal(t, c.Out, output.String())
		})
	}
}
