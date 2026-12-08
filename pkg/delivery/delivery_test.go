package delivery

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountusecase "github.com/foxcpp/maddy-storage/internal/domain/account/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	storememory "github.com/foxcpp/maddy-storage/internal/domain/blob/store/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	folderusecase "github.com/foxcpp/maddy-storage/internal/domain/folder/usecase"
	lockmemory "github.com/foxcpp/maddy-storage/internal/domain/locker/memory"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	messageusecase "github.com/foxcpp/maddy-storage/internal/domain/message/usecase"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
)

var testMessageNoCT = utils.CRLF(`From: User4 <user4@domain.org>
Date: Sat, 24 Mar 2007 23:00:00 +0200
Subject: s4444

body4444
`)

func initTestContainer(t *testing.T) (*Container, *storememory.Store) {
	t.Helper()

	c, blobs, _ := initTestContainerCfg(t, messageusecase.Config{})
	return c, blobs
}

// initTestContainerCfg builds a container with the given message use case
// configuration, so tests can install tight quota defaults, and returns the
// repository container for setting per-account overrides.
func initTestContainerCfg(
	t *testing.T, cfg messageusecase.Config,
) (*Container, *storememory.Store, repos.Container) {
	blobStore := storememory.New()
	db, repos := testrepos.New(t)

	acctUC := accountusecase.NewAccount(
		accountusecase.Cfg{},
		repos,
		accountusecase.StubAuth{},
	)

	searcher := newSearcher(db)

	msgUC, err := messageusecase.New(
		cfg,
		repos,
		searcher,
		blobStore, blobStore,
		lockmemory.New(),
	)
	if err != nil {
		t.Fatalf("create message use case: %v", err)
	}

	foldUC := folderusecase.New(
		repos, searcher,
	)

	c := NewContainer(
		Config{},
		zaptest.NewLogger(t),
		acctUC,
		foldUC,
		msgUC,
	)

	return c, blobStore, repos
}

var errTestUnlock = errors.New("test lock release failed")

var errTestCreate = errors.New("test recipient create failed")

// deliveryRepos can gate a transactional create or orphan registration and
// inject a failure at a particular transactional message create.
type deliveryRepos struct {
	repos.Container
	creates     int
	failAt      int
	commitGate  *deliveryGate
	cleanupGate *deliveryGate
}

func (r *deliveryRepos) Tx(ctx context.Context, opts *repos.TxOptions, fn func(context.Context, repos.Repos) error) error {
	return r.Container.Tx(ctx, opts, func(ctx context.Context, tx repos.Repos) error {
		return fn(ctx, deliveryTx{Repos: tx, owner: r})
	})
}

func (r *deliveryRepos) Message() message.Repo {
	return deliveryMessageRepo{Repo: r.Container.Message(), owner: r}
}

type deliveryTx struct {
	repos.Repos
	owner *deliveryRepos
}

func (r deliveryTx) Message() message.Repo {
	return deliveryMessageRepo{Repo: r.Repos.Message(), owner: r.owner}
}

type deliveryMessageRepo struct {
	message.Repo
	owner *deliveryRepos
}

func (r deliveryMessageRepo) Create(ctx context.Context, msgs ...message.Msg) error {
	r.owner.creates++
	if r.owner.creates == r.owner.failAt {
		return errTestCreate
	}
	err := r.Repo.Create(ctx, msgs...)
	if err == nil && r.owner.creates == 2 && r.owner.commitGate != nil {
		r.owner.commitGate.wait()
	}
	return err
}

func (r deliveryMessageRepo) RegisterOrphanBlob(ctx context.Context, id string) error {
	if r.owner.cleanupGate != nil {
		r.owner.cleanupGate.wait()
	}
	return r.Repo.RegisterOrphanBlob(ctx, id)
}

type deliveryGate struct {
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
	open    sync.Once
}

func newDeliveryGate() *deliveryGate {
	return &deliveryGate{entered: make(chan struct{}), resume: make(chan struct{})}
}

func (g *deliveryGate) wait() {
	g.once.Do(func() { close(g.entered) })
	<-g.resume
}

func (g *deliveryGate) release() { g.open.Do(func() { close(g.resume) }) }

type deliveryLocker struct {
	mu                 sync.Mutex
	gates              map[string]chan struct{}
	acquired, released []string
	releaseErr         error
}

