package accountrepository_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	testrepos "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

type fixture struct {
	t    *testing.T
	ctx  context.Context
	repo account.Repo
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	ctx := contextlib.WithLogger(context.Background(), zaptest.NewLogger(t))

	_, rc := testrepos.New(t)

	return &fixture{t: t, ctx: ctx, repo: rc.Account()}
}

func (f *fixture) create(name string) *account.Account {
	f.t.Helper()

	acct, err := account.NewAccount(name)
	require.NoError(f.t, err)
	require.NoError(f.t, f.repo.Create(f.ctx, acct))

	return acct
}

// at returns a deterministic timestamp, n seconds after a fixed base.
func at(n int) time.Time {
	return time.Date(2026, 1, 1, 0, 0, n, 0, time.UTC)
}

func TestCreate_GetByIDRoundtrip(t *testing.T) {
	f := newFixture(t)
	acct := f.create("foxcpp@maddy.test")

	got, err := f.repo.GetByID(f.ctx, acct.ID)
	require.NoError(t, err)
	require.Equal(t, acct.ID, got.ID)
	require.Equal(t, acct.Name, got.Name)
	require.True(t, acct.CreatedAt.UnixMilli() == got.CreatedAt.UnixMilli(),
		"created at %v, got %v", acct.CreatedAt, got.CreatedAt)
	require.True(t, acct.UpdatedAt.UnixMilli() == got.UpdatedAt.UnixMilli(),
		"updated at %v, got %v", acct.UpdatedAt, got.UpdatedAt)
}

func TestGetByName_ReturnsAccount(t *testing.T) {
	f := newFixture(t)
	first := f.create("first")
	second := f.create("second")

	got, err := f.repo.GetByName(f.ctx, second.Name)
	require.NoError(t, err)
	require.Equal(t, second.ID, got.ID)

	got, err = f.repo.GetByName(f.ctx, first.Name)
	require.NoError(t, err)
	require.Equal(t, first.ID, got.ID)
}

func TestCreate_DuplicateNameIsAlreadyExists(t *testing.T) {
	f := newFixture(t)
	f.create("dup")

	dup, err := account.NewAccount("dup")
	require.NoError(t, err)

	require.ErrorIs(t, f.repo.Create(f.ctx, dup), account.ErrAlreadyExists)
}

func TestGetByID_MissingIsNotFound(t *testing.T) {
	f := newFixture(t)

	_, err := f.repo.GetByID(f.ctx, uuid.NewV7())
	require.ErrorIs(t, err, account.ErrNotFound)
}

func TestGetByName_MissingIsNotFound(t *testing.T) {
	f := newFixture(t)

	_, err := f.repo.GetByName(f.ctx, "nobody")
	require.ErrorIs(t, err, account.ErrNotFound)
}

func TestGetAll_OrdersAndFilters(t *testing.T) {
	f := newFixture(t)

	// UUIDv7 is time-ordered, so creation order is also ID order. The names are
	// deliberately not in creation order, which keeps the two orderings apart.
	carol := f.create("carol")
	alice := f.create("alice")
	bob := f.create("bob")

	all, err := f.repo.GetAll(f.ctx, time.Time{}, account.OrderID)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{carol.ID, alice.ID, bob.ID}, accountIDs(all))

	byName, err := f.repo.GetAll(f.ctx, time.Time{}, account.OrderName)
	require.NoError(t, err)
	require.Equal(t, []string{"alice", "bob", "carol"}, accountNames(byName))
}

// TestGetAll_CreatedAtFilter pins the exclusive createdAtGt semantics on
// accounts whose timestamps are controlled explicitly.
func TestGetAll_CreatedAtFilter(t *testing.T) {
	f := newFixture(t)

	newAcct := func(name string, ts time.Time) *account.Account {
		a, err := account.NewAccount(name)
		require.NoError(t, err)
		a.CreatedAt, a.UpdatedAt = ts, ts
		require.NoError(t, f.repo.Create(f.ctx, a))
		return a
	}

	// Create in timestamp order, not name order, so the assertions below fail
	// if the filter is ignored.
	old := newAcct("c", at(1))
	mid := newAcct("a", at(2))
	newest := newAcct("b", at(3))

	afterOld, err := f.repo.GetAll(f.ctx, at(1), account.OrderID)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{mid.ID, newest.ID}, accountIDs(afterOld))
	require.NotContains(t, accountIDs(afterOld), old.ID)

	afterAll, err := f.repo.GetAll(f.ctx, at(3), account.OrderID)
	require.NoError(t, err)
	require.Empty(t, afterAll)
}

func TestDelete_RemovesAccount(t *testing.T) {
	f := newFixture(t)
	acct := f.create("doomed")

	require.NoError(t, f.repo.Delete(f.ctx, acct.ID))

	_, err := f.repo.GetByID(f.ctx, acct.ID)
	require.ErrorIs(t, err, account.ErrNotFound)
}

func accountIDs(accts []account.Account) []uuid.UUID {
	res := make([]uuid.UUID, len(accts))
	for i, a := range accts {
		res[i] = a.ID
	}
	return res
}

func accountNames(accts []account.Account) []string {
	res := make([]string, len(accts))
	for i, a := range accts {
		res[i] = a.Name
	}
	return res
}
