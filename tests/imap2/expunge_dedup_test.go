package imap2

// Pins the grace period the IMAP layer hands to ReclaimOrphanBlobs, in both
// directions: the EXPUNGE handler must pass the documented hour (not merely
// "something above zero", which is what a one-second tombstone timestamp would
// otherwise be indistinguishable from), and the sweep must actually run and
// reclaim an expired orphan. Without the second half, deleting the
// ReclaimOrphanBlobs call altogether would keep every assertion here green.

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/locker"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	maddyimap2 "github.com/foxcpp/maddy-storage/pkg/imap2"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
	"github.com/stretchr/testify/require"
)

// The grace period is a policy value, so it is asserted against a literal. If
// this test merely compared the constant to itself it would pin nothing.
func TestExpungeOrphanGracePeriodIsOneHour(t *testing.T) {
	require.Equal(t, time.Hour, maddyimap2.OrphanBlobGracePeriod)
}

// Expunging a message must not reclaim a tombstone that is still inside the
// grace period, and the instant handed to the sweep must be one hour ago — not
// a minute, not a year. Any value above one second spares a fresh tombstone, so
// the survival assertion alone cannot tell time.Hour from time.Minute or from
// 365 days; the recorded threshold can.
func TestExpungeKeepsFreshDedupTombstone(t *testing.T) {
	ctx := t.Context()
	rec := &sweepCallRecorder{}

	s := utils.TestServer(t, utils.Dedup(true), recordSweepThresholds(rec))
	s.Run()
	defer s.Close()

	username, password := s.Account()

	recorder := utils.NewUnilateralRecorder()
	cl := s.Client(recorder)
	require.NoError(t, cl.Login(username, password).Wait())

	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)

	// Folder lookup fails after the attachment has been published.
	raw := dedupAttachmentRaw(incompressibleBody(20000))
	_, err = s.Message.CreateMessage(ctx, acct.ID, "missing-folder", time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.Error(t, err, "the missing folder must fail the write")

	tombstoned := dedupBlobNames(s.BlobStore)
	require.Len(t, tombstoned, 1, "the published attachment must be left behind")
	tombstonedID := tombstoned[0]

	appendAndExpunge(t, cl)

	// The sweep must have run exactly once, with a threshold one hour old. The
	// elapsed test time is far below the one-minute tolerance.
	calls := rec.calls()
	require.Len(t, calls, 1, "EXPUNGE must run the orphan sweep once")
	require.InDelta(t, time.Hour, time.Since(calls[0]), float64(time.Minute),
		"the sweep must be given an hour-old threshold, not an arbitrary one")

	// The tombstone was created moments ago, so that hour protects it. A zero
	// grace period reclaims it instead.
	require.Contains(t, dedupBlobNames(s.BlobStore), tombstonedID,
		"a fresh tombstone must survive the EXPUNGE sweep")
}

// The opposite direction: an orphan that has outlived the grace period must be
// removed by a real EXPUNGE. The counter row and the file are real, the claim
// and the unlink are real; only the clock is simulated, because nothing today
// can backdate pending_since. Removing the ReclaimOrphanBlobs call from the
// EXPUNGE handler leaves the file behind and fails here.
func TestExpungeReclaimsExpiredDedupTombstone(t *testing.T) {
	ctx := t.Context()
	rec := &sweepCallRecorder{}

	s := utils.TestServer(t, utils.Dedup(true), ageTombstones(rec))
	s.Run()
	defer s.Close()

	username, password := s.Account()

	recorder := utils.NewUnilateralRecorder()
	cl := s.Client(recorder)
	require.NoError(t, cl.Login(username, password).Wait())

	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)

	raw := dedupAttachmentRaw(incompressibleBody(20000))
	_, err = s.Message.CreateMessage(ctx, acct.ID, "missing-folder", time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.Error(t, err, "the missing folder must fail the write")

	tombstoned := dedupBlobNames(s.BlobStore)
	require.Len(t, tombstoned, 1, "the published attachment must be left behind")
	tombstonedID := tombstoned[0]

	appendAndExpunge(t, cl)

	// The file assertion comes first so that deleting the sweep call reports
	// "the orphan survived", not merely "nothing was recorded".
	require.NotContains(t, dedupBlobNames(s.BlobStore), tombstonedID,
		"an orphan past the grace period must be reclaimed by the EXPUNGE sweep")
	require.NotEmpty(t, rec.calls(), "EXPUNGE must run the orphan sweep")
}

