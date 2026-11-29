package quotasqlite_test

import (
	"context"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountsql "github.com/foxcpp/maddy-storage/internal/domain/account/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	quotasqlite "github.com/foxcpp/maddy-storage/internal/domain/quota/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

type fixture struct {
	t    *testing.T
	ctx  context.Context
	db   sqlite.DB
	repo quota.Repo
	acct *account.Account
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	db, err := sqlite.NewMemory(sqlite.Cfg{
		SlowLogThreshold: time.Second,
		MigrateOnOpen:    true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	f := &fixture{
		t:    t,
		ctx:  ctx,
		db:   db,
		repo: quotasqlite.New(db),
	}
	f.acct = f.newAccount("quota-test")

	return f
}

func (f *fixture) newAccount(name string) *account.Account {
	f.t.Helper()

	acct, err := account.NewAccount(name)
	require.NoError(f.t, err)
	require.NoError(f.t, accountsql.New(f.db).Create(f.ctx, acct))

	return acct
}

func TestGetAccountQuotaAbsent(t *testing.T) {
	f := newFixture(t)

	got, err := f.repo.GetAccountQuota(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Nil(t, got.MaxMessageSize)
	require.Nil(t, got.MaxMessagesCount)
	require.Nil(t, got.MaxStorageBytes)
}

func TestUpdateAccountQuotaRoundTrip(t *testing.T) {
	f := newFixture(t)

	size, count, bytes := uint32(1024), uint32(5), uint64(4096)
	require.NoError(t, f.repo.UpdateAccountQuota(f.ctx, f.acct.ID,
		&quota.Quota{MaxMessageSize: &size, MaxMessagesCount: &count, MaxStorageBytes: &bytes}))

	got, err := f.repo.GetAccountQuota(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, &size, got.MaxMessageSize)
	require.Equal(t, &count, got.MaxMessagesCount)
	require.Equal(t, &bytes, got.MaxStorageBytes)
}

func TestUpdateAccountQuotaClearsWithNil(t *testing.T) {
	f := newFixture(t)

	count := uint32(5)
	require.NoError(t, f.repo.UpdateAccountQuota(f.ctx, f.acct.ID,
		&quota.Quota{MaxMessagesCount: &count}))
	require.NoError(t, f.repo.UpdateAccountQuota(f.ctx, f.acct.ID, &quota.Quota{}))

	got, err := f.repo.GetAccountQuota(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Nil(t, got.MaxMessageSize)
	require.Nil(t, got.MaxMessagesCount)
	require.Nil(t, got.MaxStorageBytes)
}

func TestUpdateAccountQuotaPartialPreservesOthers(t *testing.T) {
	f := newFixture(t)

	count, bytes := uint32(5), uint64(4096)
	require.NoError(t, f.repo.UpdateAccountQuota(f.ctx, f.acct.ID,
		&quota.Quota{MaxMessagesCount: &count, MaxStorageBytes: &bytes}))

	newBytes := uint64(8192)
	require.NoError(t, f.repo.UpdateAccountQuota(f.ctx, f.acct.ID,
		&quota.Quota{MaxMessagesCount: &count, MaxStorageBytes: &newBytes}))

	got, err := f.repo.GetAccountQuota(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, &count, got.MaxMessagesCount)
	require.Equal(t, &newBytes, got.MaxStorageBytes)
	require.Nil(t, got.MaxMessageSize)
}

func TestGetUsageAbsent(t *testing.T) {
	f := newFixture(t)

	got, err := f.repo.GetUsage(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, f.acct.ID, got.AccountID)
	require.Zero(t, got.MessagesCount)
	require.Zero(t, got.StorageBytes)
}

func TestTryAddUsageUnderLimit(t *testing.T) {
	f := newFixture(t)

	def := quota.EffectiveQuota{MaxMessagesCount: 10, MaxStorageBytes: 1000}
	ok, err := f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 3, StorageBytes: 300}, def)
	require.NoError(t, err)
	require.True(t, ok)

	usage, err := f.repo.GetUsage(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, uint32(3), usage.MessagesCount)
	require.Equal(t, uint64(300), usage.StorageBytes)
}

func TestTryAddUsageAtLimitIsAllowed(t *testing.T) {
	f := newFixture(t)

	def := quota.EffectiveQuota{MaxMessagesCount: 10, MaxStorageBytes: 1000}
	ok, err := f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 10, StorageBytes: 1000}, def)
	require.NoError(t, err)
	require.True(t, ok, "usage exactly at the limit must be allowed")

	ok, err = f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 1, StorageBytes: 1}, def)
	require.NoError(t, err)
	require.False(t, ok)

	usage, err := f.repo.GetUsage(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, uint32(10), usage.MessagesCount)
	require.Equal(t, uint64(1000), usage.StorageBytes)
}

