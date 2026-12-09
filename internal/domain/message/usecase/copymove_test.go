package messageusecase

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
	"github.com/stretchr/testify/require"
)

type gatedCopyRepos struct {
	repos.Container
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (r *gatedCopyRepos) Tx(ctx context.Context, opts *repos.TxOptions, fn func(context.Context, repos.Repos) error) error {
	r.once.Do(func() { close(r.entered) })
	select {
	case <-r.resume:
		return r.Container.Tx(ctx, opts, fn)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestCopyMoveCleanupAfterSourceRead(t *testing.T) {
	for _, operation := range []string{"copy", "move"} {
		for _, enabled := range []bool{false, true} {
			name := operation + "/unique"
			if enabled {
				name = operation + "/dedup"
			}
			t.Run(name, func(t *testing.T) {
				env := newDedupEnv(t)
				uc := env.usecase(dedup.DefaultConfig(enabled))
				acct := env.newAccount("copy_cleanup")
				body := strings.Repeat("z", 20000)
				original := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
				id := externalPart(t, original).ExternalBlobID
				_, err := env.folders().Create(env.ctx, acct.ID, "target", folder.RoleNone, false)
				require.NoError(t, err)
				source, err := env.container.Folder().GetByPath(env.ctx, acct.ID, folder.FolderINBOX)
				require.NoError(t, err)
				target, err := env.container.Folder().GetByPath(env.ctx, acct.ID, "target")
				require.NoError(t, err)
				gate := &gatedCopyRepos{Container: env.container, entered: make(chan struct{}), resume: make(chan struct{})}
				copyUC := uc
				copyUC.repos = gate
				ctx, cancel := context.WithTimeout(env.ctx, 10*time.Second)
				var once sync.Once
				release := func() { once.Do(func() { close(gate.resume) }) }
				type result struct {
					data *CopyData
					err  error
				}
				done := make(chan result, 1)
				go func() {
					var data *CopyData
					var err error
					if operation == "copy" {
						data, err = copyUC.Copy(ctx, acct.ID, folder.Range{}, source.ID, "target")
					} else {
						data, err = copyUC.Move(ctx, acct.ID, folder.Range{}, source.ID, "target", false)
					}
					done <- result{data, err}
				}()
				finished := false
				t.Cleanup(func() {
					release()
					cancel()
					if !finished {
						<-done
					}
				})
				select {
				case <-gate.entered:
				case <-ctx.Done():
					t.Fatal("copy/move did not reach transaction gate")
				}
				_, err = uc.DeleteByIDs(env.ctx, acct.ID, source.ID, []uuid.UUID{original.ID})
				require.NoError(t, err)
				expireEntry(t, env, source.ID, original.ID)
				require.NoError(t, uc.CleanDeleted(env.ctx, acct.ID, source.ID))
				_, err = env.blobs.Open(env.ctx, id)
				require.ErrorIs(t, err, blob.ErrNotFound, "cleanup must actually unlink the source blob")
				release()
				var outcome result
				select {
				case outcome = <-done:
					finished = true
				case <-ctx.Done():
					t.Fatal("copy/move did not finish")
				}
				entries, err := env.container.Folder().GetEntryByRange(env.ctx, target.ID, folder.Range{}, false)
				require.NoError(t, err)
				if outcome.err != nil {
					require.Equal(t, "move", operation, "COPY must skip a removed source rather than fail")
					require.ErrorIs(t, outcome.err, folder.ErrDanglingEntry)
					require.Empty(t, entries, "a failed operation must not commit a target")
				} else {
					require.NotNil(t, outcome.data)
					require.Len(t, outcome.data.TargetEntries, len(entries))
				}
				for _, entry := range entries {
					copied := reloadMessage(t, uc, entry.MsgID)
					contents, err := tryWritePartBody(uc, copied, externalPart(t, copied).Path)
					require.NoError(t, err, "successful target must not reference the removed blob")
					require.Contains(t, contents, body)
				}
			})
		}
	}
}

func TestCopySkipsMissingSourcesAndPreservesPairs(t *testing.T) {
	env := newDedupEnv(t)
	uc := env.usecase(dedup.DefaultConfig(true))
	acct := env.newAccount("copy_partial_cleanup")
	var originals []uuid.UUID
	for _, value := range []string{"a", "b", "c"} {
		msg := createTestMessageWithAttachment(t, uc, acct, "a.txt", strings.Repeat(value, 20000))
		originals = append(originals, msg.ID)
	}
	_, err := env.folders().Create(env.ctx, acct.ID, "target", folder.RoleNone, false)
	require.NoError(t, err)
	source, err := env.container.Folder().GetByPath(env.ctx, acct.ID, folder.FolderINBOX)
	require.NoError(t, err)
	gate := &gatedCopyRepos{Container: env.container, entered: make(chan struct{}), resume: make(chan struct{})}
	copyUC := uc
	copyUC.repos = gate
	ctx, cancel := context.WithTimeout(env.ctx, 10*time.Second)
	var once sync.Once
	release := func() { once.Do(func() { close(gate.resume) }) }
	type result struct {
		data *CopyData
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := copyUC.Copy(ctx, acct.ID, folder.Range{}, source.ID, "target")
		done <- result{data, err}
	}()
	finished := false
	t.Cleanup(func() {
		release()
		cancel()
		if !finished {
			<-done
		}
	})
	select {
	case <-gate.entered:
	case <-ctx.Done():
		t.Fatal("copy did not reach transaction gate")
	}
	_, err = uc.DeleteByIDs(env.ctx, acct.ID, source.ID, []uuid.UUID{originals[0], originals[2]})
	require.NoError(t, err)
	expireEntry(t, env, source.ID, originals[0])
	expireEntry(t, env, source.ID, originals[2])
	require.NoError(t, uc.CleanDeleted(env.ctx, acct.ID, source.ID))
	release()
	var outcome result
	select {
	case outcome = <-done:
		finished = true
	case <-ctx.Done():
		t.Fatal("copy did not finish")
	}
	require.NoError(t, outcome.err)
	require.Len(t, outcome.data.SourceEntries, 1)
	require.Len(t, outcome.data.TargetEntries, 1)
	require.Equal(t, originals[1], outcome.data.SourceEntries[0].MsgID)
	copy := reloadMessage(t, uc, outcome.data.TargetEntries[0].MsgID)
	require.Contains(t, writePartBody(t, uc, copy, externalPart(t, copy).Path), strings.Repeat("b", 20000))
}

type gatedCopyReadRepos struct {
	repos.Container
	entered chan struct{}
	resume  chan struct{}
}

func (r gatedCopyReadRepos) Tx(ctx context.Context, opts *repos.TxOptions, fn func(context.Context, repos.Repos) error) error {
	return r.Container.Tx(ctx, opts, func(ctx context.Context, tx repos.Repos) error {
		return fn(ctx, gatedCopyReadTx{Repos: tx, entered: r.entered, resume: r.resume})
	})
}

type gatedCopyReadTx struct {
	repos.Repos
	entered chan struct{}
	resume  chan struct{}
}

func (r gatedCopyReadTx) Message() message.Repo {
	return gatedCopyReadMessage{Repo: r.Repos.Message(), entered: r.entered, resume: r.resume}
}

type gatedCopyReadMessage struct {
	message.Repo
	entered chan struct{}
	resume  chan struct{}
}

func (r gatedCopyReadMessage) GetByIDs(ctx context.Context, modSeqGt folder.ModSeq, partial message.PartialMsgMask, ids ...uuid.UUID) ([]message.Msg, error) {
	msgs, err := r.Repo.GetByIDs(ctx, modSeqGt, partial, ids...)
	if err != nil {
		return nil, err
	}
	close(r.entered)
	select {
	case <-r.resume:
		return msgs, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestCopyTransactionPreventsCleanupAfterSourceRead(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := "unique"
		if enabled {
			name = "dedup"
		}
		t.Run(name, func(t *testing.T) {
			env := newDedupEnv(t)
			uc := env.usecase(dedup.DefaultConfig(enabled))
			acct := env.newAccount("copy_first")
			body := strings.Repeat("q", 20000)
			orig := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
			_, err := env.folders().Create(env.ctx, acct.ID, "target", folder.RoleNone, false)
			require.NoError(t, err)
			source, err := env.container.Folder().GetByPath(env.ctx, acct.ID, folder.FolderINBOX)
			require.NoError(t, err)
			gate := gatedCopyReadRepos{Container: env.container, entered: make(chan struct{}), resume: make(chan struct{})}
			copyUC := uc
			copyUC.repos = gate
			ctx, cancel := context.WithTimeout(env.ctx, 10*time.Second)
			var once sync.Once
			release := func() { once.Do(func() { close(gate.resume) }) }
			type result struct {
				data *CopyData
				err  error
			}
			copied := make(chan result, 1)
			go func() {
				data, err := copyUC.Copy(ctx, acct.ID, folder.Range{}, source.ID, "target")
				copied <- result{data, err}
			}()
			var copyFinished, cleanupStarted, cleanupFinished bool
			cleaned := make(chan error, 1)
			t.Cleanup(func() {
				release()
				cancel()
				if !copyFinished {
					<-copied
				}
				if cleanupStarted && !cleanupFinished {
					<-cleaned
				}
			})
			select {
			case <-gate.entered:
			case <-ctx.Done():
				t.Fatal("copy did not read source inside transaction")
			}
			started := make(chan struct{})
			cleanupStarted = true
			go func() {
				close(started)
				_, _, _, err := uc.deleteMessagesWithBlobs(ctx, []uuid.UUID{orig.ID})
				cleaned <- err
			}()
			<-started
			release()
			var outcome result
			select {
			case outcome = <-copied:
				copyFinished = true
			case <-ctx.Done():
				t.Fatal("copy did not finish")
			}
			require.NoError(t, outcome.err)
			require.Len(t, outcome.data.TargetEntries, 1)
			select {
			case err := <-cleaned:
				cleanupFinished = true
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("cleanup did not finish")
			}
			msg := reloadMessage(t, uc, outcome.data.TargetEntries[0].MsgID)
			require.Contains(t, writePartBody(t, uc, msg, externalPart(t, msg).Path), body)
		})
	}
}

func TestMoveDestinationSurvivesExpiredSourceCleanup(t *testing.T) {
	env := newDedupEnv(t)
	uc := env.usecase(dedup.DefaultConfig(true))
	acct := env.newAccount("move_expired_source")
	body := strings.Repeat("m", 20000)
	orig := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
	_, err := env.folders().Create(env.ctx, acct.ID, "target", folder.RoleNone, false)
	require.NoError(t, err)
	source, err := env.container.Folder().GetByPath(env.ctx, acct.ID, folder.FolderINBOX)
	require.NoError(t, err)
	result, err := uc.Move(env.ctx, acct.ID, folder.Range{}, source.ID, "target", false)
	require.NoError(t, err)
	require.Len(t, result.TargetEntries, 1)
	expireEntry(t, env, source.ID, orig.ID)
	require.NoError(t, uc.CleanDeleted(env.ctx, acct.ID, source.ID))
	for i := 0; i < 2; i++ {
		entries, err := env.container.Folder().DeletedEntries(env.ctx, source.ID, time.Now(), 100)
		require.NoError(t, err)
		require.Empty(t, entries, "processed expired entries must not be reselected")
		require.NoError(t, uc.CleanDeleted(env.ctx, acct.ID, source.ID))
	}
	reader, err := env.blobs.Open(env.ctx, externalPart(t, orig).ExternalBlobID)
	require.NoError(t, err, "cleanup of the moved-from entry must not unlink the live destination blob")
	require.NoError(t, reader.Close())
	msg := reloadMessage(t, uc, result.TargetEntries[0].MsgID)
	require.Contains(t, writePartBody(t, uc, msg, externalPart(t, msg).Path), body)
}

func TestMoveConcurrentWithExpiredCleanup(t *testing.T) {
	env := newDedupEnv(t)
	uc := env.usecase(dedup.DefaultConfig(true))
	acct := env.newAccount("move_cleanup_concurrent")
	body := strings.Repeat("m", 20000)
	orig := createTestMessageWithAttachment(t, uc, acct, "a.txt", body)
	for _, path := range []string{"one", "two"} {
		_, err := env.folders().Create(env.ctx, acct.ID, path, folder.RoleNone, false)
		require.NoError(t, err)
	}
	source, err := env.container.Folder().GetByPath(env.ctx, acct.ID, folder.FolderINBOX)
	require.NoError(t, err)
	firstMove, err := uc.Move(env.ctx, acct.ID, folder.Range{}, source.ID, "one", false)
	require.NoError(t, err)
	expireEntry(t, env, source.ID, orig.ID)
	gate := &gatedCopyRepos{Container: env.container, entered: make(chan struct{}), resume: make(chan struct{})}
	cleaner := uc
	// Covers CleanDeleted's purge Tx only: the gc.DeleteUnreferencedBlobs claim
	// Tx reads gc.repos, which New bound to the original container, so it stays
	// ungated. No assertion here depends on it.
	cleaner.repos = gate
	ctx, cancel := context.WithTimeout(env.ctx, 10*time.Second)
	var once sync.Once
	release := func() { once.Do(func() { close(gate.resume) }) }
	done := make(chan error, 1)
	go func() { done <- cleaner.CleanDeleted(ctx, acct.ID, source.ID) }()
	finished := false
	t.Cleanup(func() {
		release()
		cancel()
		if !finished {
			<-done
		}
	})
	select {
	case <-gate.entered:
	case <-ctx.Done():
		t.Fatal("cleanup did not reach transaction gate")
	}
	secondMove, err := uc.Move(env.ctx, acct.ID, folder.Range{}, firstMove.Target.ID, "two", false)
	require.NoError(t, err)
	require.Len(t, secondMove.TargetEntries, 1)
	release()
	select {
	case err := <-done:
		finished = true
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("cleanup did not finish")
	}
	got := reloadMessage(t, uc, secondMove.TargetEntries[0].MsgID)
	require.Contains(t, writePartBody(t, uc, got, externalPart(t, got).Path), body)
}