type observedBlobLocker struct {
	locker.Locker
	mu       sync.Mutex
	held     map[string]bool
	requests chan string
}

func (l *observedBlobLocker) Lock(ctx context.Context, name string) (func() error, error) {
	l.mu.Lock()
	if l.requests != nil {
		select {
		case l.requests <- name:
		default:
		}
	}
	l.mu.Unlock()
	release, err := l.Locker.Lock(ctx, name)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.held[name] = true
	l.mu.Unlock()
	return func() error {
		l.mu.Lock()
		delete(l.held, name)
		err := release()
		l.mu.Unlock()
		return err
	}, nil
}

type gatedBlobStore struct {
	blob.Store
	locks   *observedBlobLocker
	entered chan bool
	release chan struct{}
}

func (s *gatedBlobStore) Delete(ctx context.Context, id string) error {
	s.locks.mu.Lock()
	held := s.locks.held[id]
	s.locks.requests = make(chan string, 1)
	s.locks.mu.Unlock()
	s.entered <- held
	select {
	case <-s.release:
		return s.Store.Delete(ctx, id)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestExpungeDoesNotUnlinkConcurrentAdoption(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	locks := &observedBlobLocker{held: make(map[string]bool)}
	gate := &gatedBlobStore{locks: locks, entered: make(chan bool, 1), release: make(chan struct{})}
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(gate.release) }) }
	var database repos.Container
	s := utils.TestServer(t, utils.Dedup(true), ageTombstones(&sweepCallRecorder{}),
		func(s *utils.Server) {
			wrap := s.ReposWrap
			s.ReposWrap = func(c repos.Container) repos.Container { database = c; return wrap(c) }
		},
		utils.LockerWrap(func(l locker.Locker) locker.Locker { locks.Locker = l; return locks }),
		utils.BlobStoreWrap(func(b blob.Store) blob.Store { gate.Store = b; return gate }))
	s.Run()
	username, password := s.Account()
	sweeper := s.Client(utils.NewUnilateralRecorder())
	writer := s.Client(utils.NewUnilateralRecorder())
	t.Cleanup(releaseGate)
	require.NoError(t, sweeper.Login(username, password).Wait())
	require.NoError(t, writer.Login(username, password).Wait())
	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)
	body := incompressibleBody(20000)
	raw := dedupAttachmentRaw(body)
	_, err = s.Message.CreateMessage(ctx, acct.ID, "missing-folder", time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
	require.Error(t, err)
	ids := dedupBlobNames(s.BlobStore)
	require.Len(t, ids, 1)
	id := ids[0]
	msg := utils.CRLF(concTestMsg)
	cmd := sweeper.Append(folder.FolderINBOX, int64(len(msg)), &imap.AppendOptions{})
	_, err = io.WriteString(cmd, msg)
	require.NoError(t, err)
	require.NoError(t, cmd.Close())
	_, err = cmd.Wait()
	require.NoError(t, err)
	_, err = sweeper.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)
	_, err = sweeper.Store(imap.SeqSetNum(1), &imap.StoreFlags{Flags: []imap.Flag{imap.FlagDeleted}, Op: imap.StoreFlagsAdd}, nil).Collect()
	require.NoError(t, err)
	expunged := make(chan error, 1)
	go func() { _, err := sweeper.Expunge().Collect(); expunged <- err }()
	select {
	case held := <-gate.entered:
		require.True(t, held, "sweeper must hold the full-name lock after claim commits and through unlink")
	case <-ctx.Done():
		t.Fatal("timed out waiting for sweep unlink")
	}
	orphans, err := database.Message().OrphanExternalIDs(ctx, time.Now().Add(time.Hour), 10)
	require.NoError(t, err)
	require.NotContains(t, orphans, id, "claim must commit before unlink")
	appended := make(chan error, 1)
	go func() {
		cmd := writer.Append(folder.FolderINBOX, int64(len(raw)), &imap.AppendOptions{})
		_, err := io.WriteString(cmd, raw)
		if err == nil {
			err = cmd.Close()
		}
		if err == nil {
			_, err = cmd.Wait()
		}
		appended <- err
	}()
	select {
	case name := <-locks.requests:
		require.Equal(t, id, name)
	case <-ctx.Done():
		t.Fatal("timed out waiting for writer lock request")
	}
	releaseGate()
	select {
	case err := <-expunged:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("expunge did not finish")
	}
	select {
	case err := <-appended:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("append did not finish")
	}
	_, err = writer.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)
	section := &imap.FetchItemBodySection{Peek: true}
	fetched, err := writer.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	require.NoError(t, err)
	require.Len(t, fetched, 1)
	require.Contains(t, string(fetched[0].FindBodySection(section)), body)
}

