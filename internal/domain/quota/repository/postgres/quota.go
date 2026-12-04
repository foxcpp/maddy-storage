package quotapostgres

import (
	"context"
	"time"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	quotacore "github.com/foxcpp/maddy-storage/internal/domain/quota/repository/core"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	j "github.com/go-jet/jet/v2/postgres"
)

type repo struct {
	db       sqlcommon.DB // nil when tx-scoped
	executor sqlcommon.Tx
}

func New(db sqlcommon.DB) quota.Repo {
	return repo{
		db:       db,
		executor: db,
	}
}

func NewTx(tx sqlcommon.Tx) quota.Repo {
	return repo{
		executor: tx,
	}
}

var _ quota.Repo = repo{}

func (r repo) inTx(ctx context.Context, fn func(r repo) error) error {
	if r.db == nil {
		contextlib.Logger(ctx).Debug("nested transactions not supported, reusing outer transaction")
		return fn(r)
	}

	return r.db.Tx(ctx, false, func(tx sqlcommon.Tx) error {
		return fn(repo{
			// db: nil  To prevent accidental query leak outside of used transaction.
			executor: tx,
		})
	})
}

// GetAccountQuota returns the account's overrides.
//
// Deliberately unlocked, unlike the usage row: an override change is an
// administrative action, and a stale limit can only misjudge one message that
// the next call decides differently. Locking it would serialise every message
// delivery against a quota edit for no correctness gain.
func (r repo) GetAccountQuota(ctx context.Context, accountID uuid.UUID) (*quota.Quota, error) {
	var dto []model.AccountQuotas

	stmt := table.AccountQuotas.SELECT(table.AccountQuotas.AllColumns).
		WHERE(table.AccountQuotas.AccountID.EQ(postgres.UUID(accountID)))
	if err := r.executor.Query(ctx, stmt, &dto); err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	// Absent row means every override is inherited.
	if len(dto) == 0 {
		return &quota.Quota{AccountID: accountID}, nil
	}

	return quotacore.QuotaFromModel(accountID, dto[0])
}

func (r repo) UpdateAccountQuota(ctx context.Context, accountID uuid.UUID, q *quota.Quota) error {
	size := intExpr(q.MaxMessageSize)
	count := intExpr(q.MaxMessagesCount)
	total, err := int64Expr(q.MaxStorageBytes, "max_total_size")
	if err != nil {
		return err
	}

	stmt := table.AccountQuotas.INSERT(
		table.AccountQuotas.AccountID,
		table.AccountQuotas.MaxMessageSize,
		table.AccountQuotas.MaxMessageCount,
		table.AccountQuotas.MaxTotalSize,
	).VALUES(
		postgres.UUID(accountID),
		size,
		count,
		total,
	).ON_CONFLICT(table.AccountQuotas.AccountID).DO_UPDATE(
		j.SET(
			table.AccountQuotas.MaxMessageSize.SET(size),
			table.AccountQuotas.MaxMessageCount.SET(count),
			table.AccountQuotas.MaxTotalSize.SET(total),
			table.AccountQuotas.UpdatedAt.SET(j.Int64(time.Now().UnixMilli())),
		),
	)
	if _, err := r.executor.Exec(ctx, stmt); err != nil {
		return storeerrors.InternalError{Reason: err}
	}

	return nil
}

func (r repo) GetUsage(ctx context.Context, accountID uuid.UUID) (*quota.Usage, error) {
	var dto []model.AccountQuotasUsage

	stmt := table.AccountQuotasUsage.SELECT(table.AccountQuotasUsage.AllColumns).
		WHERE(table.AccountQuotasUsage.AccountID.EQ(postgres.UUID(accountID)))
	if err := r.executor.Query(ctx, stmt, &dto); err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	// A missing row reads as zero usage.
	if len(dto) == 0 {
		return &quota.Usage{AccountID: accountID}, nil
	}

	return quotacore.UsageFromModel(accountID, dto[0])
}

