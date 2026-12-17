package messageusecase

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/locker"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/message/service/body"
	"github.com/foxcpp/maddy-storage/internal/domain/message/service/flags"
	"github.com/foxcpp/maddy-storage/internal/domain/metadata"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/internal/pkg/testutils"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
)

func initMessageTestUsecase(t *testing.T) (Usecase, *storememory.Store, *account.Account) {
	t.Helper()

	return initMessageTestUsecaseWithConfig(t, Config{})
}

// rebuildBodyServices rebuilds the read and write services over the given
// dependencies, exactly as New does. Tests call it after swapping one of them:
// the services snapshot their dependencies at construction, so a probe assigned
// to a Usecase field alone would be bypassed by the very call under test.
func (uc *Usecase) rebuildBodyServices(blobs blob.Store, temp blob.Store, locks locker.Locker, dedupSvc dedup.Service) error {
	codec, err := compress.New(uc.cfg.Compress)
	if err != nil {
		return err
	}
	uc.renderer = body.NewRenderer(blobs, codec)
	uc.gc = body.NewBlobGC(blobs, locks, uc.repos)
	uc.stager = body.NewStager(uc.cfg.bodyConfig(), blobs, temp, locks, codec, dedupSvc, uc.gc)
	uc.flagOps = flags.New(uc.repos)
	return nil
}

// swapBodyDeps replaces the dependencies of every body service and rebuilds
// them over the given values. Every dependency is explicit: the use case holds
// none of them, so a caller that wants the current store or locker passes it
// itself. The deduplication service is rebuilt from uc.cfg after dedupOverride
// is applied, exactly as New does.
//
// Call it after replacing uc.repos: the rebuilt services capture it now, and
// the rebuild reaches both the service graph and uc.gc, so a swap after uc.repos
// was replaced is what makes the probe visible to reclamation too.
func (uc *Usecase) swapBodyDeps(t *testing.T, blobs blob.Store, temp blob.Store, locks locker.Locker, dedupOverride func(dedup.Service) dedup.Service) {
	t.Helper()

	svc, err := dedup.New(uc.cfg.Deduplicate, blobs, temp)
	require.NoError(t, err)
	if dedupOverride != nil {
		svc = dedupOverride(svc)
	}
	require.NoError(t, uc.rebuildBodyServices(blobs, temp, locks, svc))
}

// initMessageTestUsecaseWithConfig builds a use case over a fresh in-memory
// database and blob store with an explicit configuration.
func initMessageTestUsecaseWithConfig(t *testing.T, cfg Config) (Usecase, *storememory.Store, *account.Account) {
	t.Helper()

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	blobStore := storememory.New()

	db, repos := testrepos.New(t)

	acctUC := accountusecase.NewAccount(
		accountusecase.Cfg{},
		repos,
		accountusecase.StubAuth{},
	)
	acct, err := acctUC.Create(ctx, "test_account")
	if err != nil {
		t.Fatal(err)
	}

	searcher := newSearcher(db)

	uc, err := New(
		cfg,
		repos,
		searcher,
		blobStore, blobStore,
		lockmemory.New(),
	)
	if err != nil {
		t.Fatal(err)
	}

	return uc, blobStore, acct
}

// createTestMessageWithAttachment stores a multipart message with one attachment in
// INBOX and returns the resulting message plus the raw bytes used.
func createTestMessageWithAttachment(t *testing.T, uc Usecase, acct *account.Account, name, body string) *message.Msg {
	t.Helper()

	raw := "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: t\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=xyz\r\n" +
		"\r\n" +
		"--xyz\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"hello\r\n" +
		"--xyz\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=\"" + name + "\"\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n" +
		body + "\r\n" +
		"--xyz--\r\n"

	msg, err := createTestMessageRaw(t, uc, acct, raw)
	require.NoError(t, err)
	return msg
}

