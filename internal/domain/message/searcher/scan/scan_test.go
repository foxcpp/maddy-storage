package scan_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
	metaonlypostgres "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/postgres"
	metaonlysqlite "github.com/foxcpp/maddy-storage/internal/domain/message/searcher/metaonly/sqlite"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher/scan"
	"github.com/foxcpp/maddy-storage/internal/domain/metadata"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

var base = time.Date(2024, 3, 10, 12, 0, 0, 0, time.UTC)

// lorem is a highly compressible filler. The search terms are kept outside it so
// that the zstd frame of a compressed part contains neither the needle nor any
// newline: zstd emits tiny inputs as raw literals, so a short body would leave
// the needle verbatim inside the frame and a searcher that scans frame bytes
// would still match, making the test vacuous.
const lorem = "Lorem ipsum dolor sit amet, consectetur adipiscing elit. Sed do eiusmod tempor incididunt ut labore et dolore magna aliqua. Ut enim ad minim veniam, quis nostrud exercitation ullamco laboris nisi ut aliquip ex ea commodo consequat. Duis aute irure dolor in reprehenderit in voluptate velit esse cillum dolore eu fugiat nulla pariatur. Excepteur sint occaecat cupidatat non proident, sunt in culpa qui officia deserunt mollit anim id est laborum. "

// scanFixture wires the scan searcher over a real repository. The metaonly
// searcher is the pre-filter: without a folder entry the metadata query finds
// nothing and matchMessage never runs, so every fixture message gets an entry.
//
// There is no use case here: parts are written straight into the repository,
// which is what lets a test choose the stored bytes independently of Info.
type scanFixture struct {
	t     *testing.T
	ctx   context.Context
	rc    repos.Container
	meta  searcher.Searcher
	codec *compress.Codec
	blobs *storememory.Store
	s     *scan.Searcher
	acct  *account.Account
	uid   uuid.UUID // the INBOX folder id
}

func newScanFixture(t *testing.T, opts ...func(*scan.Cfg)) *scanFixture {
	t.Helper()

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	db, rc := testrepos.New(t)

	codec, err := compress.New(compress.Config{Algorithm: compress.AlgorithmZstd})
	require.NoError(t, err)

	var meta searcher.Searcher
	if testrepos.DBImplementation() == "postgres" {
		meta = metaonlypostgres.New(db, metaonlypostgres.Cfg{MaxResults: 1000})
	} else {
		meta = metaonlysqlite.New(db, metaonlysqlite.Cfg{MaxResults: 1000})
	}

	f := &scanFixture{
		t:     t,
		ctx:   ctx,
		rc:    rc,
		meta:  meta,
		codec: codec,
		blobs: storememory.New(),
	}

	cfg := scan.Cfg{BatchSize: 1000}
	for _, opt := range opts {
		opt(&cfg)
	}
	f.s = scan.New(cfg, meta, rc.Message(), f.blobs, codec)

	f.acct, err = account.NewAccount("test")
	require.NoError(t, err)
	require.NoError(t, f.rc.Account().Create(f.ctx, f.acct))

	inbox, err := folder.NewFolder(nil, f.acct.ID, "inbox", folder.RoleNone)
	require.NoError(t, err)
	require.NoError(t, f.rc.Folder().Create(f.ctx, inbox))
	f.uid = inbox.ID

	return f
}

// compressBody encodes plain with the fixture codec, producing the bytes a
// compressed part stores.
func (f *scanFixture) compressBody(plain string) []byte {
	f.t.Helper()

	var buf bytes.Buffer
	cw, err := f.codec.Write(&buf)
	require.NoError(f.t, err)
	_, err = cw.Write([]byte(plain))
	require.NoError(f.t, err)
	require.NoError(f.t, cw.Close())

	return buf.Bytes()
}

// addMsg stores one message with a single root text/plain part, giving it a
// folder entry so the metadata pre-filter can find it.
func (f *scanFixture) addMsg(uid uint32, stored []byte, info compress.Info, contentSize uint32) uuid.UUID {
	f.t.Helper()

	return f.addMsgPart(uid, message.Part{
		Inline:      stored,
		Compression: info,
	}, contentSize)
}

