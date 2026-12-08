package imap2

// End-to-end proof that part compression is transparent to IMAP clients: the
// octets a FETCH serves and the size RFC822.SIZE reports are the plaintext, no
// matter how the part is stored, and SEARCH still matches text inside
// compressed parts.
//
// The compression cases are gated on -test.compress so the default suite keeps
// exercising the uncompressed path; they re-run under zstd and lzw. The
// dictionary case is not gated: it supplies its own configuration through
// utils.Compress and must hold under every cell of the matrix.

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

// compressionAttachmentLine is the repeating unit of the FETCH fixture's
// attachment: text, so it compresses well and a broken decode is unmistakable.
const compressionAttachmentLine = "attachment payload line for compression test\r\n"

// compressionFetchFixture builds a multipart message with a one-line text part
// and an attachment of at least 64 KiB. The attachment is above
// InlineMaxPartSize, so it is stored externally (the part of the storage path
// compression actually changes), and 8bit rather than binary, so BODY[2] serves
// the stored octets instead of a base64 re-encoding.
func compressionFetchFixture() (raw, textPart, attachment string) {
	textPart = "hello compression"

	attachment = strings.Repeat(compressionAttachmentLine, (64<<10)/len(compressionAttachmentLine))

	raw = "From: a@example.com\r\n" +
		"To: b@example.com\r\n" +
		"Subject: compressed probe\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=comp\r\n" +
		"\r\n" +
		"--comp\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		textPart + "\r\n" +
		"--comp\r\n" +
		"Content-Type: application/octet-stream\r\n" +
		"Content-Disposition: attachment; filename=\"a.bin\"\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n" +
		"\r\n" +
		attachment + "\r\n" +
		"--comp--\r\n"

	return raw, textPart, attachment
}

// TestAppendFetchWithCompression appends a multipart message whose attachment is
// stored compressed, then requires BODY[], BODY[1], BODY[2] and RFC822.SIZE to
// describe the plaintext. It also inspects the stored parts, so a run under
// -test.compress cannot pass by silently storing everything verbatim.
//
// It is gated on the flag because run uncompressed it duplicates the pre-existing
// fetch coverage and would not exercise the decode path this task adds.
func TestAppendFetchWithCompression(t *testing.T) {
	if !utils.CompressForcedByFlag() {
		t.Skip("compression is off; run with -test.compress=zstd or lzw to exercise the decode path")
	}

	ctx := t.Context()
	raw, textPart, attachment := compressionFetchFixture()

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	cl := s.Client(utils.NewUnilateralRecorder())
	defer cl.Close()
	require.NoError(t, cl.Login(username, password).Wait())

	appended := appendMsg(t, cl, folder.FolderINBOX, raw)

	_, err := cl.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)

	whole := &imap.FetchItemBodySection{Peek: true}
	textSect := &imap.FetchItemBodySection{Part: []int{1}, Peek: true}
	attachSect := &imap.FetchItemBodySection{Part: []int{2}, Peek: true}

	bufs, err := cl.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{
		RFC822Size: true,
		BodySection: []*imap.FetchItemBodySection{
			whole, textSect, attachSect,
		},
	}).Collect()
	require.NoError(t, err)
	require.Len(t, bufs, 1)

	// RFC 3501: RFC822.SIZE is the size of the message in its canonical form, not
	// of the stored (possibly compressed) representation.
	require.Equal(t, int64(len(raw)), bufs[0].RFC822Size,
		"RFC822.SIZE must report the plaintext size")

	require.Equal(t, raw, string(bufs[0].FindBodySection(whole)), "BODY[] must reproduce the appended message")
	require.Equal(t, textPart, string(bufs[0].FindBodySection(textSect)), "BODY[1] must reproduce the text part")
	require.Equal(t, attachment, string(bufs[0].FindBodySection(attachSect)), "BODY[2] must reproduce the attachment")

	// The fetch above would also pass if the parts were stored verbatim, because
	// a verbatim store decodes to itself. Read the parts back from the database
	// and require the attachment to actually be encoded and smaller on disk.
	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)
	inbox, err := s.Folders.GetByRole(ctx, acct.ID, folder.RoleInbox, folder.FolderINBOX)
	require.NoError(t, err)

	msgs, err := s.Message.Fetch(ctx, acct.ID, inbox.ID,
		folder.Range{Values: []uint32{uint32(appended.UID)}}, 0, false, message.PartialMsgFull)
	require.NoError(t, err)
	require.Len(t, msgs, 1)

	for _, p := range msgs[0].Msg.Parts {
		require.NotEqual(t, compress.AlgorithmNone, p.Compression.Algorithm,
			"part %v was stored without compression; -test.compress did not reach the write path", p.Path)
	}

	attPart := msgs[0].Msg.FindPart(message.Path{2})
	require.NotNil(t, attPart, "the attachment part must exist")
	require.NotEmpty(t, attPart.ExternalBlobID, "a 64 KiB attachment must be stored externally")

	stored := readExternalBlob(t, ctx, s, attPart.ExternalBlobID)
	require.Less(t, len(stored), len(attachment),
		"the stored attachment must be smaller than its plaintext, proving it was compressed")
	require.NotEqual(t, attachment, string(stored),
		"the stored attachment must be an encoded frame, not the plaintext")
}

