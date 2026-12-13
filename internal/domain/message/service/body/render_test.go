package body

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/testutils"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// TestRendererWritePart pins the exact bytes WritePart emits for every
// specifier against a part tree, and that PartSize agrees with the length of the
// rendered output.
func TestRendererWritePart(t *testing.T) {
	type subcase struct {
		Name   string
		Path   message.Path
		Opts   WriteOptions
		Result string
	}

	cases := []struct {
		Name     string
		Text     string
		Subcases []subcase
	}{
		{
			Name: "no ct plain text",
			Text: testutils.MessageNoCT,
			Subcases: []subcase{
				{
					Name: "empty path - header body",
					Path: []int{},
					Opts: WriteOptions{
						Specifier: PartHeader | PartBody,
					},
					Result: testutils.MessageNoCT,
				},
				{
					Name: "empty path - body only",
					Path: []int{},
					Opts: WriteOptions{
						Specifier: PartBody,
					},
					Result: `body4444
`,
				},
				{
					Name: "empty path - header only",
					Path: []int{},
					Opts: WriteOptions{
						Specifier: PartHeader,
					},
					Result: `From: User4 <user4@domain.org>
Date: Sat, 24 Mar 2007 23:00:00 +0200
Subject: s4444

`,
				},
				{
					Name: "path 1",
					Path: []int{1},
					Opts: WriteOptions{
						Specifier: PartHeader | PartBody,
					},
					Result: ``,
				},
				{
					Name: "empty path - subject only",
					Path: []int{},
					Opts: WriteOptions{
						Specifier:    PartHeader,
						HeaderFields: []string{"Subject"},
					},
					Result: `Subject: s4444

`,
				},
				{
					Name: "empty path - no date",
					Path: []int{},
					Opts: WriteOptions{
						Specifier:          PartHeader,
						HeaderFieldsExcept: []string{"Date"},
					},
					Result: `From: User4 <user4@domain.org>
Subject: s4444

`,
				},
				{
					Name: "empty path - offset 2 size 5",
					Path: []int{},
					Opts: WriteOptions{
						Specifier: PartHeader | PartBody,
						Offset:    2,
						Size:      5,
					},
					Result: `om: U`,
				},
				{
					Name: "empty path - offset 2 size 5 in body",
					Path: []int{},
					Opts: WriteOptions{
						Specifier: PartBody,
						Offset:    2,
						Size:      5,
					},
					Result: `dy444`,
				},
			},
		},
		{
			Name: "multipart",
			Text: testutils.MessageMultipart,
			Subcases: []subcase{
				{
					Name: "all",
					Path: message.EmptyPath(),
					Opts: WriteOptions{
						Specifier: PartHeader | PartBody,
					},
					Result: testutils.MessageMultipart,
				},
				{
					Name: "all - header body",
					Path: []int{1},
					Opts: WriteOptions{
						Specifier: PartHeader | PartBody,
					},
					Result: `hello
`,
				},
				{
					Name: "all - header",
					Path: []int{1},
					Opts: WriteOptions{
						Specifier: PartHeader,
					},
					Result: ``,
				},
				{
					Name: "all - body",
					Path: []int{1},
					Opts: WriteOptions{
						Specifier: PartBody,
					},
					Result: `hello
`,
				},
				{
					Name: "all - mime",
					Path: []int{1},
					Opts: WriteOptions{
						Specifier: PartMIME,
					},
					Result: `Content-Type: text/x-myown; charset=us-ascii

`,
				},
			},
		},
		{
			Name: "multipart rfc822",
			Text: testutils.MessageMultipartRFC822,
			Subcases: []subcase{
				{
					Name: "all",
					Path: message.EmptyPath(),
					Opts: WriteOptions{
						Specifier: PartHeader | PartBody,
					},
					Result: testutils.MessageMultipartRFC822,
				},
				{
					Name: "part 1 - body",
					Path: []int{1},
					Opts: WriteOptions{
						Specifier: PartBody,
					},
					Result: `hello
`,
				},
				{
					Name: "part 2 - body",
					Path: []int{2},
					Opts: WriteOptions{
						Specifier: PartBody,
					},
					Result: `Sub MIME prologue
--sub1
Content-Type: text/html

<p>Hello world</p>

--sub1
Content-Type: text/plain

Hello another world

--sub1--
Sub MIME epilogue
`,
				},
				{
					Name: "part 1 - mime",
					Path: []int{1},
					Opts: WriteOptions{
						Specifier: PartMIME,
					},
					Result: `Content-Type: text/x-myown; charset=us-ascii

`,
				},
				{
					Name: "part 2 - mime",
					Path: []int{2},
					Opts: WriteOptions{
						Specifier: PartMIME,
					},
					Result: `Content-Type: message/rfc822

`,
				},
				{
					Name: "part 2 - header",
					Path: []int{2},
					Opts: WriteOptions{
						Specifier: PartHeader,
					},
					Result: `From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg
Content-Type: multipart/alternative; boundary="sub1"

`,
				},
				{
					Name: "part 2.1 - all",
					Path: []int{2, 1},
					Opts: WriteOptions{
						Specifier: PartMIME | PartHeader | PartBody,
					},
					Result: `Content-Type: text/html

<p>Hello world</p>
`,
				},
				{
					Name: "part 2.1 - mime, body",
					Path: []int{2, 1},
					Opts: WriteOptions{
						Specifier: PartMIME | PartBody,
					},
					Result: `Content-Type: text/html

<p>Hello world</p>
`,
				},
				{
					Name: "part 2.1 - header",
					Path: []int{2, 1},
					Opts: WriteOptions{
						Specifier: PartHeader | PartBody,
					},
					Result: `<p>Hello world</p>
`,
				},
				{
					Name: "part 2.2 - all",
					Path: []int{2, 2},
					Opts: WriteOptions{
						Specifier: PartMIME | PartHeader | PartBody,
					},
					Result: `Content-Type: text/plain

Hello another world
`,
				},
			},
		},
		{
			Name: "rfc822 in mime in rfc822",
			Text: testutils.MessageMultipartRFC822Digest,
			Subcases: []subcase{
				{
					Name: "all",
					Path: message.EmptyPath(),
					Opts: WriteOptions{
						Specifier: PartMIME | PartHeader | PartBody,
					},
					Result: testutils.MessageMultipartRFC822Digest,
				},
				{
					Name: "mime",
					Path: message.EmptyPath(),
					Opts: WriteOptions{
						Specifier: PartMIME,
					},
					Result: "",
				},
				{
					Name: "header",
					Path: message.EmptyPath(),
					Opts: WriteOptions{
						Specifier: PartHeader,
					},
					Result: `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: message/rfc822

`,
				},
				{
					Name: "body",
					Opts: WriteOptions{
						Specifier: PartBody,
					},
					Result: `From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg
Content-Type: multipart/digest; boundary="foo"

--foo

From: m1@example.com
Subject: m1

m1 body

--foo
X-Mime: m2 header

From: m2@example.com
Subject: m2

m2 body

--foo--
`,
				},
				{
					Name: "path 1 - all",
					Path: []int{1},
					Opts: WriteOptions{
						Specifier: PartMIME | PartHeader | PartBody,
					},
					Result: `From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg
Content-Type: multipart/digest; boundary="foo"

--foo

From: m1@example.com
Subject: m1

m1 body

--foo
X-Mime: m2 header

From: m2@example.com
Subject: m2

m2 body

--foo--
`,
				},
				{
					Name: "path 1 - header",
					Path: []int{1},
					Opts: WriteOptions{
						Specifier: PartHeader,
					},
					Result: `From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg
Content-Type: multipart/digest; boundary="foo"

`,
				},
				{
					Name: "path 1 - text",
					Path: []int{1},
					Opts: WriteOptions{
						Specifier: PartBody,
					},
					Result: `--foo

From: m1@example.com
Subject: m1

m1 body

--foo
X-Mime: m2 header

From: m2@example.com
Subject: m2

m2 body

--foo--
`,
				},
				{
					Name: "path 1.1 - all",
					Path: []int{1, 1},
					Opts: WriteOptions{
						Specifier: PartMIME | PartHeader | PartBody,
					},
					Result: `
From: m1@example.com
Subject: m1

m1 body
`,
				},
				{
					Name: "path 1.1 - header, body",
					Path: []int{1, 1},
					Opts: WriteOptions{
						Specifier: PartHeader | PartBody,
					},
					Result: `From: m1@example.com
Subject: m1

m1 body
`,
				},
				{
					Name: "path 1.1 - mime",
					Path: []int{1, 1},
					Opts: WriteOptions{
						Specifier: PartMIME,
					},
					Result: `
`,
				},
				{
					Name: "path 1.1 - text",
					Path: []int{1, 1},
					Opts: WriteOptions{
						Specifier: PartBody,
					},
					Result: `m1 body
`,
				},
				{
					Name: "path 1.2 - all",
					Path: []int{1, 2},
					Opts: WriteOptions{
						Specifier: PartMIME | PartHeader | PartBody,
					},
					Result: `X-Mime: m2 header

From: m2@example.com
Subject: m2

m2 body
`,
				},
				{
					Name: "path 1.2 - header,body",
					Path: []int{1, 2},
					Opts: WriteOptions{
						Specifier: PartHeader | PartBody,
					},
					Result: `From: m2@example.com
Subject: m2

m2 body
`,
				},
				{
					Name: "path 1.2 - mime",
					Path: []int{1, 2},
					Opts: WriteOptions{
						Specifier: PartMIME,
					},
					Result: `X-Mime: m2 header

`,
				},
				{
					Name: "path 1.2 - header",
					Path: []int{1, 2},
					Opts: WriteOptions{
						Specifier: PartHeader,
					},
					Result: `From: m2@example.com
Subject: m2

`,
				},
				{
					Name: "path 1.2 - text",
					Path: []int{1, 2},
					Opts: WriteOptions{
						Specifier: PartBody,
					},
					Result: `m2 body
`,
				},
			},
		},
	}

	stager, _, _ := newTestStager(t, Config{}, compress.Config{}, nil)
	renderer := NewRenderer(nil, nil)

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

			crlfText := strings.ReplaceAll(c.Text, "\n", "\r\n")
			prepared, err := stager.rawMessage(ctx, uuid.NewV7(), time.Time{}, nil, int64(len(crlfText)), strings.NewReader(crlfText))
			require.NoError(t, err)
			t.Cleanup(func() { _ = prepared.Close() })

			storedMsg, err := message.New(prepared.Message, nil)
			require.NoError(t, err)

			for _, subcase := range c.Subcases {
				t.Run(subcase.Name, func(t *testing.T) {
					crlfResult := strings.ReplaceAll(subcase.Result, "\n", "\r\n")

					expectedSize, err := renderer.PartSize(ctx, storedMsg, subcase.Path, subcase.Opts)
					require.NoError(t, err)

					var out bytes.Buffer
					err = renderer.WritePart(ctx, storedMsg, subcase.Path, &out, subcase.Opts)
					require.NoError(t, err)

					require.Equal(t, crlfResult, out.String())
					require.Equal(t, int(expectedSize), out.Len(),
						"PartSize value does not match the actual returned part size")
				})
			}
		})
	}
}