// acquire signals contention only after a live acquisition has found the gate
// occupied. A successful contender really acquires the same gate as Delivery.
func (l *deliveryLocker) acquire(ctx context.Context, name string, blocked chan<- struct{}) (func() error, error) {
	l.mu.Lock()
	gate := l.gates[name]
	if gate == nil {
		gate = make(chan struct{}, 1)
		l.gates[name] = gate
	}
	l.mu.Unlock()
	select {
	case gate <- struct{}{}:
	default:
		if blocked != nil {
			close(blocked)
		}
		select {
		case gate <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return func() error { <-gate; return nil }, nil
}

func (l *deliveryLocker) Lock(ctx context.Context, name string) (func() error, error) {
	release, err := l.acquire(ctx, name, nil)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.acquired = append(l.acquired, name)
	l.mu.Unlock()
	return func() error {
		l.mu.Lock()
		l.released = append(l.released, name)
		l.mu.Unlock()
		return errors.Join(release(), l.releaseErr)
	}, nil
}

func (l *deliveryLocker) snapshot() ([]string, []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.acquired...), append([]string(nil), l.released...)
}

func deliveryFixture(t *testing.T, failAt int, gate bool, releaseErr error) (*Container, *Delivery, *deliveryRepos, *deliveryLocker, *storememory.Store, []*account.Account) {
	t.Helper()
	ctx := context.Background()
	blobs, temp := storememory.New(), storememory.New()
	locks := &deliveryLocker{gates: make(map[string]chan struct{}), releaseErr: releaseErr}
	db, base := testrepos.New(t)
	r := &deliveryRepos{Container: base, failAt: failAt}
	if gate {
		r.commitGate = newDeliveryGate()
	}
	searcher := newSearcher(db)
	accounts := accountusecase.NewAccount(accountusecase.Cfg{}, base, accountusecase.StubAuth{})
	msg, err := messageusecase.New(messageusecase.Config{Deduplicate: dedup.DefaultConfig(true)}, r, searcher, blobs, temp, locks)
	require.NoError(t, err)
	c := NewContainer(Config{}, zaptest.NewLogger(t), accounts, folderusecase.New(base, searcher), msg)
	d, err := c.StartDelivery(ctx, "guard-test")
	require.NoError(t, err)
	var recipients []*account.Account
	for _, name := range []string{"first", "second"} {
		acct, err := accounts.Create(ctx, name)
		require.NoError(t, err)
		recipients = append(recipients, acct)
		require.NoError(t, d.AddRcpt(ctx, name, RcptOpts{}))
	}
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))
	raw := "Content-Type: multipart/mixed; boundary=x\r\n\r\n" +
		"--x\r\nContent-Type: text/plain\r\n\r\n" + strings.Repeat("u", 20000) + "\r\n" +
		"--x\r\nContent-Disposition: attachment\r\n\r\n" + strings.Repeat("a", 20000) + "\r\n" +
		"--x\r\nContent-Disposition: attachment\r\n\r\n" + strings.Repeat("b", 20000) + "\r\n--x--\r\n"
	require.NoError(t, d.PrepareBody(ctx, int64(len(raw)), strings.NewReader(raw)))
	return c, d, r, locks, blobs, recipients
}

func requireDeliveryReleased(t *testing.T, d *Delivery, locks *deliveryLocker) {
	t.Helper()
	acquired, released := locks.snapshot()
	require.Len(t, acquired, 3)
	require.Equal(t, []string{acquired[2], acquired[1], acquired[0]}, released)
	require.NoError(t, d.Close(context.Background()))
	_, releasedAgain := locks.snapshot()
	require.Equal(t, released, releasedAgain, "Close must not release any guard twice")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, name := range acquired {
		release, err := locks.acquire(ctx, name, nil)
		require.NoError(t, err)
		require.NoError(t, release())
	}
}

func requireDeliveryBody(t *testing.T, c *Container, acct *account.Account) {
	t.Helper()
	ctx := context.Background()
	info, err := c.msg.FetchFolderInfo(ctx, acct.ID, folder.FolderINBOX, messageusecase.InfoOpts{ReturnMaxUID: true, CountMsgs: true})
	require.NoError(t, err)
	require.EqualValues(t, 1, info.Msgs)
	fetched, err := c.msg.Fetch(ctx, acct.ID, info.Folder.ID, folder.Range{Values: []uint32{info.MaxUID}}, 0, false, message.PartialMsgFull)
	require.NoError(t, err)
	require.Len(t, fetched, 1)
	var contents strings.Builder
	for _, part := range fetched[0].Msg.Parts {
		if part.ExternalBlobID == "" {
			continue
		}
		require.NoError(t, c.msg.WritePart(ctx, &fetched[0].Msg, part.Path, &contents, messageusecase.WriteOptions{Specifier: messageusecase.PartMIME | messageusecase.PartBody}))
	}
	for _, text := range []string{strings.Repeat("u", 20000), strings.Repeat("a", 20000), strings.Repeat("b", 20000)} {
		require.Contains(t, contents.String(), text)
	}
}

// startDeliveryContenders waits until each live lock request has observed the
// held gate, and leaves the requests waiting for the delivery outcome.
func startDeliveryContenders(t *testing.T, locks *deliveryLocker) func() {
	t.Helper()
	names, _ := locks.snapshot()
	require.Len(t, names, 3)
	ctx, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	t.Cleanup(func() { cancel(); workers.Wait() })
	results := make([]<-chan error, 0, len(names))
	guard, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	for _, name := range names {
		blocked := make(chan struct{})
		result := make(chan error, 1)
		workers.Add(1)
		go func(name string) {
			defer workers.Done()
			release, err := locks.acquire(ctx, name, blocked)
			if err == nil {
				err = release()
			}
			result <- err
		}(name)
		select {
		case <-blocked:
		case err := <-result:
			t.Fatalf("competing lock %s acquired before delivery settled: %v", name, err)
		case <-guard.Done():
			t.Fatalf("competing lock %s did not reach the gate: %v", name, guard.Err())
		}
		results = append(results, result)
	}
	return func() {
		t.Helper()
		guard, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		for _, result := range results {
			select {
			case err := <-result:
				require.NoError(t, err, "contender must acquire after delivery releases its guard")
			case <-guard.Done():
				t.Fatal("contender did not acquire after delivery settled", guard.Err())
			}
		}
	}
}

func runGatedDelivery(t *testing.T, gate *deliveryGate, operation func(context.Context) error) func() error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	done := make(chan error, 1)
	go func() { done <- operation(ctx) }()
	finished := false
	t.Cleanup(func() {
		gate.release()
		cancel()
		if !finished {
			<-done
		}
	})
	select {
	case <-gate.entered:
	case err := <-done:
		finished = true
		t.Fatalf("delivery returned before reaching gate: %v", err)
	case <-ctx.Done():
		t.Fatal("delivery did not reach gate", ctx.Err())
	}
	return func() error {
		gate.release()
		select {
		case err := <-done:
			finished = true
			return err
		case <-ctx.Done():
			t.Fatal("delivery did not finish", ctx.Err())
			return ctx.Err()
		}
	}
}

