package managed

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/foxcpp/maddy-storage/tests/imap2/utils"
	"github.com/stretchr/testify/require"
)

func newQuotaTestContainer(t *testing.T) *Container {
	t.Helper()

	srv := utils.TestServer(t)
	return New(&srv.Accounts, &srv.Folders, &srv.Message, srv.Quota)
}

func TestManagedAccountQuotaOverrides(t *testing.T) {
	t.Parallel()

	storage := newQuotaTestContainer(t)
	ctx := context.Background()

	acct, err := storage.CreateAccount(ctx, "quota-managed", AccountOptions{})
	require.NoError(t, err)

	count := uint32(5)
	require.NoError(t, storage.SetAccountMaxMessages(ctx, acct.Name, &count))

	info, err := storage.GetAccountInfo(ctx, acct.Name)
	require.NoError(t, err)
	require.NotNil(t, info.Quota.MaxMessagesCount)
	require.Equal(t, count, *info.Quota.MaxMessagesCount)
	require.Nil(t, info.Quota.MaxStorageBytes)

	// Setting one override must not disturb the other.
	size := uint64(1 << 20)
	require.NoError(t, storage.SetAccountMaxStorageBytes(ctx, acct.Name, &size))

	info, err = storage.GetAccountInfo(ctx, acct.Name)
	require.NoError(t, err)
	require.NotNil(t, info.Quota.MaxMessagesCount)
	require.Equal(t, count, *info.Quota.MaxMessagesCount)
	require.NotNil(t, info.Quota.MaxStorageBytes)
	require.Equal(t, size, *info.Quota.MaxStorageBytes)

	// A nil override goes back to the global default.
	require.NoError(t, storage.SetAccountMaxMessages(ctx, acct.Name, nil))

	info, err = storage.GetAccountInfo(ctx, acct.Name)
	require.NoError(t, err)
	require.Nil(t, info.Quota.MaxMessagesCount)
	require.NotNil(t, info.Quota.MaxStorageBytes)

	require.ErrorIs(t, storage.SetAccountMaxMessages(ctx, "no-such-account", &count), ErrAccountNotFound)
}

func TestManagedAccountUsage(t *testing.T) {
	t.Parallel()

	storage := newQuotaTestContainer(t)
	ctx := context.Background()

	acct, err := storage.CreateAccount(ctx, "usage-managed", AccountOptions{})
	require.NoError(t, err)

	usage, err := storage.GetAccountUsage(ctx, acct.Name)
	require.NoError(t, err)
	require.Equal(t, uint32(0), usage.MessagesCount)
	require.Equal(t, uint64(0), usage.StorageBytes)

	added, err := storage.AddMessage(ctx, acct.Name, "INBOX",
		time.Date(2026, 4, 12, 10, 0, 0, 0, time.UTC), strings.NewReader(testMessage))
	require.NoError(t, err)

	usage, err = storage.GetAccountUsage(ctx, acct.Name)
	require.NoError(t, err)
	require.Equal(t, uint32(1), usage.MessagesCount)
	require.Equal(t, uint64(len(testMessage)), usage.StorageBytes)

	require.NoError(t, storage.DeleteMessages(ctx, acct.Name, "INBOX", []string{added.ID}))

	usage, err = storage.GetAccountUsage(ctx, acct.Name)
	require.NoError(t, err)
	require.Equal(t, uint32(0), usage.MessagesCount)
	require.Equal(t, uint64(0), usage.StorageBytes)

	_, err = storage.GetAccountUsage(ctx, "no-such-account")
	require.ErrorIs(t, err, ErrAccountNotFound)
}