func TestExpungeExpiredMessageDoesNotUnlinkConcurrentAdoption(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	locks := &observedBlobLocker{held: make(map[string]bool)}
	gate := &gatedBlobStore{locks: locks, entered: make(chan bool, 1), release: make(chan struct{})}
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(gate.release) }) }
	s := utils.TestServer(t, utils.Dedup(true),
		utils.LockerWrap(func(l locker.Locker) locker.Locker { locks.Locker = l; return locks }),
		utils.BlobStoreWrap(func(b blob.Store) blob.Store { gate.Store = b; return gate }))
	s.Run()
	username, password := s.Account()
	sweeper := s.Client(utils.NewUnilateralRecorder())
	writer := s.Client(utils.NewUnilateralRecorder())
	t.Cleanup(releaseGate)
	require.NoError(t, sweeper.Login(username, password).Wait())
	require.NoError(t, writer.Login(username, password).Wait())
	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)
	body := incompressibleBody(20000)
	raw := dedupAttachmentRaw(body)
	created, err := s.Message.CreateMessage(ctx, acct.ID, folder.FolderINBOX, time.Now(), nil, int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	ids := dedupBlobNames(s.BlobStore)
	require.Len(t, ids, 1)
	id := ids[0]
	_, err = s.Message.DeleteByIDs(ctx, acct.ID, created.Folder.ID, []uuid.UUID{created.Msg.ID})
	require.NoError(t, err)
	backdateEntryDeletedAt(t, ctx, s.DB, created.Folder.ID, created.Msg.ID, time.Now().Add(-2*time.Hour))
	_, err = sweeper.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)
	expunged := make(chan error, 1)
	go func() { _, err := sweeper.Expunge().Collect(); expunged <- err }()
	var held bool
	select {
	case held = <-gate.entered:
	case <-ctx.Done():
		t.Fatal("timed out waiting for cleanup unlink")
	}
	rows := externalIDCounters(t, ctx, s.DB, id)
	require.Empty(t, rows, "claim must commit before the unlink gate")
	appended := make(chan error, 1)
	go func() {
		cmd := writer.Append(folder.FolderINBOX, int64(len(raw)), &imap.AppendOptions{})
		_, err := io.WriteString(cmd, raw)
		if err == nil {
			err = cmd.Close()
		}
		if err == nil {
			_, err = cmd.Wait()
		}
		appended <- err
	}()
	select {
	case name := <-locks.requests:
		require.Equal(t, id, name)
	case <-ctx.Done():
		t.Fatal("timed out waiting for writer lock request")
	}
	if !held {
		// In the broken implementation the writer commits the adoption before
		// the paused unlink, deterministically exposing the missing body.
		select {
		case err := <-appended:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("writer did not commit")
		}
	}
	releaseGate()
	select {
	case err := <-expunged:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("expunge did not finish")
	}
	if held {
		select {
		case err := <-appended:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatal("writer did not finish")
		}
	}
	reader, err := s.BlobStore.Open(ctx, id)
	require.NoError(t, err, "the committed message must not reference an unlinked blob")
	require.NoError(t, reader.Close())
	_, err = writer.Select(folder.FolderINBOX, nil).Wait()
	require.NoError(t, err)
	section := &imap.FetchItemBodySection{Peek: true}
	type fetchResult struct {
		messages []*imapclient.FetchMessageBuffer
		err      error
	}
	fetched := make(chan fetchResult, 1)
	go func() {
		messages, err := writer.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{BodySection: []*imap.FetchItemBodySection{section}}).Collect()
		fetched <- fetchResult{messages, err}
	}()
	select {
	case result := <-fetched:
		require.NoError(t, result.err)
		require.Len(t, result.messages, 1)
		require.Contains(t, string(result.messages[0].FindBodySection(section)), body)
	case <-ctx.Done():
		writer.Close()
		t.Fatal("FETCH did not finish")
	}
	require.True(t, held, "cleanup must hold the full-name lock through unlink")
}