// addMsgExternal stores one message whose root part lives in the blob store
// rather than inline, as every part over the inline size threshold does. The
// compressed frame is written through the store's Create/Close so it is only
// readable once published, matching the real write path. It returns the message
// id and the blob name the part refers to.
func (f *scanFixture) addMsgExternal(uid uint32, frame []byte, info compress.Info, contentSize uint32) (uuid.UUID, string) {
	f.t.Helper()

	blobID := fmt.Sprintf("test-blob-%d", uid)
	w, err := f.blobs.Create(f.ctx, blobID)
	require.NoError(f.t, err)
	_, err = w.Write(frame)
	require.NoError(f.t, err)
	require.NoError(f.t, w.Close())

	msgID := f.addMsgPart(uid, message.Part{
		ExternalBlobID: blobID,
		Compression:    info,
	}, contentSize)

	return msgID, blobID
}

// addMsgPart stores a message with the given root part, filling the fields the
// searcher needs and giving it a folder entry.
func (f *scanFixture) addMsgPart(uid uint32, root message.Part, contentSize uint32) uuid.UUID {
	f.t.Helper()

	root.ID = uuid.NewV7()
	root.Order = 0
	root.Path = message.EmptyPath()
	root.Content = &message.ContentPartData{Type: "text/plain", ContentSize: contentSize}

	msg := &message.Msg{
		ID:              uuid.NewV7(),
		ReceivedAt:      base,
		CreatedAtModSeq: 1,
		ModSeq:          1,
		CreatedAt:       base,
		UpdatedAt:       base,
		Meta:            metadata.Md{},
		TotalSize:       contentSize,
		Content:         &message.ContentData{Envelope: &message.ContentEnvelope{Date: base}},
		Parts:           []message.Part{root},
	}

	require.NoError(f.t, f.rc.Message().Create(f.ctx, *msg))
	require.NoError(f.t, f.rc.Folder().CreateEntry(f.ctx, folder.NewEntry(f.uid, msg.ID, uid, 1, base)))

	return msg.ID
}

// addCompressed stores plain compressed with zstd and records the matching Info.
func (f *scanFixture) addCompressed(uid uint32, plain string) uuid.UUID {
	f.t.Helper()

	return f.addMsg(uid, f.compressBody(plain), compress.Info{Algorithm: compress.AlgorithmZstd}, uint32(len(plain)))
}

// addPlain stores plain verbatim, as a message written with compression off.
func (f *scanFixture) addPlain(uid uint32, plain string) uuid.UUID {
	f.t.Helper()

	return f.addMsg(uid, []byte(plain), compress.Info{}, uint32(len(plain)))
}

func (f *scanFixture) searchUIDs(s *scan.Searcher, cond *searcher.Cond) []uint32 {
	f.t.Helper()

	res, err := s.Search(f.ctx, f.acct.ID, cond, searcher.Opts{ReturnAll: true})
	require.NoError(f.t, err)

	uids := make([]uint32, len(res.All))
	for i, m := range res.All {
		uids[i] = m.UID
	}
	return uids
}

// TestScanSearcherMatchesCompressedBody is the reason for the task: the body
// matcher must see the plaintext inside a compressed part, not its zstd frame.
// The negative assertion keeps a searcher that returns every message from
// passing.
func TestScanSearcherMatchesCompressedBody(t *testing.T) {
	f := newScanFixture(t)

	// A short body would leave the needle verbatim inside the zstd frame; the
	// filler forces the matcher to actually decode.
	body := "Subject: hi\r\n\r\n" + lorem + "needle is here.\r\n"
	frame := f.compressBody(body)
	require.NotContains(t, frame, []byte("needle"),
		"the needle must not sit verbatim in the zstd frame, or a match would not prove the body was decoded")
	f.addMsg(1, frame, compress.Info{Algorithm: compress.AlgorithmZstd}, uint32(len(body)))
	f.addPlain(2, "Subject: other\r\n\r\nhaystackonly text lives here\r\n")
	f.addPlain(3, "Subject: plain\r\n\r\nneedle also in an uncompressed part\r\n")

	require.Equal(t, []uint32{1, 3}, f.searchUIDs(f.s, &searcher.Cond{
		FolderIDs:  []uuid.UUID{f.uid},
		InBodyOnly: []string{"needle"},
	}), "compressed and uncompressed bodies must both match")

	require.Equal(t, []uint32{2}, f.searchUIDs(f.s, &searcher.Cond{
		FolderIDs:  []uuid.UUID{f.uid},
		InBodyOnly: []string{"haystackonly"},
	}), "a term only in another message's plaintext must not match the compressed one")
}