// TestSearchWithCompression proves SEARCH reaches text inside compressed parts
// end to end. Both a BODY and a HEADER condition are checked, and a term that
// appears in neither message must return nothing, so a searcher that matches
// everything cannot pass.
func TestSearchWithCompression(t *testing.T) {
	if !utils.CompressForcedByFlag() {
		t.Skip("compression is off; run with -test.compress=zstd or lzw to exercise the decode path")
	}

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, password := s.Account()

	cl := s.Client(utils.NewUnilateralRecorder())
	defer cl.Close()
	require.NoError(t, cl.Login(username, password).Wait())

	appendMsg(t, cl, folder.FolderINBOX,
		utils.CRLF("X-Marker: unique-subject\n\nfirst body containing the needle word\n"))
	appendMsg(t, cl, folder.FolderINBOX,
		utils.CRLF("Subject: other\n\nsecond body without it\n"))

	_, err := cl.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)

	t.Run("body", func(t *testing.T) {
		data, err := cl.Search(&imap.SearchCriteria{Body: []string{"needle"}}, nil).Wait()
		require.NoError(t, err)
		require.Equal(t, []uint32{1}, data.AllSeqNums())
	})
	t.Run("header", func(t *testing.T) {
		data, err := cl.Search(&imap.SearchCriteria{
			Header: []imap.SearchCriteriaHeaderField{{Key: "X-Marker", Value: "unique-subject"}},
		}, nil).Wait()
		require.NoError(t, err)
		require.Equal(t, []uint32{1}, data.AllSeqNums())
	})
	t.Run("absent term", func(t *testing.T) {
		data, err := cl.Search(&imap.SearchCriteria{Body: []string{"term-present-nowhere"}}, nil).Wait()
		require.NoError(t, err)
		require.Empty(t, data.AllSeqNums(), "a searcher that matches everything must fail here")
	})
}

// TestSearchWithZstdDictionary is the only test that pins the *searcher's own*
// codec configuration. Codec.Read dispatches on each part's stored Info and every
// codec builds decoders for every algorithm, so a searcher handed a zero-config
// codec still decodes plain zstd frames. Only a dictionary mismatch breaks it:
// the decoder cannot obtain the dictionary the frame references. The case
// therefore runs under every cell of the matrix, including -test.compress=none,
// because utils.Compress supplies the dictionary regardless of the flag.
//
// It also gives utils.Compress its first caller, pinning the "flag sets the
// baseline, an explicit option still wins" ordering in TestServer.
func TestSearchWithZstdDictionary(t *testing.T) {
	dict := buildZstdDictionary(t)

	s := utils.TestServer(t, utils.Compress(compress.Config{
		Algorithm: compress.AlgorithmZstd,
		ZstdDicts: [][]byte{dict},
	}))
	s.Run()
	defer s.Close()

	username, password := s.Account()

	cl := s.Client(utils.NewUnilateralRecorder())
	defer cl.Close()
	require.NoError(t, cl.Login(username, password).Wait())

	const marker = "needle-in-dictionary-body"
	appendMsg(t, cl, folder.FolderINBOX, utils.CRLF("Subject: dict probe\n\nthe "+marker+" is here\n"))
	appendMsg(t, cl, folder.FolderINBOX, utils.CRLF("Subject: other\n\nunrelated body\n"))

	_, err := cl.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)

	data, err := cl.Search(&imap.SearchCriteria{Body: []string{marker}}, nil).Wait()
	require.NoError(t, err)
	require.Equal(t, []uint32{1}, data.AllSeqNums(),
		"SEARCH must decode the dictionary-compressed body; a searcher built with the wrong codec cannot")

	data, err = cl.Search(&imap.SearchCriteria{Body: []string{"term-present-nowhere"}}, nil).Wait()
	require.NoError(t, err)
	require.Empty(t, data.AllSeqNums(), "a searcher that matches everything must fail here")
}

// buildZstdDictionary trains a dictionary with zstd.BuildDict directly. The
// compress package's buildTestDict lives in package compress_test and cannot be
// imported here. The corpus must be real mail-like text: BuildDict fails with
// "0 literals found" if there is nothing to train on, so the four-line snippet
// with a single synthetic line is not enough.
func buildZstdDictionary(t *testing.T) []byte {
	t.Helper()

	words := []string{
		"meeting", "report", "invoice", "attachment", "deadline", "project",
		"customer", "shipment", "payment", "reminder", "schedule", "review",
		"budget", "quarter", "department", "proposal", "estimate", "contract",
		"supplier", "delivery", "warehouse", "inventory", "order",
	}

	contents := make([][]byte, 128)
	for i := range contents {
		var b strings.Builder
		fmt.Fprintf(&b, "From: corpus%d@example.com\r\nTo: team%d@example.com\r\nSubject: ", i, i%17)
		for j := 0; j < 8; j++ {
			fmt.Fprintf(&b, "%s ", words[(i*7+j*3)%len(words)])
		}
		b.WriteString("\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n")
		for j := 0; j < 40; j++ {
			fmt.Fprintf(&b, "%s ", words[(i*11+j)%len(words)])
		}
		b.WriteString("\r\n")
		contents[i] = []byte(b.String())
	}

	hist := make([]byte, 0, 4096)
	for _, c := range contents {
		hist = append(hist, c...)
	}
	if len(hist) > 4096 {
		hist = hist[len(hist)-4096:]
	}

	dict, err := zstd.BuildDict(zstd.BuildDictOptions{ID: 1, Contents: contents, History: hist})
	require.NoError(t, err)
	require.NotEmpty(t, dict)

	return dict
}

// readExternalBlob reads the stored bytes of an external part blob.
func readExternalBlob(t *testing.T, ctx context.Context, s *utils.Server, id string) []byte {
	t.Helper()

	r, err := s.BlobStore.Open(ctx, id)
	require.NoError(t, err)
	defer r.Close()

	b, err := io.ReadAll(r)
	require.NoError(t, err)

	return b
}