// TestTestServerDeduplicatesNothingByDefault pins the harness default, since
// every other test in this directory builds its server with TestServer(t).
func TestTestServerDeduplicatesNothingByDefault(t *testing.T) {
	if utils.DedupForcedByFlag() {
		t.Skip("this test pins the harness default; -test.dedup-enabled deliberately overrides it")
	}

	ctx := t.Context()

	s := utils.TestServer(t)
	s.Run()
	defer s.Close()

	username, _ := s.Account()
	acct, err := s.Accounts.GetByName(ctx, username)
	require.NoError(t, err)

	raw := dedupAttachmentRaw(incompressibleBody(20000))
	_, err = s.Message.CreateMessage(ctx, acct.ID, folder.FolderINBOX, time.Now(), nil,
		int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)

	require.NotEmpty(t, s.BlobStore.Blobs, "the attachment must be stored externally")
	require.Empty(t, dedupBlobNames(s.BlobStore),
		"deduplication must be off unless a test opts in")
}

// appendAndExpunge stores a small ordinary message and expunges it, so the
// EXPUNGE handler — and its orphan sweep — runs against a real client.
func appendAndExpunge(t *testing.T, cl *imapclient.Client) {
	t.Helper()

	msg := utils.CRLF(concTestMsg)
	aCmd := cl.Append(folder.FolderINBOX, int64(len(msg)), &imap.AppendOptions{})
	_, err := io.WriteString(aCmd, msg)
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
}

// sweepCallRecorder collects the olderThan values handed to OrphanExternalIDs.
type sweepCallRecorder struct {
	mu       sync.Mutex
	recorded []time.Time
}

func (r *sweepCallRecorder) record(olderThan time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recorded = append(r.recorded, olderThan)
}

// calls returns the recorded thresholds, oldest first.
func (r *sweepCallRecorder) calls() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Time(nil), r.recorded...)
}

// recordSweepThresholds installs a repository decorator that observes the
// sweep's query without changing it.
func recordSweepThresholds(rec *sweepCallRecorder) utils.TestServerOption {
	return probeSweep(rec, nil)
}

// ageTombstones installs a repository decorator that reports every tombstone as
// long expired, so a fresh orphan can stand in for one that has outlived an
// hour.
func ageTombstones(rec *sweepCallRecorder) utils.TestServerOption {
	return probeSweep(rec, func(time.Time) time.Time {
		return time.Now().Add(24 * time.Hour)
	})
}