func TestDelivery_HoldsLocksThroughAllRecipients(t *testing.T) {
	c, d, r, locks, _, recipients := deliveryFixture(t, 0, true, nil)
	// The second message has been inserted, but the transaction has not yet
	// returned or committed; the first recipient has already committed.
	finish := runGatedDelivery(t, r.commitGate, d.Commit)
	contenders := startDeliveryContenders(t, locks)
	_, released := locks.snapshot()
	require.Empty(t, released)
	require.NoError(t, finish())
	contenders()
	requireDeliveryReleased(t, d, locks)
	for _, acct := range recipients {
		requireDeliveryBody(t, c, acct)
	}
}

func TestDelivery_HoldsUniqueBlobLockUntilSettled(t *testing.T) {
	_, d, _, locks, _, _ := deliveryFixture(t, 0, false, nil)
	var uniqueID string
	for _, part := range d.msg.Message.Parts {
		if part.ExternalID != "" && !part.Deduped {
			uniqueID = part.ExternalID
		}
	}
	require.NotEmpty(t, uniqueID)
	t.Cleanup(func() { _ = d.Close(context.Background()) })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	blocked := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		release, err := locks.acquire(ctx, uniqueID, blocked)
		if err == nil {
			err = release()
		}
		done <- err
	}()
	select {
	case <-blocked:
	case err := <-done:
		t.Fatalf("unique blob lock acquired before delivery settled: %v", err)
	case <-ctx.Done():
		t.Fatal("unique blob lock request did not complete")
	}
	require.NoError(t, d.Close(context.Background()))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("unique blob lock was not released")
	}
}

func TestDelivery_HoldsLocksDuringCleanup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failAt int
	}{{"abort", 0}, {"failed commit", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			_, d, r, locks, blobs, _ := deliveryFixture(t, tc.failAt, false, nil)
			var uniqueID string
			for _, part := range d.msg.Message.Parts {
				if part.ExternalID != "" && !part.Deduped {
					uniqueID = part.ExternalID
				}
			}
			require.NotEmpty(t, uniqueID)
			r.cleanupGate = newDeliveryGate()
			operation := d.Close
			if tc.failAt != 0 {
				operation = d.Commit
			}
			finish := runGatedDelivery(t, r.cleanupGate, operation)
			contenders := startDeliveryContenders(t, locks)
			_, released := locks.snapshot()
			require.Empty(t, released)
			err := finish()
			if tc.failAt != 0 {
				require.ErrorIs(t, err, errTestCreate)
			} else {
				require.NoError(t, err)
			}
			contenders()
			_, err = blobs.Open(context.Background(), uniqueID)
			require.Error(t, err, "cleanup must remove its unreferenced unique blob")
			requireDeliveryReleased(t, d, locks)
		})
	}
}

func TestDelivery_CloseBeforeCommitReleasesGuard(t *testing.T) {
	_, d, _, locks, blobs, _ := deliveryFixture(t, 0, false, nil)
	var uniqueID string
	for _, part := range d.msg.Message.Parts {
		if part.ExternalID != "" && !part.Deduped {
			uniqueID = part.ExternalID
		}
	}
	require.NotEmpty(t, uniqueID)
	require.NoError(t, d.Close(context.Background()))
	_, err := blobs.Open(context.Background(), uniqueID)
	require.Error(t, err, "abort must remove its unreferenced unique blob")
	requireDeliveryReleased(t, d, locks)
}

func TestDelivery_RecipientCreateFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failAt    int
		committed bool
	}{{"all fail", 1, false}, {"partial success", 2, true}} {
		t.Run(tc.name, func(t *testing.T) {
			c, d, r, locks, blobs, recipients := deliveryFixture(t, tc.failAt, false, errTestUnlock)
			var uniqueID string
			for _, part := range d.msg.Message.Parts {
				if part.ExternalID != "" && !part.Deduped {
					uniqueID = part.ExternalID
				}
			}
			require.NotEmpty(t, uniqueID)
			err := d.Commit(context.Background())
			require.ErrorIs(t, err, errTestCreate)
			require.ErrorIs(t, err, errTestUnlock)
			require.Equal(t, tc.failAt, r.creates)
			info, err := c.msg.FetchFolderInfo(context.Background(), recipients[1].ID, folder.FolderINBOX, messageusecase.InfoOpts{CountMsgs: true})
			require.NoError(t, err)
			require.Zero(t, info.Msgs, "failed recipient must have no committed message")
			if tc.committed {
				requireDeliveryBody(t, c, recipients[0])
				reader, err := blobs.Open(context.Background(), uniqueID)
				require.NoError(t, err)
				require.NoError(t, reader.Close())
			} else {
				info, err := c.msg.FetchFolderInfo(context.Background(), recipients[0].ID, folder.FolderINBOX, messageusecase.InfoOpts{CountMsgs: true})
				require.NoError(t, err)
				require.Zero(t, info.Msgs, "failed first transaction must not commit a message")
				_, err = blobs.Open(context.Background(), uniqueID)
				require.Error(t, err, "failed first transaction must clean the unique blob")
			}
			requireDeliveryReleased(t, d, locks)
		})
	}
}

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

