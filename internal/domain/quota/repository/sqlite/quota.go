package quotasqlite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/quota"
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

	return quotaFromModel(accountID, dto[0])
}

// quotaFromModel converts a stored row into the domain type, refusing values
// the domain cannot represent.
func quotaFromModel(accountID uuid.UUID, m model.AccountQuotas) (*quota.Quota, error) {
	size, err := toUint32Ptr(m.MaxMessageSize, "max_message_size")
	if err != nil {
		return nil, err
	}
	count, err := toUint32Ptr(m.MaxMessageCount, "max_message_count")
	if err != nil {
		return nil, err
	}
	total, err := toUint64Ptr(m.MaxTotalSize, "max_total_size")
	if err != nil {
		return nil, err
	}

	return &quota.Quota{
		AccountID:        accountID,
		MaxMessageSize:   size,
		MaxMessagesCount: count,
		MaxStorageBytes:  total,
	}, nil
}

func toUint32Ptr(v *int64, field string) (*uint32, error) {
	if v == nil {
		return nil, nil
	}
	if *v < 0 || *v > math.MaxUint32 {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("%s out of range: %d", field, *v)}
	}
	u := uint32(*v)
	return &u, nil
}

func toUint64Ptr(v *int64, field string) (*uint64, error) {
	if v == nil {
		return nil, nil
	}
	if *v < 0 {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("%s out of range: %d", field, *v)}
	}
	u := uint64(*v)
	return &u, nil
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

	return usageFromModel(accountID, dto[0])
}

func usageFromModel(accountID uuid.UUID, m model.AccountQuotasUsage) (*quota.Usage, error) {
	var count, size int64
	if m.MessageCount != nil {
		count = *m.MessageCount
	}
	if m.TotalSize != nil {
		size = *m.TotalSize
	}
	if count < 0 || count > math.MaxUint32 {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("message_count out of range: %d", count)}
	}
	if size < 0 {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("total_size out of range: %d", size)}
	}

	return &quota.Usage{
		AccountID:     accountID,
		MessagesCount: uint32(count),
		StorageBytes:  uint64(size),
	}, nil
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

		newCount := uint64(usage.MessagesCount) + uint64(delta.MessagesCount)
		newSize := usage.StorageBytes + delta.StorageBytes
		if newCount > math.MaxUint32 || newSize < usage.StorageBytes {
			return storeerrors.InternalError{Reason: errors.New("quota usage overflow")}
		}

		eff := overrides.Effective(defaultValues)
		if eff.MaxMessagesCount != 0 && newCount > uint64(eff.MaxMessagesCount) {
			return nil
		}
		if eff.MaxStorageBytes != 0 && newSize > eff.MaxStorageBytes {
			return nil
		}

		if err := r.writeUsage(ctx, accountID, uint32(newCount), newSize); err != nil {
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