func probeSweep(rec *sweepCallRecorder, threshold func(time.Time) time.Time) utils.TestServerOption {
	return func(s *utils.Server) {
		s.ReposWrap = func(c repos.Container) repos.Container {
			return probeRepos{
				Container: c,
				wrapMessage: func(m message.Repo) message.Repo {
					return probedMessageRepo{Repo: m, rec: rec, threshold: threshold}
				},
			}
		}
	}
}

// probeRepos decorates a repository container. The sweep runs its query inside
// a transaction, so the wrapper has to be applied to the transaction's
// repositories as well — decorating only the container repository would hide it
// from the path under test.
type probeRepos struct {
	repos.Container
	wrapMessage func(message.Repo) message.Repo
}

func (p probeRepos) Message() message.Repo {
	return p.wrapMessage(p.Container.Message())
}

func (p probeRepos) Tx(ctx context.Context, opts *repos.TxOptions, f func(context.Context, repos.Repos) error) error {
	return p.Container.Tx(ctx, opts, func(ctx context.Context, r repos.Repos) error {
		return f(ctx, probeTx{Repos: r, wrapMessage: p.wrapMessage})
	})
}

type probeTx struct {
	repos.Repos
	wrapMessage func(message.Repo) message.Repo
}

func (p probeTx) Message() message.Repo {
	return p.wrapMessage(p.Repos.Message())
}

// probedMessageRepo delegates to the real repository, recording what the sweep
// asked for and, when threshold is set, reporting a different age.
type probedMessageRepo struct {
	message.Repo
	rec       *sweepCallRecorder
	threshold func(time.Time) time.Time
}

func (m probedMessageRepo) OrphanExternalIDs(ctx context.Context, olderThan time.Time, limit int) ([]string, error) {
	m.rec.record(olderThan)
	if m.threshold != nil {
		olderThan = m.threshold(olderThan)
	}
	return m.Repo.OrphanExternalIDs(ctx, olderThan, limit)
}

func (m probedMessageRepo) ClaimExpiredOrphanExternalIDs(ctx context.Context, ids []string, olderThan time.Time) ([]string, error) {
	if m.threshold != nil {
		olderThan = m.threshold(olderThan)
	}
	return m.Repo.ClaimExpiredOrphanExternalIDs(ctx, ids, olderThan)
}

// dedupAttachmentRaw builds a multipart message with one 20 KiB attachment,
// which is above the deduplication size threshold and explicitly listed as an
// attachment, so it would be deduplicated if the feature were enabled.
//
// The attachment body must survive compression: dedup measures the *stored*
// size, so a compressible body (e.g. strings.Repeat("a", 20000), which zstd
// shrinks to ~15 octets) falls below dedup.MinSize and never deduplicates. Use
// incompressibleBody for it.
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

// incompressibleBody returns n bytes that no supported codec shrinks below
// dedup.MinSize, so deduplication engages regardless of -test.compress.
//
// Deterministic: seeded math/rand/v2, so a failure reproduces exactly. CR and LF
// are skipped so the body can never terminate the MIME part or fabricate a
// boundary line; the remaining byte stream is still effectively random and zstd
// leaves it at n+14 (measured: 20000 -> 20014).
func incompressibleBody(n int) string {
	r := rand.New(rand.NewPCG(1, 2))

	b := make([]byte, 0, n)
	for len(b) < n {
		c := byte(r.Uint64())
		if c == '\r' || c == '\n' {
			continue
		}
		b = append(b, c)
	}

	return string(b)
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

// dedupBlobNames returns the sorted names of the objects in the dedup namespace.
func dedupBlobNames(store *storememory.Store) []string {
	names := make([]string, 0, len(store.Blobs))
	for name := range store.Blobs {
		if strings.HasPrefix(name, dedup.NamePrefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}