func TestDelivery_ReleaseFailureAfterCommit(t *testing.T) {
	ctx := context.Background()
	blobs, temp := storememory.New(), storememory.New()
	locks := &failingReleaseLocker{inner: lockmemory.New()}
	db, repos := testrepos.New(t)
	searcher := newSearcher(db)
	accounts := accountusecase.NewAccount(accountusecase.Cfg{}, repos, accountusecase.StubAuth{})
	msg, err := messageusecase.New(messageusecase.Config{Deduplicate: dedup.DefaultConfig(true)}, repos, searcher, blobs, temp, locks)
	require.NoError(t, err)
	core, logs := observer.New(zap.ErrorLevel)
	c := NewContainer(Config{}, zap.New(core), accounts, folderusecase.New(repos, searcher), msg)
	acct, err := accounts.Create(ctx, "recipient")
	require.NoError(t, err)
	d, err := c.StartDelivery(ctx, "release-failure")
	require.NoError(t, err)
	require.NoError(t, d.AddRcpt(ctx, "recipient", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))
	raw := "Content-Type: multipart/mixed; boundary=x\r\n\r\n" +
		"--x\r\nContent-Disposition: attachment\r\n\r\n" + strings.Repeat("a", 20000) + "\r\n" +
		"--x\r\nContent-Disposition: attachment\r\n\r\n" + strings.Repeat("b", 20000) + "\r\n--x--\r\n"
	require.NoError(t, d.PrepareBody(ctx, int64(len(raw)), strings.NewReader(raw)))
	messageID := d.msg.Message.ID
	commitErr := d.Commit(ctx)
	info, err := c.msg.FetchFolderInfo(ctx, acct.ID, folder.FolderINBOX, messageusecase.InfoOpts{ReturnMaxUID: true, CountMsgs: true})
	require.NoError(t, err)
	require.EqualValues(t, 1, info.Msgs, "the message was already durably delivered")
	fetched, err := c.msg.Fetch(ctx, acct.ID, info.Folder.ID, folder.Range{Values: []uint32{info.MaxUID}}, 0, false, message.PartialMsgFull)
	require.NoError(t, err)
	require.Len(t, fetched, 1)
	require.Equal(t, messageID, fetched[0].Msg.ID)
	require.Len(t, locks.released, 2, "all acquired locks must be released")
	require.NoError(t, commitErr, "a release failure after commit must not cause a retry")
	require.NoError(t, d.Close(ctx))
	entries := logs.FilterMessage("failed to release blob locks after commit").All()
	require.Len(t, entries, 1)
	require.Contains(t, fmt.Sprint(entries[0].ContextMap()["error"]), errTestUnlock.Error())
	require.Equal(t, messageID.String(), entries[0].ContextMap()["message_id"])
	require.Equal(t, "release-failure", entries[0].ContextMap()["delivery_id"])

	aborted, err := c.StartDelivery(ctx, "abort-release-failure")
	require.NoError(t, err)
	require.NoError(t, aborted.AddRcpt(ctx, "recipient", RcptOpts{}))
	require.NoError(t, aborted.PrepareBody(ctx, int64(len(raw)), strings.NewReader(raw)))
	require.ErrorIs(t, aborted.Close(ctx), errTestUnlock, "abort cleanup must still report release failure")
	require.Len(t, locks.released, 4, "abort must attempt every release")
	require.NoError(t, aborted.Close(ctx))
}

func TestDelivery_PreparedGuardSurvivesPartialCommit(t *testing.T) {
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))
	blobs, temp := storememory.New(), storememory.New()
	locks := lockmemory.New()
	db, repos := testrepos.New(t)
	searcher := newSearcher(db)
	accounts := accountusecase.NewAccount(accountusecase.Cfg{}, repos, accountusecase.StubAuth{})
	msg, err := messageusecase.New(messageusecase.Config{Deduplicate: dedup.DefaultConfig(true)}, repos, searcher, blobs, temp, locks)
	require.NoError(t, err)
	c := NewContainer(Config{}, zaptest.NewLogger(t), accounts, folderusecase.New(repos, searcher), msg)
	first, err := accounts.Create(ctx, "first")
	require.NoError(t, err)
	_, err = accounts.Create(ctx, "second")
	require.NoError(t, err)
	d, err := c.StartDelivery(ctx, "partial")
	require.NoError(t, err)
	require.NoError(t, d.AddRcpt(ctx, "first", RcptOpts{}))
	require.NoError(t, d.AddRcpt(ctx, "second", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))

	raw := "Content-Type: multipart/mixed; boundary=x\r\n\r\n" +
		"--x\r\nContent-Type: text/plain\r\n\r\n" + strings.Repeat("u", 20000) + "\r\n" +
		"--x\r\nContent-Disposition: attachment\r\n\r\n" + strings.Repeat("d", 20000) + "\r\n--x--\r\n"
	require.NoError(t, d.PrepareBody(ctx, int64(len(raw)), strings.NewReader(raw)))
	var uniqueID, sharedID string
	for _, part := range d.msg.Message.Parts {
		if part.ExternalID != "" && part.Deduped {
			sharedID = part.ExternalID
		} else if part.ExternalID != "" {
			uniqueID = part.ExternalID
		}
	}
	require.NotEmpty(t, uniqueID)
	require.NotEmpty(t, sharedID)
	wait, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	_, err = locks.Lock(wait, sharedID)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	d.rcpts[1].folder = &folder.Folder{ID: uuid.NewV7()}
	require.Error(t, d.Commit(ctx))
	require.NoError(t, d.Close(ctx))
	info, err := c.msg.FetchFolderInfo(ctx, first.ID, folder.FolderINBOX, messageusecase.InfoOpts{ReturnMaxUID: true})
	require.NoError(t, err)
	fetched, err := c.msg.Fetch(ctx, first.ID, info.Folder.ID, folder.Range{Values: []uint32{info.MaxUID}}, 0, false, message.PartialMsgFull)
	require.NoError(t, err)
	require.Len(t, fetched, 1)
	var contents string
	for _, part := range fetched[0].Msg.Parts {
		if part.ExternalBlobID == "" {
			continue
		}
		var data bytes.Buffer
		require.NoError(t, c.msg.WritePart(ctx, &fetched[0].Msg, part.Path, &data, messageusecase.WriteOptions{Specifier: messageusecase.PartMIME | messageusecase.PartBody}))
		contents += data.String()
	}
	require.Contains(t, contents, strings.Repeat("u", 20000))
	require.Contains(t, contents, strings.Repeat("d", 20000))
	for _, id := range []string{uniqueID, sharedID} {
		r, err := blobs.Open(ctx, id)
		require.NoError(t, err)
		require.NoError(t, r.Close())
	}
	release, err := locks.Lock(ctx, sharedID)
	require.NoError(t, err)
	require.NoError(t, release())

	aborted, err := c.StartDelivery(ctx, "aborted")
	require.NoError(t, err)
	require.NoError(t, aborted.AddRcpt(ctx, "first", RcptOpts{}))
	require.NoError(t, aborted.PrepareBody(ctx, int64(len(raw)), strings.NewReader(raw)))
	var abortedUnique string
	for _, part := range aborted.msg.Message.Parts {
		if part.ExternalID != "" && !part.Deduped {
			abortedUnique = part.ExternalID
		}
	}
	require.NotEmpty(t, abortedUnique)
	require.NoError(t, aborted.Close(ctx))
	_, err = blobs.Open(ctx, abortedUnique)
	require.Error(t, err)
	reader, err := blobs.Open(ctx, sharedID)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	release, err = locks.Lock(ctx, sharedID)
	require.NoError(t, err)
	require.NoError(t, release())
}

