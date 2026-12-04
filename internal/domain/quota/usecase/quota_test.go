package quotausecase_test

import (
	"context"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	quotausecase "github.com/foxcpp/maddy-storage/internal/domain/quota/usecase"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

type fixture struct {
	ctx   context.Context
	uc    *quotausecase.Usecase
	cfg   quotausecase.Config
	acct  *account.Account
	repos interface {
		Quota() quota.Repo
	}
}

func newFixture(t *testing.T, cfg quotausecase.Config) *fixture {
	t.Helper()

	ctx := t.Context()
	ctx = contextlib.WithLogger(ctx, zaptest.NewLogger(t))

	db, container := testrepos.New(t)
	t.Cleanup(func() { _ = db.Close() })

	acct, err := account.NewAccount("quota-usecase")
	require.NoError(t, err)
	require.NoError(t, container.Account().Create(ctx, acct))

	return &fixture{
		ctx:   ctx,
		uc:    quotausecase.New(cfg, container),
		cfg:   cfg,
		acct:  acct,
		repos: container,
	}
}

func testConfig() quotausecase.Config {
	return quotausecase.Config{
		Default: quota.EffectiveQuota{MaxMessageSize: 1000, MaxMessagesCount: 10, MaxStorageBytes: 5000},
	}
}

func TestQuotaUsecaseSetAndGet(t *testing.T) {
	f := newFixture(t, testConfig())

	count := uint32(5)
	require.NoError(t, f.uc.SetMaxMessageCount(f.ctx, f.acct.ID, &count))

	got, err := f.uc.GetAccountQuota(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, &count, got.MaxMessagesCount)
	require.Nil(t, got.MaxMessageSize)
	require.Nil(t, got.MaxStorageBytes)
}

func TestQuotaUsecaseSetOtherFields(t *testing.T) {
	f := newFixture(t, testConfig())

	size, bytes := uint32(2048), uint64(8192)
	require.NoError(t, f.uc.SetMaxMessageSize(f.ctx, f.acct.ID, &size))
	require.NoError(t, f.uc.SetMaxStorageBytes(f.ctx, f.acct.ID, &bytes))

	got, err := f.uc.GetAccountQuota(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, &size, got.MaxMessageSize)
	require.Equal(t, &bytes, got.MaxStorageBytes)
}

func TestQuotaUsecaseSetNilClears(t *testing.T) {
	f := newFixture(t, testConfig())

	count := uint32(5)
	require.NoError(t, f.uc.SetMaxMessageCount(f.ctx, f.acct.ID, &count))
	require.NoError(t, f.uc.SetMaxMessageCount(f.ctx, f.acct.ID, nil))

	got, err := f.uc.GetAccountQuota(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Nil(t, got.MaxMessagesCount)
}

func TestQuotaUsecaseSetPreservesOtherOverrides(t *testing.T) {
	f := newFixture(t, testConfig())

	count, bytes := uint32(5), uint64(100)
	require.NoError(t, f.uc.SetMaxMessageCount(f.ctx, f.acct.ID, &count))
	require.NoError(t, f.uc.SetMaxStorageBytes(f.ctx, f.acct.ID, &bytes))

	newCount := uint32(7)
	require.NoError(t, f.uc.SetMaxMessageCount(f.ctx, f.acct.ID, &newCount))

	got, err := f.uc.GetAccountQuota(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, &newCount, got.MaxMessagesCount)
	require.Equal(t, &bytes, got.MaxStorageBytes, "an unrelated override must survive")
}

func TestQuotaUsecaseGettersApplyDefaults(t *testing.T) {
	f := newFixture(t, testConfig())

	eff, err := f.uc.GetQuotaAtFolder(f.ctx, f.acct.ID, "INBOX")
	require.NoError(t, err)
	require.Equal(t, f.cfg.Default, *eff)
}

func TestQuotaUsecaseGettersApplyOverrides(t *testing.T) {
	f := newFixture(t, testConfig())

	count := uint32(3)
	require.NoError(t, f.uc.SetMaxMessageCount(f.ctx, f.acct.ID, &count))

	eff, err := f.uc.GetQuotaAtFolder(f.ctx, f.acct.ID, "INBOX")
	require.NoError(t, err)
	require.Equal(t, uint32(3), eff.MaxMessagesCount)
	require.Equal(t, f.cfg.Default.MaxMessageSize, eff.MaxMessageSize)
	require.Equal(t, f.cfg.Default.MaxStorageBytes, eff.MaxStorageBytes)
}

func TestQuotaUsecaseRootFolderPathIsEmpty(t *testing.T) {
	f := newFixture(t, testConfig())

	root, err := f.uc.GetQuotaRoot(f.ctx, f.acct.ID, "Some/Folder")
	require.NoError(t, err)
	require.NotNil(t, root)
	require.Equal(t, "", root.FolderPath)
	require.Equal(t, f.cfg.Default, root.EffectiveQuota)
}

func TestQuotaUsecaseNoLimitsMeansNoRoot(t *testing.T) {
	f := newFixture(t, quotausecase.Config{})

	root, err := f.uc.GetQuotaRoot(f.ctx, f.acct.ID, "INBOX")
	require.NoError(t, err)
	require.Nil(t, root)
}

func TestQuotaUsecaseUsageReporting(t *testing.T) {
	f := newFixture(t, testConfig())

	_, err := f.repos.Quota().TryAddUsage(f.ctx, f.acct.ID,
		quota.UsageDelta{MessagesCount: 2, StorageBytes: 200}, quota.EffectiveQuota{})
	require.NoError(t, err)

	usage, err := f.uc.GetUsage(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, f.acct.ID, usage.AccountID)
	require.Equal(t, uint32(2), usage.MessagesCount)
	require.Equal(t, uint64(200), usage.StorageBytes)
}