// createTestMessageRaw stores raw verbatim in INBOX and returns the resulting
// message. Unlike createTestMessageWithAttachment it hands the error back, so a
// caller can drive a deliberately broken message through the same path.
func createTestMessageRaw(t *testing.T, uc Usecase, acct *account.Account, raw string) (*message.Msg, error) {
	t.Helper()
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	data, err := uc.CreateMessage(ctx, acct.ID, "INBOX", time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	if err != nil {
		return nil, err
	}
	return data.Msg, nil
}

var errTestUnlock = errors.New("test lock release failed")

type failingReleaseLocker struct {
	inner    *lockmemory.Locker
	released []string
}

func (l *failingReleaseLocker) Lock(ctx context.Context, name string) (func() error, error) {
	release, err := l.inner.Lock(ctx, name)
	if err != nil {
		return nil, err
	}
	return func() error {
		l.released = append(l.released, name)
		return errors.Join(release(), errTestUnlock)
	}, nil
}

func TestMessage_ReleaseFailureAfterCommit(t *testing.T) {
	for _, path := range []string{"folder", "direct repository"} {
		t.Run(path, func(t *testing.T) {
			uc, blobs, temp, acct, _ := initDedupTestUsecase(t, dedup.DefaultConfig(true))
			locks := &failingReleaseLocker{inner: lockmemory.New()}
			uc.swapBodyDeps(t, blobs, temp, locks, nil)
			core, logs := observer.New(zap.ErrorLevel)
			ctx := contextlib.WithLogger(context.Background(), zap.New(core))
			raw := multipartAttachments(strings.Repeat("a", 20000), strings.Repeat("b", 20000))

			var msg *message.Msg
			var err error
			if path == "folder" {
				var data *CreateData
				data, err = uc.CreateMessage(ctx, acct.ID, "INBOX", time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
				require.NotNil(t, data)
				msg = data.Msg
			} else {
				msg, err = uc.bufferStoreMessage(ctx, acct.ID, 0, time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
			}
			require.NotNil(t, msg)
			stored, readErr := uc.repos.Message().GetByIDs(ctx, 0, message.PartialMsgFull, msg.ID)
			require.NoError(t, readErr)
			require.Len(t, stored, 1, "the message was already durably stored")
			require.Len(t, locks.released, 2, "all acquired locks must be released")
			require.NoError(t, err, "a release failure after commit must not cause a retry")
			entries := logs.FilterMessage("failed to release blob locks after commit").All()
			require.Len(t, entries, 1)
			require.Contains(t, fmt.Sprint(entries[0].ContextMap()["error"]), errTestUnlock.Error())
			require.Equal(t, msg.ID.String(), entries[0].ContextMap()["message_id"])
		})
	}
}

func TestMessage_ReleaseFailureDuringAbort(t *testing.T) {
	uc, blobs, temp, acct, _ := initDedupTestUsecase(t, dedup.DefaultConfig(true))
	locks := &failingReleaseLocker{inner: lockmemory.New()}
	uc.swapBodyDeps(t, blobs, temp, locks, nil)
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	raw := multipartAttachments(strings.Repeat("a", 20000), strings.Repeat("b", 20000))
	prepared, err := uc.PrepareMessage(ctx, acct.ID, time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	require.ErrorIs(t, uc.RemoveDanglingParts(ctx, prepared), errTestUnlock)
	require.Len(t, locks.released, 2, "abort must attempt every release")
}

func TestMessage_DisabledDeduplicationUsesGeneratedNames(t *testing.T) {
	uc, blobs, acct := initMessageTestUsecase(t)
	msg := createTestMessageWithAttachment(t, uc, acct, "a.txt", strings.Repeat("x", 20000))

	for _, p := range msg.Parts {
		if p.ExternalBlobID == "" {
			continue
		}
		require.NotContains(t, p.ExternalBlobID, "/", "generated names carry no path separator")
		require.Contains(t, p.ExternalBlobID, acct.ID.String())
	}
	require.NotZero(t, blobs.Len())
}

// TestMessage_ExternalPartAccounting pins the size and line accounting of a part
// that actually goes to the blob store. Every fixture in TestMessage_CreateMessage
// is small enough to stay inline, so without this the counting on the external path
// is untested and an undercount silently underflows ContentSize.
//
// The attachment body has to contain newlines, otherwise ContentLines is zero for
// correct and broken implementations alike.
func TestMessage_ExternalPartAccounting(t *testing.T) {
	uc, _, acct := initMessageTestUsecase(t)

	const lines = 200
	body := strings.Repeat(strings.Repeat("a", 99)+"\r\n", lines)

	msg := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)

	var attachment *message.Part
	for i := range msg.Parts {
		if msg.Parts[i].ExternalBlobID != "" {
			attachment = &msg.Parts[i]
		}
	}
	require.NotNil(t, attachment, "the attachment must be large enough to be stored externally")
	require.Empty(t, attachment.Inline, "an external part keeps no inline copy")

	// The body is one octet per character and one line per CRLF.
	require.Equal(t, uint32(len(body)), attachment.Content.ContentSize)
	require.Equal(t, int64(lines), attachment.Content.ContentLines)

	// Delimiter line breaks belong to the multipart part that owns them, so a
	// child carries no multipart lines of its own even when its body ends with
	// a line break before the next delimiter.
	require.Zero(t, attachment.Content.MultipartLines)

	// Per-part totals must add up, and so must the message total.
	require.Equal(t, attachment.Content.HeaderSize+attachment.Content.ContentSize,
		attachment.TotalSize())
	require.Equal(t, attachment.Content.HeaderLines+int64(lines),
		attachment.TotalLines())

	var sum uint32
	var totalLines int64
	for _, p := range msg.Parts {
		sum += p.TotalSize()
		totalLines += p.TotalLines()
	}
	require.Equal(t, sum, msg.TotalSize)

	// The message total must include the whole body, not just the inline parts:
	// an undercounted attachment would make it too small.
	require.Greater(t, msg.TotalSize, uint32(len(body)))
	require.NotZero(t, attachment.Content.ContentSize)
}

func TestMessage_CreateMessage(t *testing.T) {
	uc, blobs, acct := initMessageTestUsecase(t)
	now := time.Now().In(time.UTC)

	cases := []struct {
		Skip      bool
		Name      string
		Text      string
		Data      *message.Msg
		PartBlobs map[string]string // by stringified path
	}{
		{
			Name: "no ct plain text",
			Text: testutils.MessageNoCT,
			Data: &message.Msg{
				ReceivedAt: now,
				Meta:       metadata.New(),
				Flags:      []string{"$testFlag"},
				TotalSize:  99,
				Content:    &message.ContentData{},
				Parts: []message.Part{
					{
						Path: message.EmptyPath(),
						Content: &message.ContentPartData{
							Type:         "text/plain",
							HeaderSize:   uint32(len(strings.ReplaceAll(testutils.MessageNoCT, "\n", "\r\n")) - 10),
							HeaderLines:  4,
							ContentSize:  10,
							ContentLines: 1,
							Envelope: &message.ContentEnvelope{
								Date: time.Date(2007, time.March, 24, 23, 0, 00, 00,
									time.FixedZone("", 2*3600)),
								Subject: "s4444",
								From:    []*message.Address{{Name: "User4", Address: "user4@domain.org"}},
								Sender:  []*message.Address{{Name: "User4", Address: "user4@domain.org"}},
								ReplyTo: []*message.Address{{Name: "User4", Address: "user4@domain.org"}},
							},
						},
					},
				},
			},
			PartBlobs: map[string]string{
				"": testutils.MessageNoCT,
			},
		},
		{
			Name: "text plain envelope",
			Text: testutils.MessageEnvelope,
			Data: &message.Msg{
				ReceivedAt: now,
				Meta:       metadata.New(),
				Flags:      []string{"$testFlag"},
				TotalSize:  381,
				Content:    &message.ContentData{},
				Parts: []message.Part{
					{
						Path: message.EmptyPath(),
						Content: &message.ContentPartData{
							Type:         "text/plain",
							HeaderSize:   uint32(len(strings.ReplaceAll(testutils.MessageEnvelope, "\n", "\r\n")) - 6),
							HeaderLines:  11,
							ContentSize:  6,
							ContentLines: 1,
							Envelope: &message.ContentEnvelope{
								Date:      time.Date(2007, time.February, 15, 1, 2, 3, 0, time.FixedZone("", 2*3600)),
								Subject:   "subject header",
								From:      []*message.Address{{Name: "From Real", Address: "fromuser@fromdomain.org"}},
								Sender:    []*message.Address{{Name: "Sender Real", Address: "senderuser@senderdomain.org"}},
								ReplyTo:   []*message.Address{{Name: "ReplyTo Real", Address: "replytouser@replytodomain.org"}},
								To:        []*message.Address{{Name: "To Real", Address: "touser@todomain.org"}},
								Cc:        []*message.Address{{Name: "Cc Real", Address: "ccuser@ccdomain.org"}},
								Bcc:       []*message.Address{{Name: "Bcc Real", Address: "bccuser@bccdomain.org"}},
								InReplyTo: []string{"reply@to.id"},
								MessageID: "msg@id",
							},
						},
					},
				},
			},
			PartBlobs: map[string]string{
				"": testutils.MessageEnvelope,
			},
		},
		{
			Name: "text plain malformed envelope",
			Text: testutils.MessageMalformedEnvelope,
			Data: &message.Msg{
				ReceivedAt: now,
				Meta:       metadata.New(),
				Flags:      []string{"$testFlag"},
				TotalSize:  100,
				Content:    &message.ContentData{},
				Parts: []message.Part{
					{
						Path: message.EmptyPath(),
						Content: &message.ContentPartData{
							Type:         "text/plain",
							HeaderSize:   uint32(len(strings.ReplaceAll(testutils.MessageMalformedEnvelope, "\n", "\r\n")) - 6),
							HeaderLines:  5,
							ContentSize:  6,
							ContentLines: 1,
							Envelope: &message.ContentEnvelope{
								Date:    time.Date(2007, time.February, 15, 1, 2, 3, 0, time.FixedZone("", 2*3600)),
								From:    []*message.Address{{Name: "Real Name", Address: "user@domain"}},
								Sender:  []*message.Address{{Name: "Real Name", Address: "user@domain"}},
								ReplyTo: []*message.Address{{Name: "Real Name", Address: "user@domain"}},
							},
						},
					},
				},
			},
			PartBlobs: map[string]string{
				"": testutils.MessageMalformedEnvelope,
			},
		},
		{
			Name: "multipart mixed",
			Text: testutils.MessageMultipart,
			Data: &message.Msg{
				ReceivedAt: now,
				Meta:       metadata.New(),
				Flags:      []string{"$testFlag"},
				TotalSize:  217,
				Content:    &message.ContentData{},
				Parts: []message.Part{
					{
						Path:  message.EmptyPath(),
						Order: 0,
						Content: &message.ContentPartData{
							Type: "multipart/mixed",
							Params: map[string]string{
								"boundary": "foo bar",
							},
							HeaderSize:     136,
							HeaderLines:    6,
							MultipartSize:  26,
							MultipartLines: 3,
							CloseDelimiter: []byte("\r\n--foo bar--\r\n"),
							Envelope: &message.ContentEnvelope{
								Date:    time.Date(2007, time.March, 24, 23, 0, 0, 0, time.FixedZone("", 2*3600)),
								From:    []*message.Address{{Name: "", Address: "user@domain.org"}},
								Sender:  []*message.Address{{Name: "", Address: "user@domain.org"}},
								ReplyTo: []*message.Address{{Name: "", Address: "user@domain.org"}},
							},
						},
					},
					{
						Path:  []int{1},
						Order: 1,
						Content: &message.ContentPartData{
							IsMIMEPart: true,
							Type:       "text/x-myown",
							Params: map[string]string{
								"charset": "us-ascii",
							},
							HeaderSize:    48,
							HeaderLines:   2,
							ContentSize:   7,
							ContentLines:  1,
							OpenDelimiter: []byte("--foo bar\r\n"),
						},
					},
				},
			},
			PartBlobs: map[string]string{
				"": `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: multipart/mixed; boundary="foo
 bar"

`,
				"1": `Content-Type: text/x-myown; charset=us-ascii

hello
`,
			},
		},
		{
			Name: "multipart rfc822",
			Text: testutils.MessageMultipartRFC822NoPrologueEpilogue,
			Data: &message.Msg{
				ReceivedAt: now,
				Meta:       metadata.New(),
				Flags:      []string{"$testFlag"},
				TotalSize:  522,
				Content:    &message.ContentData{},
				Parts: []message.Part{
					{
						Path:  message.EmptyPath(),
						Order: 0,
						Content: &message.ContentPartData{
							Type: "multipart/mixed",
							Params: map[string]string{
								"boundary": "foo bar",
							},
							HeaderSize:     136,
							HeaderLines:    6,
							MultipartSize:  39,
							MultipartLines: 5,
							CloseDelimiter: []byte("\r\n--foo bar--\r\n"),
							Envelope: &message.ContentEnvelope{
								Date: time.Date(2007, time.March, 24, 23, 0, 0, 0,
									time.FixedZone("", 2*3600)),
								From:    []*message.Address{{Name: "", Address: "user@domain.org"}},
								Sender:  []*message.Address{{Name: "", Address: "user@domain.org"}},
								ReplyTo: []*message.Address{{Name: "", Address: "user@domain.org"}},
							},
						},
					},
					{
						Path:  []int{1},
						Order: 1,
						Content: &message.ContentPartData{
							IsMIMEPart: true,
							Type:       "text/x-myown",
							Params: map[string]string{
								"charset": "us-ascii",
							},
							HeaderSize:    48,
							HeaderLines:   2,
							ContentSize:   7,
							ContentLines:  1,
							OpenDelimiter: []byte("--foo bar\r\n"),
						},
					},
					{
						Path:  []int{2},
						Order: 2,
						Content: &message.ContentPartData{
							IsMIMEPart:     true,
							Type:           "message/rfc822",
							HeaderSize:     32,
							HeaderLines:    2,
							MultipartSize:  30,
							MultipartLines: 5,
							CloseDelimiter: []byte("\r\n--sub1--\r\n"),
							OpenDelimiter:  []byte("\r\n--foo bar\r\n"),
							ContentSize:    134,
							ContentLines:   5,
							Nested: &message.ContentPartData{
								Type: "multipart/alternative",
								Params: map[string]string{
									"boundary": "sub1",
								},
								HeaderSize:  134,
								HeaderLines: 5,
								Envelope: &message.ContentEnvelope{
									Date: time.Date(
										2012, time.August, 12, 12, 34, 56, 0,
										time.FixedZone("", 4*3600),
									),
									Subject: "submsg",
									From:    []*message.Address{{Name: "", Address: "sub@domain.org"}},
									Sender:  []*message.Address{{Name: "", Address: "sub@domain.org"}},
									ReplyTo: []*message.Address{{Name: "", Address: "sub@domain.org"}},
								},
							},
						},
					},
					{
						Path:  []int{2, 1},
						Order: 3,
						Content: &message.ContentPartData{
							IsMIMEPart:    true,
							Type:          "text/html",
							HeaderSize:    27,
							HeaderLines:   2,
							ContentSize:   20,
							ContentLines:  1,
							OpenDelimiter: []byte("--sub1\r\n"),
						},
					},
					{
						Path:  []int{2, 2},
						Order: 4,
						Content: &message.ContentPartData{
							IsMIMEPart:    true,
							Type:          "text/plain",
							HeaderSize:    28,
							HeaderLines:   2,
							ContentSize:   21,
							ContentLines:  1,
							OpenDelimiter: []byte("\r\n--sub1\r\n"),
						},
					},
				},
			},
			PartBlobs: map[string]string{
				"": `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: multipart/mixed; boundary="foo
 bar"

`,
				"1": `Content-Type: text/x-myown; charset=us-ascii

hello
`,
				"2": `Content-Type: message/rfc822

From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg
Content-Type: multipart/alternative; boundary="sub1"

`,
				"2.1": `Content-Type: text/html

<p>Hello world</p>
`,
				"2.2": `Content-Type: text/plain

Hello another world
`,
			},
		},
		{
			Name: "multipart rfc822 with framing",
			Text: testutils.MessageMultipartRFC822,
			Data: &message.Msg{
				ReceivedAt: now,
				Meta:       metadata.New(),
				Flags:      []string{"$testFlag"},
				TotalSize:  602,
				Content:    &message.ContentData{},
				Parts: []message.Part{
					{
						Path:  message.EmptyPath(),
						Order: 0,
						Content: &message.ContentPartData{
							Type: "multipart/mixed",
							Params: map[string]string{
								"boundary": "foo bar",
							},
							HeaderSize:     136,
							HeaderLines:    6,
							MultipartSize:  81,
							MultipartLines: 8,
							Epilogue:       []byte("Root MIME epilogue\r\n"),
							CloseDelimiter: []byte("\r\n--foo bar--\r\n"),
							Envelope: &message.ContentEnvelope{
								Date: time.Date(2007, time.March, 24, 23, 0, 0, 0,
									time.FixedZone("", 2*3600)),
								From:    []*message.Address{{Name: "", Address: "user@domain.org"}},
								Sender:  []*message.Address{{Name: "", Address: "user@domain.org"}},
								ReplyTo: []*message.Address{{Name: "", Address: "user@domain.org"}},
							},
						},
					},
					{
						Path:  []int{1},
						Order: 1,
						Content: &message.ContentPartData{
							IsMIMEPart: true,
							Type:       "text/x-myown",
							Params: map[string]string{
								"charset": "us-ascii",
							},
							HeaderSize:    48,
							HeaderLines:   2,
							ContentSize:   7,
							ContentLines:  1,
							OpenDelimiter: []byte("\r\n--foo bar\r\n"),
						},
					},
					{
						Path:  []int{2},
						Order: 2,
						Content: &message.ContentPartData{
							IsMIMEPart:     true,
							Type:           "message/rfc822",
							HeaderSize:     32,
							HeaderLines:    2,
							MultipartSize:  68,
							MultipartLines: 7,
							ContentSize:    134,
							ContentLines:   5,
							Epilogue:       []byte("Sub MIME epilogue\r\n"),
							CloseDelimiter: []byte("\r\n--sub1--\r\n"),
							OpenDelimiter:  []byte("\r\n--foo bar\r\n"),
							Nested: &message.ContentPartData{
								Type: "multipart/alternative",
								Params: map[string]string{
									"boundary": "sub1",
								},
								HeaderSize:  134,
								HeaderLines: 5,
								Envelope: &message.ContentEnvelope{
									Date: time.Date(
										2012, time.August, 12, 12, 34, 56, 0,
										time.FixedZone("", 4*3600),
									),
									Subject: "submsg",
									From:    []*message.Address{{Name: "", Address: "sub@domain.org"}},
									Sender:  []*message.Address{{Name: "", Address: "sub@domain.org"}},
									ReplyTo: []*message.Address{{Name: "", Address: "sub@domain.org"}},
								},
							},
						},
					},
					{
						Path:  []int{2, 1},
						Order: 3,
						Content: &message.ContentPartData{
							IsMIMEPart:    true,
							Type:          "text/html",
							HeaderSize:    27,
							HeaderLines:   2,
							ContentSize:   20,
							ContentLines:  1,
							OpenDelimiter: []byte("\r\n--sub1\r\n"),
						},
					},
					{
						Path:  []int{2, 2},
						Order: 4,
						Content: &message.ContentPartData{
							IsMIMEPart:    true,
							Type:          "text/plain",
							HeaderSize:    28,
							HeaderLines:   2,
							ContentSize:   21,
							ContentLines:  1,
							OpenDelimiter: []byte("\r\n--sub1\r\n"),
						},
					},
				},
			},
			PartBlobs: map[string]string{
				"": `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: multipart/mixed; boundary="foo
 bar"

Root MIME prologue
`,
				"1": `Content-Type: text/x-myown; charset=us-ascii

hello
`,
				"2": `Content-Type: message/rfc822

From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg
Content-Type: multipart/alternative; boundary="sub1"

Sub MIME prologue`,
				"2.1": `Content-Type: text/html

<p>Hello world</p>
`,
				"2.2": `Content-Type: text/plain

Hello another world
`,
			},
		},
		{
			Name: "rfc822",
			Text: testutils.MessageRFC822,
			Data: &message.Msg{
				ReceivedAt: now,
				Meta:       metadata.New(),
				Flags:      []string{"$testFlag"},
				TotalSize:  206,
				Content:    &message.ContentData{},
				Parts: []message.Part{
					{
						Path:  message.EmptyPath(),
						Order: 0,
						Content: &message.ContentPartData{
							Type:        "message/rfc822",
							HeaderSize:  113,
							HeaderLines: 5,
							Envelope: &message.ContentEnvelope{
								Date: time.Date(2007, time.March, 24, 23, 0, 0, 0,
									time.FixedZone("", 2*3600)),
								From:    []*message.Address{{Name: "", Address: "user@domain.org"}},
								Sender:  []*message.Address{{Name: "", Address: "user@domain.org"}},
								ReplyTo: []*message.Address{{Name: "", Address: "user@domain.org"}},
							},
						},
					},
					{
						Path:  []int{1},
						Order: 1,
						Content: &message.ContentPartData{
							Type:         "text/plain",
							HeaderSize:   80,
							HeaderLines:  4,
							ContentSize:  13,
							ContentLines: 1,
							Envelope: &message.ContentEnvelope{
								Date: time.Date(2012, time.August, 12, 12, 34, 56, 0,
									time.FixedZone("", 4*3600)),
								Subject: "submsg",
								From:    []*message.Address{{Name: "", Address: "sub@domain.org"}},
								Sender:  []*message.Address{{Name: "", Address: "sub@domain.org"}},
								ReplyTo: []*message.Address{{Name: "", Address: "sub@domain.org"}},
							},
						},
					},
				},
			},
			PartBlobs: map[string]string{
				"": `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: message/rfc822

`,
				"1": `From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg

Hello world
`,
			},
		},
		{
			Name: "double rfc822",
			Text: testutils.MessageRFC822Double,
			Data: &message.Msg{
				ReceivedAt: now,
				Meta:       metadata.New(),
				Flags:      []string{"$testFlag"},
				TotalSize:  320,
				Content:    &message.ContentData{},
				Parts: []message.Part{
					{
						Path:  message.EmptyPath(),
						Order: 0,
						Content: &message.ContentPartData{
							Type:        "message/rfc822",
							HeaderSize:  113,
							HeaderLines: 5,
							Envelope: &message.ContentEnvelope{
								Date: time.Date(2007, time.March, 24, 23, 0, 0, 0,
									time.FixedZone("", 2*3600)),
								From:    []*message.Address{{Name: "", Address: "user@domain.org"}},
								Sender:  []*message.Address{{Name: "", Address: "user@domain.org"}},
								ReplyTo: []*message.Address{{Name: "", Address: "user@domain.org"}},
							},
						},
					},
					{
						Path:  []int{1},
						Order: 1,
						Content: &message.ContentPartData{
							Type:        "message/rfc822",
							HeaderSize:  114,
							HeaderLines: 5,
							Envelope: &message.ContentEnvelope{
								Date: time.Date(2007, time.March, 23, 11, 22, 33, 0,
									time.FixedZone("", 2*3600)),
								From:    []*message.Address{{Name: "", Address: "user2@domain.org"}},
								Sender:  []*message.Address{{Name: "", Address: "user2@domain.org"}},
								ReplyTo: []*message.Address{{Name: "", Address: "user2@domain.org"}},
							},
						},
					},
					{
						Path:  []int{1, 1},
						Order: 2,
						Content: &message.ContentPartData{
							Type:         "text/plain",
							HeaderSize:   80,
							HeaderLines:  4,
							ContentSize:  13,
							ContentLines: 1,
							Envelope: &message.ContentEnvelope{
								Date: time.Date(2012, time.August, 12, 12, 34, 56, 0,
									time.FixedZone("", 4*3600)),
								Subject: "submsg",
								From:    []*message.Address{{Name: "", Address: "sub@domain.org"}},
								Sender:  []*message.Address{{Name: "", Address: "sub@domain.org"}},
								ReplyTo: []*message.Address{{Name: "", Address: "sub@domain.org"}},
							},
						},
					},
				},
			},
			PartBlobs: map[string]string{
				"": `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: message/rfc822

`,
				"1": `From: user2@domain.org
Date: Fri, 23 Mar 2007 11:22:33 +0200
Mime-Version: 1.0
Content-Type: message/rfc822

`,
				"1.1": `From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg

Hello world
`,
			},
		},
		{
			Name: "rfc822 in mime in rfc822",
			Text: testutils.MessageMultipartRFC822Digest,
			Data: &message.Msg{
				ReceivedAt: now,
				Meta:       metadata.New(),
				Flags:      []string{"$testFlag"},
				TotalSize:  383,
				Content:    &message.ContentData{},
				Parts: []message.Part{
					{
						Path:  message.EmptyPath(),
						Order: 0,
						Content: &message.ContentPartData{
							Type:        "message/rfc822",
							HeaderSize:  113,
							HeaderLines: 5,
							Envelope: &message.ContentEnvelope{
								Date: time.Date(2007, time.March, 24, 23, 0, 0, 0,
									time.FixedZone("", 2*3600)),
								From:    []*message.Address{{Name: "", Address: "user@domain.org"}},
								Sender:  []*message.Address{{Name: "", Address: "user@domain.org"}},
								ReplyTo: []*message.Address{{Name: "", Address: "user@domain.org"}},
							},
						},
					},
					{
						Path:  []int{1},
						Order: 1,
						Content: &message.ContentPartData{
							Type: "multipart/digest",
							Params: map[string]string{
								"boundary": "foo",
							},
							HeaderSize:     128,
							HeaderLines:    5,
							MultipartSize:  27,
							MultipartLines: 5,
							CloseDelimiter: []byte("\r\n--foo--\r\n"),
							Envelope: &message.ContentEnvelope{
								Date: time.Date(2012, time.August, 12, 12, 34, 56, 0,
									time.FixedZone("", 4*3600)),
								From:    []*message.Address{{Name: "", Address: "sub@domain.org"}},
								Sender:  []*message.Address{{Name: "", Address: "sub@domain.org"}},
								ReplyTo: []*message.Address{{Name: "", Address: "sub@domain.org"}},
								Subject: "submsg",
							},
						},
					},
					{
						Path:  []int{1, 1},
						Order: 2,
						Content: &message.ContentPartData{
							IsMIMEPart:    true,
							Type:          "message/rfc822",
							HeaderSize:    2,
							HeaderLines:   1,
							ContentSize:   46,
							ContentLines:  4,
							OpenDelimiter: []byte("--foo\r\n"),
							Nested: &message.ContentPartData{
								Type:         "text/plain",
								HeaderSize:   37,
								HeaderLines:  3,
								ContentSize:  9,
								ContentLines: 1,
								Envelope: &message.ContentEnvelope{
									Subject: "m1",
									From:    []*message.Address{{Name: "", Address: "m1@example.com"}},
									Sender:  []*message.Address{{Name: "", Address: "m1@example.com"}},
									ReplyTo: []*message.Address{{Name: "", Address: "m1@example.com"}},
								},
							},
						},
					},
					{
						Path:  []int{1, 2},
						Order: 3,
						Content: &message.ContentPartData{
							IsMIMEPart:    true,
							Type:          "message/rfc822",
							HeaderSize:    21,
							HeaderLines:   2,
							ContentSize:   46,
							ContentLines:  4,
							OpenDelimiter: []byte("\r\n--foo\r\n"),
							Nested: &message.ContentPartData{
								Type:         "text/plain",
								HeaderSize:   37,
								HeaderLines:  3,
								ContentSize:  9,
								ContentLines: 1,
								Envelope: &message.ContentEnvelope{
									Subject: "m2",
									From:    []*message.Address{{Name: "", Address: "m2@example.com"}},
									Sender:  []*message.Address{{Name: "", Address: "m2@example.com"}},
									ReplyTo: []*message.Address{{Name: "", Address: "m2@example.com"}},
								},
							},
						},
					},
				},
			},
			PartBlobs: map[string]string{
				"": `From: user@domain.org
Date: Sat, 24 Mar 2007 23:00:00 +0200
Mime-Version: 1.0
Content-Type: message/rfc822

`,
				"1": `From: sub@domain.org
Date: Sun, 12 Aug 2012 12:34:56 +0400
Subject: submsg
Content-Type: multipart/digest; boundary="foo"

`,
				"1.1": `
From: m1@example.com
Subject: m1

m1 body
`,
				"1.2": `X-Mime: m2 header

From: m2@example.com
Subject: m2

m2 body
`,
			},
		},
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			blobs.Clear()

			ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

			crlfText := strings.ReplaceAll(c.Text, "\n", "\r\n")

			msgData, err := uc.CreateMessage(ctx, acct.ID, "INBOX",
				now, []string{"$testFlag"}, int64(len(crlfText)), strings.NewReader(crlfText))
			if err != nil {
				t.Fatal(err)
			}

			gotMsg := msgData.Msg

			var externalBlobs []string
			gotParts := make(map[string]string)
			for _, p := range gotMsg.Parts {
				blob := p.Inline
				if blob == nil {
					r, err := blobs.Open(ctx, p.ExternalBlobID)
					if err != nil {
						t.Fatalf("failed to open part %v blob: %v", p.Path, err)
					}
					blob, err = io.ReadAll(r)
					if err != nil {
						t.Fatalf("failed to read part %v blob: %v", p.Path, err)
					}
					externalBlobs = append(externalBlobs, string(blob))
				}
				gotParts[p.Path.String()] = strings.ReplaceAll(string(blob), "\r\n", "\n")
			}

			// clean volatile data
			gotMsg.Partial = 0
			gotMsg.ID = uuid.UUID{}
			gotMsg.CreatedAt = time.Time{}
			gotMsg.UpdatedAt = time.Time{}
			gotMsg.ModSeq = 0
			gotMsg.CreatedAtModSeq = 0
			gotMsg.Meta = metadata.New()
			for i := range gotMsg.Parts {
				gotMsg.Parts[i].ID = uuid.UUID{}
				gotMsg.Parts[i].ExternalBlobID = ""
				gotMsg.Parts[i].Inline = nil
			}
			sort.Slice(gotMsg.Parts, func(i, j int) bool { return gotMsg.Parts[i].Order < gotMsg.Parts[j].Order })
			c.Data.Content.Envelope = c.Data.Parts[0].Content.Envelope

			if len(c.Data.Parts) == len(gotMsg.Parts) {
				// if parts count match - compare them separately
				// to have more detailed comparison
				for i := range c.Data.Parts {
					require.EqualExportedValues(
						t, c.Data.Parts[i], gotMsg.Parts[i],
						"message part indx %d contents mismatch",
						i,
					)
				}
			}
			require.EqualExportedValues(t, c.Data, gotMsg)
			for partPath, partContents := range gotParts {
				expectedPart := c.PartBlobs[partPath]
				require.Equal(t, expectedPart, partContents, "message part [%v]", partPath)
			}

			totalSize := uint32(0)
			totalLines := int64(0)
			for _, p := range gotMsg.Parts {
				totalSize += p.TotalSize()
				totalLines += p.TotalLines()
			}
			require.Equal(t, len(crlfText), int(totalSize), "total octet size is wrong")
			require.Equal(t, len(crlfText), int(gotMsg.TotalSize), "total octet size in msg is wrong")
			require.Equal(t, strings.Count(crlfText, "\r\n"), int(totalLines), "total line count is wrong")

			require.Equal(t, len(externalBlobs), blobs.Len(), "stored external blobs count != external blobs in message")
		})
	}
}

func TestMessage_CreateMessage_Lossless(t *testing.T) {
	uc, _, acct := initMessageTestUsecase(t)
	now := time.Now().In(time.UTC)

	cases := []struct {
		Name string
		Text string
	}{
		{
			Name: "no ct plain text",
			Text: testutils.MessageNoCT,
		},
		{
			Name: "text plain envelope",
			Text: testutils.MessageEnvelope,
		},
		{
			Name: "text plain malformed envelope",
			Text: testutils.MessageMalformedEnvelope,
		},
		{
			Name: "multipart mixed",
			Text: testutils.MessageMultipart,
		},
		{
			Name: "multipart rfc822",
			Text: testutils.MessageMultipartRFC822NoPrologueEpilogue,
		},
		{
			Name: "multipart rfc822 with framing",
			Text: testutils.MessageMultipartRFC822,
		},
		{
			Name: "rfc822",
			Text: testutils.MessageRFC822,
		},
		{
			Name: "double rfc822",
			Text: testutils.MessageRFC822Double,
		},
		{
			Name: "rfc822 in mime in rfc822",
			Text: testutils.MessageMultipartRFC822Digest,
		},
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

			crlfText := strings.ReplaceAll(c.Text, "\n", "\r\n")

			msgData, err := uc.CreateMessage(ctx, acct.ID, "INBOX",
				now, []string{"$testFlag"}, int64(len(crlfText)), strings.NewReader(crlfText))
			if err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer

			err = uc.WritePart(ctx, msgData.Msg, message.EmptyPath(), &out, WriteOptions{
				Specifier: PartHeader | PartBody,
			})
			require.NoError(t, err)

			require.Equal(t, crlfText, out.String())
		})
	}
}