func TestTryAddUsageCountBreachAppliesNothing(t *testing.T) {
	f := newFixture(t)

	def := quota.EffectiveQuota{MaxMessagesCount: 2}
	ok, err := f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 2, StorageBytes: 50}, def)
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 1, StorageBytes: 50}, def)
	require.NoError(t, err)
	require.False(t, ok)

	usage, err := f.repo.GetUsage(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, uint32(2), usage.MessagesCount)
	require.Equal(t, uint64(50), usage.StorageBytes, "a count breach must not apply the size either")
}

func TestTryAddUsageSizeBreachAppliesNothing(t *testing.T) {
	f := newFixture(t)

	def := quota.EffectiveQuota{MaxStorageBytes: 100}
	ok, err := f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 1, StorageBytes: 100}, def)
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 1, StorageBytes: 1}, def)
	require.NoError(t, err)
	require.False(t, ok)

	usage, err := f.repo.GetUsage(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, uint32(1), usage.MessagesCount, "a size breach must not apply the count either")
	require.Equal(t, uint64(100), usage.StorageBytes)
}

func TestTryAddUsageOverrideRaisesAboveDefault(t *testing.T) {
	f := newFixture(t)

	count := uint32(5)
	require.NoError(t, f.repo.UpdateAccountQuota(f.ctx, f.acct.ID, &quota.Quota{MaxMessagesCount: &count}))

	def := quota.EffectiveQuota{MaxMessagesCount: 1}
	ok, err := f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 3}, def)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestTryAddUsageOverrideLowersBelowDefault(t *testing.T) {
	f := newFixture(t)

	count := uint32(1)
	require.NoError(t, f.repo.UpdateAccountQuota(f.ctx, f.acct.ID, &quota.Quota{MaxMessagesCount: &count}))

	ok, err := f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 2},
		quota.EffectiveQuota{})
	require.NoError(t, err)
	require.False(t, ok)
}

func TestTryAddUsageUnlimitedNeverBlocks(t *testing.T) {
	f := newFixture(t)

	ok, err := f.repo.TryAddUsage(f.ctx, f.acct.ID,
		quota.UsageDelta{MessagesCount: 1_000_000, StorageBytes: 1 << 40}, quota.EffectiveQuota{})
	require.NoError(t, err)
	require.True(t, ok)

	usage, err := f.repo.GetUsage(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, uint32(1_000_000), usage.MessagesCount)
	require.Equal(t, uint64(1<<40), usage.StorageBytes)
}

func TestTryAddUsageUsesDerivedAccountID(t *testing.T) {
	f := newFixture(t)

	_, err := f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 1}, quota.EffectiveQuota{})
	require.NoError(t, err)

	usage, err := f.repo.GetUsage(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, f.acct.ID, usage.AccountID)
}

func TestTryAddUsageAccumulates(t *testing.T) {
	f := newFixture(t)

	def := quota.EffectiveQuota{MaxMessagesCount: 3}
	for i := 0; i < 3; i++ {
		ok, err := f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 1, StorageBytes: 10}, def)
		require.NoError(t, err)
		require.True(t, ok)
	}

	usage, err := f.repo.GetUsage(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Equal(t, uint32(3), usage.MessagesCount)
	require.Equal(t, uint64(30), usage.StorageBytes)
}

func TestRemoveUsageClampsAtZero(t *testing.T) {
	f := newFixture(t)

	_, err := f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 1, StorageBytes: 10}, quota.EffectiveQuota{})
	require.NoError(t, err)

	require.NoError(t, f.repo.RemoveUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 10, StorageBytes: 100}))

	usage, err := f.repo.GetUsage(f.ctx, f.acct.ID)
	require.NoError(t, err)
	require.Zero(t, usage.MessagesCount)
	require.Zero(t, usage.StorageBytes)
}

func TestRemoveUsageReleasesRoom(t *testing.T) {
	f := newFixture(t)

	def := quota.EffectiveQuota{MaxMessagesCount: 1}
	ok, err := f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 1}, def)
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 1}, def)
	require.NoError(t, err)
	require.False(t, ok)

	require.NoError(t, f.repo.RemoveUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 1}))

	ok, err = f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 1}, def)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestQuotaIsolatedPerAccount(t *testing.T) {
	f := newFixture(t)

	other := f.newAccount("other-account")

	count := uint32(3)
	require.NoError(t, f.repo.UpdateAccountQuota(f.ctx, f.acct.ID, &quota.Quota{MaxMessagesCount: &count}))

	_, err := f.repo.TryAddUsage(f.ctx, f.acct.ID, quota.UsageDelta{MessagesCount: 2, StorageBytes: 20}, quota.EffectiveQuota{})
	require.NoError(t, err)

	usage, err := f.repo.GetUsage(f.ctx, other.ID)
	require.NoError(t, err)
	require.Zero(t, usage.MessagesCount)
	require.Zero(t, usage.StorageBytes)

	got, err := f.repo.GetAccountQuota(f.ctx, other.ID)
	require.NoError(t, err)
	require.Nil(t, got.MaxMessagesCount)
}