func TestDelivery_PrepareAfterCloseRejected(t *testing.T) {
	ctx := context.Background()
	c, _ := initTestContainer(t)
	_, err := c.acct.Create(ctx, "closed")
	require.NoError(t, err)
	d, err := c.StartDelivery(ctx, "closed")
	require.NoError(t, err)
	require.NoError(t, d.AddRcpt(ctx, "closed", RcptOpts{}))
	require.NoError(t, d.Close(ctx))
	require.Error(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))
}

func TestDeliverySimple(t *testing.T) {
	ctx := context.Background()

	c, _ := initTestContainer(t)

	acct1, err := c.acct.Create(ctx, "test_account1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.folder.Create(ctx, acct1.ID, "Spam", folder.RoleJunk, false)
	if err != nil {
		t.Fatal(err)
	}

	acct2, err := c.acct.Create(ctx, "test_account2")
	if err != nil {
		t.Fatal(err)
	}

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err, "StartDelivery failed")

	d.SetFlags([]string{"custom_flag"})
	require.NoError(t, d.AddRcpt(ctx, "test_account1", RcptOpts{}))
	require.NoError(t, d.AddRcpt(ctx, "test_account2", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))
	require.NoError(t, d.Commit(ctx))

	require.NoError(t, d.Close(ctx), "Close after Commit must not fail")

	for _, acct := range []*account.Account{acct1, acct2} {
		foldData, err := c.msg.FetchFolderInfo(ctx, acct.ID, folder.FolderINBOX, messageusecase.InfoOpts{
			ReturnMaxUID: true,
			CountMsgs:    true,
		})
		require.NoError(t, err)
		require.EqualValues(t, foldData.Msgs, 1)

		msg, err := c.msg.Fetch(ctx, acct.ID, foldData.Folder.ID, folder.Range{
			Values: []uint32{foldData.MaxUID},
		}, folder.ModSeq(0), false, message.PartialMsgFull)
		assert.NoError(t, err)
		assert.NotNil(t, msg)
		require.Len(t, msg, 1)

		assert.Equal(t, msg[0].Msg.Flags, []string{"custom_flag"})
		assert.Equal(t, msg[0].Msg.Meta["delivery_id"], "DELIVERY_ID")

		var buf bytes.Buffer
		require.NoError(t, c.msg.WritePart(
			ctx, &msg[0].Msg, msg[0].Msg.Parts[0].Path,
			&buf, messageusecase.WriteOptions{
				Specifier: messageusecase.PartDefault,
			},
		))
		assert.Equal(t, buf.String(), testMessageNoCT)
	}
}