// TestRendererWritePartMultipartFraming pins that a multipart's prologue and
// epilogue reach the rendered output at every nesting level, so a full render
// reproduces the received bytes.
func TestRendererWritePartMultipartFraming(t *testing.T) {
	stager, _, _ := newTestStager(t, Config{}, compress.Config{}, nil)
	renderer := NewRenderer(nil, nil)

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	crlfText := strings.ReplaceAll(testutils.MessageMultipartRFC822, "\n", "\r\n")

	prepared, err := stager.rawMessage(ctx, uuid.NewV7(), time.Time{}, nil, int64(len(crlfText)), strings.NewReader(crlfText))
	require.NoError(t, err)
	t.Cleanup(func() { _ = prepared.Close() })

	storedMsg, err := message.New(prepared.Message, nil)
	require.NoError(t, err)

	opts := WriteOptions{Specifier: PartHeader | PartBody}
	expectedSize, err := renderer.PartSize(ctx, storedMsg, message.EmptyPath(), opts)
	require.NoError(t, err)

	var out bytes.Buffer
	require.NoError(t, renderer.WritePart(ctx, storedMsg, message.EmptyPath(), &out, opts))

	require.Equal(t, crlfText, out.String(), "a full render must reproduce the input")
	require.Equal(t, int(expectedSize), out.Len(), "the reported size must equal the rendered length")
	for _, marker := range []string{
		"Root MIME prologue\r\n",
		"Sub MIME prologue\r\n",
		"Sub MIME epilogue\r\n",
		"Root MIME epilogue\r\n",
	} {
		require.Contains(t, out.String(), marker)
	}
}