// TestMessage_ContainerClassification covers the three ways a part's media type
// decides whether it is a container, and what an encoded container does.
func TestMessage_ContainerClassification(t *testing.T) {
	t.Run("parametrised message/rfc822 is traversed as an embedded message", func(t *testing.T) {
		uc, _, acct := initMessageTestUsecase(t)

		raw := "From: a@example.com\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: multipart/mixed; boundary=o\r\n" +
			"\r\n" +
			"--o\r\n" +
			"Content-Type: text/plain\r\n" +
			"\r\n" +
			"first\r\n" +
			"--o\r\n" +
			"Content-Type: message/rfc822; name=\"forwarded\"\r\n" +
			"\r\n" +
			"From: inner@example.com\r\n" +
			"Subject: inner\r\n" +
			"\r\n" +
			"inner body\r\n" +
			"--o--\r\n"

		msg, err := createTestMessageRaw(t, uc, acct, raw)
		require.NoError(t, err)

		parts := partsByPath(msg)
		inner, ok := parts["2"]
		require.True(t, ok, "the parametrised embedded message must be a part of its own")
		require.Equal(t, "message/rfc822", inner.Content.Type)
		require.NotNil(t, inner.Content.Nested,
			"the part must be parsed as an embedded message, not stored as an opaque leaf")
		require.True(t, inner.Content.IsMIMEPart)
		require.Equal(t, "text/plain", inner.Content.Nested.Type,
			"the embedded message's own Content-Type comes from the inner header")

		require.Equal(t, uint32(len(raw)), msg.TotalSize, "the parts must partition the input")
	})

	t.Run("a digest nested in message/rfc822 defaults body parts to embedded messages", func(t *testing.T) {
		uc, _, acct := initMessageTestUsecase(t)

		// RFC 2046 §5.1.5: inside multipart/digest a body part without a
		// Content-Type is message/rfc822, so its blank-separated body is read as
		// an embedded message header plus body, not as a text/plain leaf.
		raw := "From: a@example.com\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: multipart/mixed; boundary=o\r\n" +
			"\r\n" +
			"--o\r\n" +
			"Content-Type: text/plain\r\n" +
			"\r\n" +
			"first\r\n" +
			"--o\r\n" +
			"Content-Type: message/rfc822\r\n" +
			"\r\n" +
			"From: digest@example.com\r\n" +
			"Content-Type: multipart/digest; boundary=d\r\n" +
			"\r\n" +
			"--d\r\n" +
			"\r\n" +
			"From: m1@example.com\r\n" +
			"Subject: m1\r\n" +
			"\r\n" +
			"m1 body\r\n" +
			"--d\r\n" +
			"\r\n" +
			"From: m2@example.com\r\n" +
			"Subject: m2\r\n" +
			"\r\n" +
			"m2 body\r\n" +
			"--d--\r\n" +
			"--o--\r\n"

		msg, err := createTestMessageRaw(t, uc, acct, raw)
		require.NoError(t, err)

		parts := partsByPath(msg)
		// The two digest body parts carry no Content-Type. Assert each is an
		// embedded message by collecting the digest part's children rather than
		// by path literal, which the fixtures already spell out.
		var children []message.Part
		for key, part := range parts {
			if strings.HasPrefix(key, "2.") {
				children = append(children, part)
			}
		}
		require.Len(t, children, 2, "the digest exposes both body parts")
		for _, part := range children {
			require.Equal(t, "message/rfc822", part.Content.Type,
				"a digest body part without Content-Type defaults to message/rfc822")
			require.NotNil(t, part.Content.Nested,
				"the digest body part must be parsed as an embedded message")
			require.Equal(t, "text/plain", part.Content.Nested.Type)
		}

		require.Equal(t, uint32(len(raw)), msg.TotalSize, "the parts must partition the input")
	})

	// encodedContainer builds a message whose root declares a container type
	// with a body that would be its children if it were not encoded.
	encodedContainer := func(contentType string) string {
		return "From: a@example.com\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: " + contentType + "\r\n" +
			"Content-Transfer-Encoding: base64\r\n" +
			"\r\n" +
			"LS1vDQpDb250ZW50LVR5cGU6IHRleHQvcGxhaW4NCg0KaGkNCi0tby0tDQo=\r\n"
	}

	// rawHeaderBlock returns the MIME header block of raw, its terminating
	// blank line included. The fallback re-serializes a recovered header
	// byte-for-byte, so the block is the size it records as header.
	rawHeaderBlock := func(raw string) string {
		i := strings.Index(raw, "\r\n\r\n")
		require.Positive(t, i, "the fixture must have a header block")
		return raw[:i+4]
	}

	t.Run("an encoded multipart falls back to one opaque part", func(t *testing.T) {
		uc, _, acct := initMessageTestUsecase(t)
		raw := encodedContainer("multipart/mixed; boundary=o")

		msg, err := createTestMessageRaw(t, uc, acct, raw)
		require.NoError(t, err, "an encoded container must still be storable")
		require.Len(t, msg.Parts, 1, "the raw fallback stores one opaque part")

		parts := partsByPath(msg)
		part, ok := parts[""]
		require.True(t, ok, "the opaque part sits at the root path")
		require.True(t, part.Content.Raw, "the opaque part is a raw blob")
		require.True(t, part.Content.RawHeader, "the intact header was recovered for metadata")
		headerSize := len(rawHeaderBlock(raw))
		require.Equal(t, uint32(headerSize), part.Content.HeaderSize)
		require.Equal(t, uint32(len(raw))-uint32(headerSize), part.Content.ContentSize,
			"the content size counts the body only, the header stays metadata")
		require.Equal(t, raw, string(part.Inline))

		// Recovery also extracts the envelope, which the root part shares
		// with the message as a whole.
		require.NotNil(t, msg.Content.Envelope, "the recovered header feeds the envelope")
		require.Len(t, msg.Content.Envelope.From, 1)
		require.Equal(t, "a@example.com", msg.Content.Envelope.From[0].Address)
	})

	t.Run("an encoded embedded message falls back to one opaque part", func(t *testing.T) {
		uc, _, acct := initMessageTestUsecase(t)
		raw := encodedContainer("message/rfc822")

		msg, err := createTestMessageRaw(t, uc, acct, raw)
		require.NoError(t, err)
		require.Len(t, msg.Parts, 1, "an encoded embedded message is not traversed either")
		part := msg.Parts[0]
		require.True(t, part.Content.Raw)
		require.True(t, part.Content.RawHeader, "the intact header was recovered for metadata")
		headerSize := len(rawHeaderBlock(raw))
		require.Equal(t, uint32(headerSize), part.Content.HeaderSize)
		require.Equal(t, uint32(len(raw))-uint32(headerSize), part.Content.ContentSize)
	})

	t.Run("a message without a recoverable header falls back to the whole raw", func(t *testing.T) {
		uc, _, acct := initMessageTestUsecase(t)
		// The first header line has no colon, so both the MIME parser and the
		// fallback's header recovery fail and nothing can be salvaged.
		raw := "This line has no colon\r\n" +
			"Content-Type: multipart/mixed; boundary=o\r\n" +
			"Content-Transfer-Encoding: base64\r\n" +
			"\r\n" +
			"LS1vDQpDb250ZW50LVR5cGU6IHRleHQvcGxhaW4NCg0KaGkNCi0tby0tDQo=\r\n"

		msg, err := createTestMessageRaw(t, uc, acct, raw)
		require.NoError(t, err, "an unparseable message must still be storable as raw")
		require.Len(t, msg.Parts, 1)
		part := msg.Parts[0]
		require.True(t, part.Content.Raw, "the whole message is stored as one raw blob")
		require.False(t, part.Content.RawHeader, "no header could be recovered")
		require.Zero(t, part.Content.HeaderSize)
		require.Equal(t, uint32(len(raw)), part.Content.ContentSize,
			"without header recovery the content is the whole message")
		require.Equal(t, raw, string(part.Inline))
		require.Nil(t, msg.Content.Envelope, "no recovered header means no envelope")
	})

	t.Run("the raw fallback can be disabled", func(t *testing.T) {
		uc, _, acct := initMessageTestUsecaseWithConfig(t, Config{DisableRawStore: true})
		raw := encodedContainer("multipart/mixed; boundary=o")

		_, err := createTestMessageRaw(t, uc, acct, raw)
		require.Error(t, err, "with the fallback off a non-conformant container is rejected")
		require.Contains(t, err.Error(), "base64",
			"the error must name the encoding that made the container unreadable")
	})

	t.Run("an unencoded container is traversed normally", func(t *testing.T) {
		uc, _, acct := initMessageTestUsecase(t)

		// Each permitted encoding must leave the container walkable, and a leaf
		// may keep an encoding the container types may not.
		for _, enc := range []string{"", "7bit", "8bit", "binary"} {
			name := enc
			if name == "" {
				name = "unset"
			}
			t.Run(name, func(t *testing.T) {
				header := "From: a@example.com\r\n" +
					"MIME-Version: 1.0\r\n" +
					"Content-Type: multipart/mixed; boundary=o\r\n"
				if enc != "" {
					header += "Content-Transfer-Encoding: " + enc + "\r\n"
				}
				raw := header +
					"\r\n" +
					"--o\r\n" +
					"Content-Type: application/octet-stream\r\n" +
					"Content-Transfer-Encoding: base64\r\n" +
					"\r\n" +
					"aGVsbG8=\r\n" +
					"--o--\r\n"

				msg, err := createTestMessageRaw(t, uc, acct, raw)
				require.NoError(t, err)
				require.Len(t, msg.Parts, 2, "the container and its child are stored")
				require.Equal(t, "application/octet-stream", partsByPath(msg)["1"].Content.Type,
					"a leaf may be base64; only containers are rejected")
			})
		}
	})
}