func TestDeliveryRole(t *testing.T) {
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	c, _ := initTestContainer(t)

	acct1, err := c.acct.Create(ctx, "test_account1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.folder.Create(ctx, acct1.ID, "Spam", folder.RoleJunk, false)
	if err != nil {
		t.Fatal(err)
	}

	acct2, err := c.acct.Create(ctx, "test_account2")
	if err != nil {
		t.Fatal(err)
	}

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err, "StartDelivery failed")

	d.SetFlags([]string{"custom_flag"})
	require.NoError(t, d.AddRcpt(ctx, "test_account1", RcptOpts{}))
	require.NoError(t, d.AddRcpt(ctx, "test_account2", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleJunk, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))
	require.NoError(t, d.Commit(ctx))

	assert.NoError(t, d.Close(ctx), "Close after Commit must not fail")

	checkMsg := func(acct *account.Account, foldData *messageusecase.FolderInfo) {
		msg, err := c.msg.Fetch(ctx, acct.ID, foldData.Folder.ID, folder.Range{
			Values: []uint32{foldData.MaxUID},
		}, folder.ModSeq(0), false, message.PartialMsgFull)
		require.NoError(t, err)
		assert.NotNil(t, msg)
		assert.Len(t, msg, 1)

		assert.Equal(t, msg[0].Msg.Flags, []string{"custom_flag"})
		assert.Equal(t, msg[0].Msg.Meta["delivery_id"], "DELIVERY_ID")

		var buf bytes.Buffer
		require.NoError(t, c.msg.WritePart(
			ctx, &msg[0].Msg, msg[0].Msg.Parts[0].Path,
			&buf, messageusecase.WriteOptions{
				Specifier: messageusecase.PartDefault,
			},
		))
		assert.Equal(t, buf.String(), testMessageNoCT)
	}

	fold1Data, err := c.msg.FetchFolderInfo(ctx, acct1.ID, "Spam", messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, fold1Data.Msgs, 1)
	checkMsg(acct1, &fold1Data)

	// No RoleJunk folder available, fallback to Inbox.
	fold2Data, err := c.msg.FetchFolderInfo(ctx, acct2.ID, folder.FolderINBOX, messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, fold2Data.Msgs, 1)
	checkMsg(acct2, &fold2Data)
}

func TestDeliveryRcptOverride(t *testing.T) {
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	c, _ := initTestContainer(t)

	acct1, err := c.acct.Create(ctx, "test_account1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.folder.Create(ctx, acct1.ID, "Spam", folder.RoleJunk, false)
	if err != nil {
		t.Fatal(err)
	}

	acct2, err := c.acct.Create(ctx, "test_account2")
	if err != nil {
		t.Fatal(err)
	}

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err, "StartDelivery failed")

	d.SetFlags([]string{"custom_flag"})
	require.NoError(t, d.AddRcpt(ctx, "test_account1", RcptOpts{}))
	require.NoError(t, d.AddRcpt(ctx, "test_account2", RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleJunk, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))
	require.NoError(t, d.Commit(ctx))

	assert.NoError(t, d.Close(ctx), "Close after Commit must not fail")

	checkMsg := func(acct *account.Account, foldData *messageusecase.FolderInfo) {
		msg, err := c.msg.Fetch(ctx, acct.ID, foldData.Folder.ID, folder.Range{
			Values: []uint32{foldData.MaxUID},
		}, folder.ModSeq(0), false, message.PartialMsgFull)
		require.NoError(t, err)
		assert.NotNil(t, msg)
		assert.Len(t, msg, 1)

		assert.Equal(t, msg[0].Msg.Flags, []string{"custom_flag"})
		assert.Equal(t, msg[0].Msg.Meta["delivery_id"], "DELIVERY_ID")

		var buf bytes.Buffer
		require.NoError(t, c.msg.WritePart(
			ctx, &msg[0].Msg, msg[0].Msg.Parts[0].Path,
			&buf, messageusecase.WriteOptions{
				Specifier: messageusecase.PartDefault,
			},
		))
		assert.Equal(t, buf.String(), testMessageNoCT)
	}

	fold1Data, err := c.msg.FetchFolderInfo(ctx, acct1.ID, "Spam", messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, fold1Data.Msgs, 1)
	checkMsg(acct1, &fold1Data)

	// No RoleJunk folder available, fallback to Inbox.
	fold2Data, err := c.msg.FetchFolderInfo(ctx, acct2.ID, folder.FolderINBOX, messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, fold2Data.Msgs, 1)
	checkMsg(acct2, &fold2Data)
}

func TestDeliveryAdditionalPremable(t *testing.T) {
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	c, _ := initTestContainer(t)

	acct1, err := c.acct.Create(ctx, "test_account1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.folder.Create(ctx, acct1.ID, "Spam", folder.RoleJunk, false)
	if err != nil {
		t.Fatal(err)
	}

	acct2, err := c.acct.Create(ctx, "test_account2")
	if err != nil {
		t.Fatal(err)
	}

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err, "StartDelivery failed")

	d.SetFlags([]string{"custom_flag"})
	require.NoError(t, d.AddRcpt(ctx, "test_account1", RcptOpts{
		AdditionalPremable: []byte("X-Delivered-To: test_account1\r\n"),
	}))
	require.NoError(t, d.AddRcpt(ctx, "test_account2", RcptOpts{
		AdditionalPremable: []byte("X-Delivered-To: test_account2\r\n"),
	}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleJunk, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))
	require.NoError(t, d.Commit(ctx))

	checkMsg := func(acct *account.Account, foldData *messageusecase.FolderInfo) {
		t.Helper()

		msg, err := c.msg.Fetch(ctx, acct.ID, foldData.Folder.ID, folder.Range{
			Values: []uint32{foldData.MaxUID},
		}, folder.ModSeq(0), false, message.PartialMsgFull)
		require.NoError(t, err)
		assert.NotNil(t, msg)
		assert.Len(t, msg, 1)

		assert.Equal(t, msg[0].Msg.Flags, []string{"custom_flag"})
		assert.Equal(t, msg[0].Msg.Meta["delivery_id"], "DELIVERY_ID")

		var buf bytes.Buffer
		require.NoError(t, c.msg.WritePart(
			ctx, &msg[0].Msg, msg[0].Msg.Parts[0].Path,
			&buf, messageusecase.WriteOptions{
				Specifier: messageusecase.PartDefault,
			},
		))
		assert.Equal(t, buf.String(), "X-Delivered-To: "+acct.Name+"\r\n"+testMessageNoCT)
	}

	fold1Data, err := c.msg.FetchFolderInfo(ctx, acct1.ID, "Spam", messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, fold1Data.Msgs, 1)
	checkMsg(acct1, &fold1Data)

	// No RoleJunk folder available, fallback to Inbox.
	fold2Data, err := c.msg.FetchFolderInfo(ctx, acct2.ID, folder.FolderINBOX, messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, fold2Data.Msgs, 1)
	checkMsg(acct2, &fold2Data)
}

