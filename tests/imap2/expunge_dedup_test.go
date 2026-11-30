package imap2

// Pins the grace period the IMAP layer hands to ReclaimOrphanBlobs. The sweep
// itself is unit-tested in the message use case, but nothing else exercises the
// EXPUNGE handler's argument: passing 0 there keeps the whole suite green while
// reclaiming every fresh tombstone on the next EXPUNGE, which would delete a
// blob another concurrent write is in the middle of adopting.

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
	"github.com/stretchr/testify/require"
)

// dedupBlobPrefix mirrors dedup's unexported name prefix. Names outside it are
// generated and private to one part.
const dedupBlobPrefix = "dedup/"

// Expunging a message must not reclaim a tombstone that is still inside the
// grace period. The tombstone is fresh (created by the write just below), so
// with the intended time.Hour it is ineligible; with 0 the sweep claims it and
// the file disappears.
func TestExpungeKeepsFreshDedupTombstone(t *testing.T) {
	ctx := t.Context()

	s := utils.TestServer(t, utils.Dedup(true))
	s.Run()
	defer s.Close()

	username, password := s.Account()

	recorder := utils.NewUnilateralRecorder()
	cl := s.Client(recorder)
	require.NoError(t, cl.Login(username, password).Wait())

	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)

	// A failed write publishes the attachment and then dies on the deeply
	// nested sibling, leaving one deduplicated blob behind as a tombstone.
	raw := dedupTombstoneRaw(strings.Repeat("a", 20000))
	_, err = s.Message.CreateMessage(ctx, acct.ID, folder.FolderINBOX, time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.Error(t, err, "the deeply nested sibling must fail the store")

	tombstoned := dedupBlobNames(s.BlobStore)
	require.Len(t, tombstoned, 1, "the published attachment must be left behind")
	tombstonedID := tombstoned[0]

	// The sweep is triggered by EXPUNGE, not by the tombstone's origin, so an
	// ordinary message is enough to drive it.
	msg := utils.CRLF(concTestMsg)
	aCmd := cl.Append(folder.FolderINBOX, int64(len(msg)), &imap.AppendOptions{})
	_, err = io.WriteString(aCmd, msg)
	require.NoError(t, err)
	require.NoError(t, aCmd.Close())
	_, err = aCmd.Wait()
	require.NoError(t, err)

	selectData, err := cl.Select(folder.FolderINBOX, &imap.SelectOptions{}).Wait()
	require.NoError(t, err)
	require.Equal(t, uint32(1), selectData.NumMessages)

	seqSet := imap.SeqSet{imap.SeqRange{Start: 1, Stop: 0}}
	_, err = cl.Store(seqSet, &imap.StoreFlags{
		Flags: []imap.Flag{imap.FlagDeleted},
		Op:    imap.StoreFlagsAdd,
	}, nil).Collect()
	require.NoError(t, err)

	expunges, err := cl.Expunge().Collect()
	require.NoError(t, err)
	require.Equal(t, []uint32{1}, expunges, "the appended message must be expunged")

	// The tombstone was created moments ago, so the grace period must protect
	// it. A zero grace period reclaims it instead.
	require.Contains(t, dedupBlobNames(s.BlobStore), tombstonedID,
		"a fresh tombstone must survive the EXPUNGE sweep")
}

// The harness default must stay deduplication-off: everything here builds its
// servers with TestServer(t), so an accidental non-zero default would silently
// move the whole IMAP suite onto hash-named blobs.
func TestTestServerDeduplicatesNothingByDefault(t *testing.T) {
	ctx := t.Context()

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, _ := s.Account()
	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)

	raw := dedupAttachmentRaw(strings.Repeat("a", 20000))
	_, err = s.Message.CreateMessage(ctx, acct.ID, folder.FolderINBOX, time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)

	require.NotEmpty(t, s.BlobStore.Blobs, "the attachment must be stored externally")
	require.Empty(t, dedupBlobNames(s.BlobStore),
		"deduplication must be off unless a test opts in")
}

// dedupAttachmentRaw builds a multipart message with one 20 KiB attachment,
// which is above the deduplication size threshold and explicitly listed as an
// attachment, so it would be deduplicated if the feature were enabled.
func dedupAttachmentRaw(body string) string {
	return "From: a@example.com\r\n" +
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
		"Content-Disposition: attachment; filename=\"a.txt\"\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n" +
		body + "\r\n" +
		"--xyz--\r\n"
}

// dedupTombstoneRaw builds a message whose first sibling is a large attachment
// and whose second sibling nests past MaxPartNesting, so storing it fails after
// the attachment was published.
func dedupTombstoneRaw(body string) string {
	return "From: a@example.com\r\n" +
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
		"Content-Disposition: attachment; filename=\"a.txt\"\r\n" +
		"Content-Transfer-Encoding: binary\r\n" +
		"\r\n" +
		body + "\r\n" +
		"--xyz\r\n" +
		"Content-Type: multipart/mixed; boundary=lvl0\r\n" +
		"\r\n" +
		deepPartContent(11) +
		"--xyz--\r\n"
}

// deepPartContent nests depth levels of multipart/mixed around a text/plain
// leaf, which is more than MaxPartNesting and makes the store fail while
// walking it.
func deepPartContent(depth int) string {
	var b strings.Builder
	for i := 1; i < depth; i++ {
		fmt.Fprintf(&b, "--lvl%d\r\nContent-Type: multipart/mixed; boundary=lvl%d\r\n\r\n", i-1, i)
	}
	fmt.Fprintf(&b, "--lvl%d\r\nContent-Type: text/plain\r\n\r\ndeep\r\n", depth-1)
	for i := depth - 1; i >= 0; i-- {
		fmt.Fprintf(&b, "--lvl%d--\r\n", i)
	}
	return b.String()
}

// dedupBlobNames returns the sorted names of the objects under the dedup prefix.
func dedupBlobNames(store *storememory.Store) []string {
	names := make([]string, 0, len(store.Blobs))
	for name := range store.Blobs {
		if strings.HasPrefix(name, dedupBlobPrefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}