// TestScanSearcherMatchesCompressedHeader covers the root part header, which
// matchHeader reads through the same open callback.
func TestScanSearcherMatchesCompressedHeader(t *testing.T) {
	f := newScanFixture(t)

	body := "Subject: needlesubject\r\n\r\n" + lorem + "\r\n"
	frame := f.compressBody(body)
	require.NotContains(t, frame, []byte("needlesubject"),
		"the header value must not sit verbatim in the zstd frame, or a match would not prove the header was decoded")
	f.addMsg(1, frame, compress.Info{Algorithm: compress.AlgorithmZstd}, uint32(len(body)))
	f.addPlain(2, "Subject: other subject\r\n\r\nbody text\r\n")

	require.Equal(t, []uint32{1}, f.searchUIDs(f.s, &searcher.Cond{
		FolderIDs: []uuid.UUID{f.uid},
		Header:    []searcher.HeaderField{{Key: "Subject", Value: "needlesubject"}},
	}))

	require.Equal(t, []uint32{2}, f.searchUIDs(f.s, &searcher.Cond{
		FolderIDs: []uuid.UUID{f.uid},
		Header:    []searcher.HeaderField{{Key: "Subject", Value: "other subject"}},
	}), "a header term present only in the other message must not match")
}

// txPassthrough delegates Search to the real meta searcher but answers Tx
// without opening a database transaction. A read transaction holds the single
// SQLite connection the in-memory fixture runs on, and the body matcher then
// fetches messages through a second connection, deadlocking regardless of the
// codec; that is a pre-existing property of running a message fetch inside a
// search transaction. The searcher's own Tx still runs, which is what this test
// needs: it proves the Searcher Tx reconstructs keeps decoding.
type txPassthrough struct {
	searcher.Searcher
}

func (t txPassthrough) Tx(ctx context.Context, fn func(context.Context, searcher.Searcher) error) error {
	return fn(ctx, t.Searcher)
}

// TestScanSearcherTxCarriesCodec pins that a transaction-scoped searcher still
// decompresses: Tx reconstructs the Searcher, and losing the codec there would
// silently stop body matching inside search transactions while plain fetches
// kept working.
func TestScanSearcherTxCarriesCodec(t *testing.T) {
	f := newScanFixture(t)
	s := scan.New(scan.Cfg{BatchSize: 100}, txPassthrough{Searcher: f.meta}, f.rc.Message(), storememory.New(), f.codec)

	f.addCompressed(1, "Subject: hi\r\n\r\n"+lorem+"needle is here.\r\n")

	err := s.Tx(f.ctx, func(ctx context.Context, txSearcher searcher.Searcher) error {
		res, err := txSearcher.Search(ctx, f.acct.ID, &searcher.Cond{
			FolderIDs:  []uuid.UUID{f.uid},
			InBodyOnly: []string{"needle"},
		}, searcher.Opts{ReturnAll: true})
		require.NoError(t, err)
		require.Len(t, res.All, 1)
		require.Equal(t, uint32(1), res.All[0].UID)
		return nil
	})
	require.NoError(t, err)
}

// externalBody is a plaintext body comfortably above the 8 KiB inline
// threshold, so the part is external exactly as a real attachment or large body
// is. The filler is far past the point where zstd falls back to raw literals,
// so the stored frame is genuinely opaque.
func externalBody(needle string) string {
	return "Subject: large\r\n\r\n" + strings.Repeat(lorem, 60) + needle + "\r\n"
}