// TestDeliveryAdditionalPremableCompressed is the same delivery script with part
// compression on. It also pins the per-recipient restore: with three recipients
// and distinct preambles, each must fetch its own preamble exactly once, which a
// shared Content pointer or a non-cloned blob snapshot would break by
// compounding the accounting and re-prepending earlier preambles.
func TestDeliveryAdditionalPremableCompressed(t *testing.T) {
	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	c, _, _ := initTestContainerCfg(t, messageusecase.Config{
		Compress: compress.Config{Algorithm: compress.AlgorithmZstd},
	})

	names := []string{"test_account1", "test_account2", "test_account3"}
	var accts []*account.Account
	for _, name := range names {
		acct, err := c.acct.Create(ctx, name)
		require.NoError(t, err)
		accts = append(accts, acct)
	}
	// A recipient without a preamble, placed after recipients that have one:
	// it must receive the message unchanged, not inherit a predecessor's
	// preamble through the shared Parts backing array.
	plainAcct, err := c.acct.Create(ctx, "test_account_no_preamble")
	require.NoError(t, err)

	d, err := c.StartDelivery(ctx, "DELIVERY_ID")
	require.NoError(t, err, "StartDelivery failed")

	d.SetFlags([]string{"custom_flag"})
	for _, name := range names {
		require.NoError(t, d.AddRcpt(ctx, name, RcptOpts{
			AdditionalPremable: []byte("X-Delivered-To: " + name + "\r\n"),
		}))
	}
	require.NoError(t, d.AddRcpt(ctx, plainAcct.Name, RcptOpts{}))
	require.NoError(t, d.SelectFolders(ctx, folder.RoleInbox, nil))
	require.NoError(t, d.PrepareBody(ctx, int64(len(testMessageNoCT)), strings.NewReader(testMessageNoCT)))

	storedRoot := d.msg.Message.Parts[0]
	require.Empty(t, storedRoot.ExternalID,
		"testMessageNoCT is below InlineMaxPartSize, so its single part stays inline")
	require.Equal(t, compress.Info{Algorithm: compress.AlgorithmZstd}, storedRoot.Compression,
		"precondition: part 0 is stored compressed")
	// The preamble is one header line on top of the original header. If the
	// per-recipient Content copy is dropped, every recipient's accounting grows
	// on the previous one's and the stored numbers compound.
	baseHeaderSize := storedRoot.Content.HeaderSize
	baseHeaderLines := storedRoot.Content.HeaderLines

	require.NoError(t, d.Commit(ctx))

	for _, acct := range accts {
		t.Run(acct.Name, func(t *testing.T) {
			info, err := c.msg.FetchFolderInfo(ctx, acct.ID, folder.FolderINBOX, messageusecase.InfoOpts{
				ReturnMaxUID: true,
				CountMsgs:    true,
			})
			require.NoError(t, err)
			require.EqualValues(t, 1, info.Msgs)

			fetched, err := c.msg.Fetch(ctx, acct.ID, info.Folder.ID, folder.Range{
				Values: []uint32{info.MaxUID},
			}, folder.ModSeq(0), false, message.PartialMsgFull)
			require.NoError(t, err)
			require.Len(t, fetched, 1)

			assert.Equal(t, []string{"custom_flag"}, fetched[0].Msg.Flags)
			assert.Equal(t, "DELIVERY_ID", fetched[0].Msg.Meta["delivery_id"])

			ownPreamble := []byte("X-Delivered-To: " + acct.Name + "\r\n")
			root := thePartOf(t, &fetched[0].Msg, fetched[0].Msg.Parts[0].Path)
			require.Equal(t, baseHeaderSize+uint32(len(ownPreamble)), root.Content.HeaderSize,
				"each recipient's header size grows by exactly its own preamble")
			require.Equal(t, baseHeaderLines+int64(strings.Count(string(ownPreamble), "\n")), root.Content.HeaderLines,
				"each recipient's header line count grows by exactly its own preamble")

			var buf bytes.Buffer
			require.NoError(t, c.msg.WritePart(
				ctx, &fetched[0].Msg, fetched[0].Msg.Parts[0].Path,
				&buf, messageusecase.WriteOptions{Specifier: messageusecase.PartDefault},
			))
			require.Equal(t, "X-Delivered-To: "+acct.Name+"\r\n"+testMessageNoCT, buf.String(),
				"each recipient must read its own preamble exactly once")
		})
	}

	t.Run(plainAcct.Name, func(t *testing.T) {
		info, err := c.msg.FetchFolderInfo(ctx, plainAcct.ID, folder.FolderINBOX, messageusecase.InfoOpts{
			ReturnMaxUID: true,
			CountMsgs:    true,
		})
		require.NoError(t, err)
		require.EqualValues(t, 1, info.Msgs)

		fetched, err := c.msg.Fetch(ctx, plainAcct.ID, info.Folder.ID, folder.Range{
			Values: []uint32{info.MaxUID},
		}, folder.ModSeq(0), false, message.PartialMsgFull)
		require.NoError(t, err)
		require.Len(t, fetched, 1)

		root := thePartOf(t, &fetched[0].Msg, fetched[0].Msg.Parts[0].Path)
		require.Equal(t, baseHeaderSize, root.Content.HeaderSize,
			"a recipient without a preamble must not inherit a predecessor's accounting")
		require.Equal(t, baseHeaderLines, root.Content.HeaderLines)

		var buf bytes.Buffer
		require.NoError(t, c.msg.WritePart(
			ctx, &fetched[0].Msg, fetched[0].Msg.Parts[0].Path,
			&buf, messageusecase.WriteOptions{Specifier: messageusecase.PartDefault},
		))
		require.Equal(t, testMessageNoCT, buf.String(),
			"a recipient without a preamble must receive the message unchanged")
	})
}