// TryAddUsage adds delta to the account usage and compares the result against
// the effective limits.
//
// Unlike the SQLite twin, this runs at READ COMMITTED, so the usage row has to
// be locked before it is read: two transactions that both read usage = 0 and
// both write the absolute total 1 would lose one increment (design D9). The
// sequence is therefore:
//
//  1. materialise the row with INSERT ... ON CONFLICT DO NOTHING, so the lock
//     below has something to lock even on the first-ever use;
//  2. read it with SELECT ... FOR UPDATE, which serialises all later
//     TryAddUsage/RemoveUsage calls for this account;
//  3. decide and write the absolute total, all inside the same transaction so
//     the check and the write are one atomic decision.
func (r repo) TryAddUsage(ctx context.Context, accountID uuid.UUID, delta quota.UsageDelta, defaultValues quota.EffectiveQuota) (bool, error) {
	var applied bool

	err := r.inTx(ctx, func(r repo) error {
		overrides, err := r.GetAccountQuota(ctx, accountID)
		if err != nil {
			return err
		}

		usage, err := r.lockUsage(ctx, accountID)
		if err != nil {
			return err
		}

		count, size, err := usage.Check(delta)
		if err != nil {
			return err
		}

		if !overrides.Effective(defaultValues).Admits(count, size) {
			return nil
		}

		if err := r.writeUsage(ctx, accountID, count, size); err != nil {
			return err
		}
		applied = true
		return nil
	})
	if err != nil {
		return false, err
	}

	return applied, nil
}

// RemoveUsage subtracts delta from the account usage, clamping each field at
// zero.
//
// It takes the same row lock as TryAddUsage: a release that loses a concurrent
// increment's write is just as wrong as one that loses an increment, and a
// release racing the very first TryAddUsage would otherwise read a row that is
// about to be replaced.
func (r repo) RemoveUsage(ctx context.Context, accountID uuid.UUID, delta quota.UsageDelta) error {
	return r.inTx(ctx, func(r repo) error {
		usage, err := r.lockUsage(ctx, accountID)
		if err != nil {
			return err
		}

		// Clamp each field at zero so a repeated release cannot underflow.
		count := usage.MessagesCount
		if delta.MessagesCount >= count {
			count = 0
		} else {
			count -= delta.MessagesCount
		}

		size := usage.StorageBytes
		if delta.StorageBytes >= size {
			size = 0
		} else {
			size -= delta.StorageBytes
		}

		return r.writeUsage(ctx, accountID, count, size)
	})
}

// lockUsage materialises the account's usage row, then reads it under a row
// lock.
//
// The INSERT ... ON CONFLICT DO NOTHING establishes the row when the account has
// none yet: without it, a concurrent first use would race on the insert itself
// rather than on the values, and the FOR UPDATE select would find nothing to
// lock (design D9). Both statements must run inside the caller's transaction,
// so the INSERT is visible to the SELECT and the lock is held until commit.
//
// The select is built and executed as one expression because FOR(j.UPDATE())
// mutates the statement's lock clause in place; reusing a statement after a
// second FOR would replace, not stack, the lock.
func (r repo) lockUsage(ctx context.Context, accountID uuid.UUID) (*quota.Usage, error) {
	insert := table.AccountQuotasUsage.INSERT(table.AccountQuotasUsage.AccountID).
		VALUES(postgres.UUID(accountID)).
		ON_CONFLICT(table.AccountQuotasUsage.AccountID).DO_NOTHING()
	if _, err := r.executor.Exec(ctx, insert); err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	var dto []model.AccountQuotasUsage

	stmt := j.SELECT(
		table.AccountQuotasUsage.MessageCount,
		table.AccountQuotasUsage.TotalSize,
	).FROM(table.AccountQuotasUsage).
		WHERE(table.AccountQuotasUsage.AccountID.EQ(postgres.UUID(accountID))).
		FOR(j.UPDATE())
	if err := r.executor.Query(ctx, stmt, &dto); err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	// The INSERT above guarantees a row; a missing one means the statement did
	// not run as intended, so read it as zero rather than inventing an error the
	// domain has no type for.
	if len(dto) == 0 {
		return &quota.Usage{AccountID: accountID}, nil
	}

	return quotacore.UsageFromModel(accountID, dto[0])
}

// writeUsage upserts absolute usage values, inserting the row when the account
// has none yet.
func (r repo) writeUsage(ctx context.Context, accountID uuid.UUID, count uint32, size uint64) error {
	total, err := int64Expr(&size, "total_size")
	if err != nil {
		return err
	}

	stmt := table.AccountQuotasUsage.INSERT(
		table.AccountQuotasUsage.AccountID,
		table.AccountQuotasUsage.MessageCount,
		table.AccountQuotasUsage.TotalSize,
	).VALUES(
		postgres.UUID(accountID),
		j.Int(int64(count)),
		total,
	).ON_CONFLICT(table.AccountQuotasUsage.AccountID).DO_UPDATE(
		j.SET(
			table.AccountQuotasUsage.MessageCount.SET(j.Int(int64(count))),
			table.AccountQuotasUsage.TotalSize.SET(total),
			table.AccountQuotasUsage.UpdatedAt.SET(j.Int64(time.Now().UnixMilli())),
		),
	)
	if _, err := r.executor.Exec(ctx, stmt); err != nil {
		return storeerrors.InternalError{Reason: err}
	}

	return nil
}