// TestScanSearcherMatchesCompressedExternalBlob covers the branch every part
// over InlineMaxPartSize takes: the body is a compressed external blob rather
// than inline bytes. The inline tests never reach it, and it is the common case
// for real bodies and attachments.
func TestScanSearcherMatchesCompressedExternalBlob(t *testing.T) {
	f := newScanFixture(t)

	plain := externalBody("needle lives in a large compressed body.\r\n")

	frame := f.compressBody(plain)
	require.NotContains(t, frame, []byte("needle"),
		"the needle must not sit verbatim in the zstd frame, or a match would not prove the blob was decoded")
	msgID, blobID := f.addMsgExternal(1, frame, compress.Info{Algorithm: compress.AlgorithmZstd}, uint32(len(plain)))

	f.addPlain(2, "Subject: other\r\n\r\nhaystackonly text lives here\r\n")

	// The stored part must really be external, or the test would silently fall
	// back to the inline path it is meant to complement.
	msg, err := f.rc.Message().GetByID(f.ctx, message.PartialMsgFull, msgID)
	require.NoError(t, err)
	require.Empty(t, msg.Parts[0].Inline)
	require.Equal(t, blobID, msg.Parts[0].ExternalBlobID)
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, msg.Parts[0].Compression)

	require.Equal(t, []uint32{1}, f.searchUIDs(f.s, &searcher.Cond{
		FolderIDs:  []uuid.UUID{f.uid},
		InBodyOnly: []string{"needle"},
	}), "external compressed bodies must match through the blob reader")

	require.Equal(t, []uint32{2}, f.searchUIDs(f.s, &searcher.Cond{
		FolderIDs:  []uuid.UUID{f.uid},
		InBodyOnly: []string{"haystackonly"},
	}), "a term only in another message's plaintext must not match the external one")
}

// trackedReader records Close calls on a blob reader returned by Open.
type trackedReader struct {
	io.ReadCloser

	mu     sync.Mutex
	closed int
}

func (r *trackedReader) Close() error {
	r.mu.Lock()
	r.closed++
	r.mu.Unlock()

	return r.ReadCloser.Close()
}

func (r *trackedReader) closeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.closed
}

// trackingStore wraps a Store and remembers every reader handed out by Open, so
// the searcher's obligation to close the blob reader is observable through the
// public Search path. storememory.Open returns an io.NopCloser, so nothing is
// released by Close there; a real store backs it with a descriptor, and the
// regression this guards against leaks exactly that.
type trackingStore struct {
	blob.Store

	mu     sync.Mutex
	opened []*trackedReader
}

func (s *trackingStore) Open(ctx context.Context, path string) (io.ReadCloser, error) {
	r, err := s.Store.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	tr := &trackedReader{ReadCloser: r}

	s.mu.Lock()
	s.opened = append(s.opened, tr)
	s.mu.Unlock()

	return tr, nil
}

func (s *trackingStore) readers() []*trackedReader {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.opened)
}

// TestScanSearcherClosesExternalBlob pins the close path for external blobs: a
// search that reads one must close the reader it opened. Dropping blobR.Close()
// from the success closer leaks one descriptor per searched message on the
// production-hot path, and every other assertion in this file still passes.
func TestScanSearcherClosesExternalBlob(t *testing.T) {
	f := newScanFixture(t)

	plain := externalBody("needle in an external blob.\r\n")
	f.addMsgExternal(1, f.compressBody(plain), compress.Info{Algorithm: compress.AlgorithmZstd}, uint32(len(plain)))
	store := &trackingStore{Store: f.blobs}
	s := scan.New(scan.Cfg{BatchSize: 100}, f.meta, f.rc.Message(), store, f.codec)

	uids := f.searchUIDs(s, &searcher.Cond{
		FolderIDs:  []uuid.UUID{f.uid},
		InBodyOnly: []string{"needle"},
	})
	require.Equal(t, []uint32{1}, uids, "the external body must match, or the close assertions below prove nothing")

	opened := store.readers()
	require.NotEmpty(t, opened, "the searcher must open the external blob to decode it")
	for i, r := range opened {
		require.Equal(t, 1, r.closeCount(), "open #%d of the external blob was not closed exactly once", i)
	}
}

func TestScanSearcherLimitsReads(t *testing.T) {
	f := newScanFixture(t, func(cfg *scan.Cfg) {
		cfg.MaxMessagesRead = 2
	})
	f.addPlain(1, "Subject: other\r\n\r\nhaystackonly text lives here\r\n")
	f.addPlain(2, "Subject: plain\r\n\r\nneedle also in an uncompressed part\r\n")
	f.addPlain(3, "Subject: plain\r\n\r\nneedle also in an uncompressed part\r\n")

	result := f.searchUIDs(f.s, &searcher.Cond{
		InBodyOnly: []string{"needle"},
	})
	require.Len(t, result, 1) // will read 1 and 2, but not 3, only 2 matches
}