// TestDeliveryAbortKeepsSharedDedupBlob pins that the per-recipient preamble
// rewrite does not turn a shared content-addressed blob into a private one.
//
// PrependPartInline's encoded branch rebuilds the part inline and clears
// Deduped. Because Parts shares its backing array with the prepared message, an
// unrestored Deduped leaves every later recipient of the same delivery believing
// the restored ExternalID is private. If the delivery commits nothing, cleanup
// then deletes a blob other accounts still reference.
func TestDeliveryAbortKeepsSharedDedupBlob(t *testing.T) {
	ctx := context.Background()

	// Compression is required to reach the rewrite: the verbatim branch never
	// touches Deduped, so the defect only exists on a re-encoded part.
	c, blobs, repos := initTestContainerCfg(t, messageusecase.Config{
		Deduplicate: dedup.DefaultConfig(true),
		Compress:    compress.Config{Algorithm: compress.AlgorithmZstd},
	})

	body := make([]byte, 24<<10)
	_, err := rand.Read(body)
	require.NoError(t, err)
	raw := "From: sender@example.com\r\n" +
		"To: victim@example.com\r\n" +
		"Subject: shared\r\n" +
		"Content-Disposition: attachment; filename=shared.bin\r\n" +
		"\r\n" + string(body)

	victim, err := c.acct.Create(ctx, "victim")
	require.NoError(t, err)
	sender, err := c.acct.Create(ctx, "sender")
	require.NoError(t, err)

	// Deliver to the victim first and let it commit. The blob this stores is
	// content-addressed, so the aborted delivery below stages the same name.
	seed, err := c.StartDelivery(ctx, "seed")
	require.NoError(t, err)
	require.NoError(t, seed.AddRcpt(ctx, victim.Name, RcptOpts{}))
	require.NoError(t, seed.SelectFolders(ctx, folder.RoleInbox, nil))
	require.NoError(t, seed.PrepareBody(ctx, int64(len(raw)), strings.NewReader(raw)))

	seedRoot := seed.msg.Message.Parts[0]
	require.NotEmpty(t, seedRoot.ExternalID, "precondition: the 24 KiB root is stored externally")
	require.True(t, seedRoot.Deduped, "precondition: the root is deduplicated")
	require.Contains(t, blobs.Blobs, seedRoot.ExternalID, "precondition: the shared blob exists")
	sharedID := seedRoot.ExternalID

	require.NoError(t, seed.Commit(ctx))

	// Fail both recipients, so the prepared parts are released rather than
	// adopted by a stored message.
	limit := uint32(1024)
	require.NoError(t, repos.Quota().UpdateAccountQuota(ctx, sender.ID, &quota.Quota{
		MaxMessageSize: &limit,
	}))

	aborted, err := c.StartDelivery(ctx, "aborted")
	require.NoError(t, err)
	require.NoError(t, aborted.AddRcpt(ctx, sender.Name, RcptOpts{
		AdditionalPremable: []byte("X-Delivered-To: sender\r\n"),
	}))
	require.NoError(t, aborted.AddRcpt(ctx, sender.Name, RcptOpts{}))
	require.NoError(t, aborted.SelectFolders(ctx, folder.RoleInbox, nil))
	require.NoError(t, aborted.PrepareBody(ctx, int64(len(raw)), strings.NewReader(raw)))

	// Same content, same name: that is what makes the abort destructive.
	require.Equal(t, sharedID, aborted.msg.Message.Parts[0].ExternalID,
		"precondition: both deliveries stage the same content-addressed name")

	require.ErrorIs(t, aborted.Commit(ctx), ErrMessageTooLarge)

	// The victim's message must still be readable byte for byte. Without the
	// Deduped restore the abort deletes the shared blob and this fails to open
	// it.
	info, err := c.msg.FetchFolderInfo(ctx, victim.ID, folder.FolderINBOX, messageusecase.InfoOpts{
		ReturnMaxUID: true,
		CountMsgs:    true,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, info.Msgs)

	fetched, err := c.msg.Fetch(ctx, victim.ID, info.Folder.ID, folder.Range{
		Values: []uint32{info.MaxUID},
	}, 0, false, message.PartialMsgFull)
	require.NoError(t, err)
	require.Len(t, fetched, 1)

	var buf bytes.Buffer
	require.NoError(t, c.msg.WritePart(ctx, &fetched[0].Msg, fetched[0].Msg.Parts[0].Path, &buf,
		messageusecase.WriteOptions{Specifier: messageusecase.PartDefault}),
		"the aborted delivery must not delete the shared blob")
	require.Equal(t, raw, buf.String(), "the victim's message must be unchanged")
}

// thePartOf returns msg's part at path for assertions on what was committed.
func thePartOf(t *testing.T, msg *message.Msg, path message.Path) *message.Part {
	t.Helper()

	for i := range msg.Parts {
		if msg.Parts[i].Path.Equals(path) {
			return &msg.Parts[i]
		}
	}
	require.FailNow(t, "message has no part at the given path")
	return nil
}
