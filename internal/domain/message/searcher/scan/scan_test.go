package scan_test

import (
	"bytes"
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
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
	s     *scan.Searcher
	acct  *account.Account
	uid   uuid.UUID // the INBOX folder id
}

func newScanFixture(t *testing.T) *scanFixture {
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
		s:     scan.New(scan.Cfg{BatchSize: 100}, meta, rc.Message(), storememory.New(), codec),
	}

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
		Parts: []message.Part{{
			ID:      uuid.NewV7(),
			Order:   0,
			Path:    message.EmptyPath(),
			Inline:  stored,
			Info:    info,
			Content: &message.ContentPartData{Type: "text/plain", ContentSize: contentSize},
		}},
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
	f.addCompressed(1, "Subject: hi\r\n\r\n"+lorem+"needle is here.\r\n")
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

	f.addCompressed(1, "Subject: needlesubject\r\n\r\n"+lorem+"\r\n")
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
