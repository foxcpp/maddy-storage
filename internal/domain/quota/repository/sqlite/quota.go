package quotasqlite

import (
	"context"
	"fmt"
	"math"
	"time"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	quotacore "github.com/foxcpp/maddy-storage/internal/domain/quota/repository/core"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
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

func (r repo) GetAccountQuota(ctx context.Context, accountID uuid.UUID) (*quota.Quota, error) {
	var dto []model.AccountQuotas

	stmt := table.AccountQuotas.SELECT(table.AccountQuotas.AllColumns).
		WHERE(table.AccountQuotas.AccountID.EQ(sqlite.ULID(accountID)))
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
	size, err := uint32Expr(q.MaxMessageSize, "max_message_size")
	if err != nil {
		return err
	}
	count, err := uint32Expr(q.MaxMessagesCount, "max_message_count")
	if err != nil {
		return err
	}
	total, err := uint64Expr(q.MaxStorageBytes, "max_total_size")
	if err != nil {
		return err
	}

	stmt := table.AccountQuotas.INSERT(
		table.AccountQuotas.AccountID,
		table.AccountQuotas.MaxMessageSize,
		table.AccountQuotas.MaxMessageCount,
		table.AccountQuotas.MaxTotalSize,
	).VALUES(
		sqlite.ULID(accountID),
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

// uint32Expr renders an optional uint32 override, using SQL NULL to mean
// "inherit".
func uint32Expr(v *uint32, field string) (j.IntegerExpression, error) {
	if v == nil {
		return nullInteger(), nil
	}
	return j.Int(int64(*v)), nil
}

func uint64Expr(v *uint64, field string) (j.IntegerExpression, error) {
	if v == nil {
		return nullInteger(), nil
	}
	if *v > math.MaxInt64 {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("%s out of range: %d", field, *v)}
	}
	return j.Int(int64(*v)), nil
}

// nullInteger yields a typed SQL NULL, required where jet expects an integer
// expression rather than a bare expression.
func nullInteger() j.IntegerExpression {
	return j.CAST(j.NULL).AS_INTEGER()
}

func (r repo) GetUsage(ctx context.Context, accountID uuid.UUID) (*quota.Usage, error) {
	var dto []model.AccountQuotasUsage

	stmt := table.AccountQuotasUsage.SELECT(table.AccountQuotasUsage.AllColumns).
		WHERE(table.AccountQuotasUsage.AccountID.EQ(sqlite.ULID(accountID)))
	if err := r.executor.Query(ctx, stmt, &dto); err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	// A missing row reads as zero usage.
	if len(dto) == 0 {
		return &quota.Usage{AccountID: accountID}, nil
	}

	return quotacore.UsageFromModel(accountID, dto[0])
}

func (r repo) TryAddUsage(ctx context.Context, accountID uuid.UUID, delta quota.UsageDelta, defaultValues quota.EffectiveQuota) (bool, error) {
	var applied bool

	err := r.inTx(ctx, func(r repo) error {
		overrides, err := r.GetAccountQuota(ctx, accountID)
		if err != nil {
			return err
		}
		usage, err := r.GetUsage(ctx, accountID)
		if err != nil {
			return err
		}

		count, size, err := usage.Check(delta)
		if err != nil {
			return err
		}

		// The limits live in EffectiveQuota.Admits so both backends share one
		// rule; this read-then-write sequence is safe only because SQLite
		// serialises writers (see design D9 and the postgres twin).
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

func (r repo) RemoveUsage(ctx context.Context, accountID uuid.UUID, delta quota.UsageDelta) error {
	return r.inTx(ctx, func(r repo) error {
		usage, err := r.GetUsage(ctx, accountID)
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

// writeUsage upserts absolute usage values, inserting the row when the account
// has none yet.
func (r repo) writeUsage(ctx context.Context, accountID uuid.UUID, count uint32, size uint64) error {
	total, err := uint64Expr(&size, "total_size")
	if err != nil {
		return err
	}

	stmt := table.AccountQuotasUsage.INSERT(
		table.AccountQuotasUsage.AccountID,
		table.AccountQuotasUsage.MessageCount,
		table.AccountQuotasUsage.TotalSize,
	).VALUES(
		sqlite.ULID(accountID),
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
