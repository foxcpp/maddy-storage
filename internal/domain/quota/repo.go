package quota

import (
	"context"

	"uuid"
)

type Repo interface {
	// GetAccountQuota returns the account's overrides. When the account has no
	// row, the returned Quota has every override pointer nil and err is nil.
	GetAccountQuota(ctx context.Context, accountID uuid.UUID) (*Quota, error)

	// UpdateAccountQuota replaces the account's overrides, inserting the row if
	// needed. A nil pointer clears that override.
	UpdateAccountQuota(ctx context.Context, accountID uuid.UUID, q *Quota) error

	// GetUsage returns the account's current usage. A missing row reads as zero.
	GetUsage(ctx context.Context, accountID uuid.UUID) (*Usage, error)

	// TryAddUsage adds delta to the account usage and compares the result against
	// the effective limits: the DB overrides, falling back to defaultValues for
	// every nil field. When the result would exceed a limit, nothing is applied
	// and false is returned. It must run inside a write transaction: it reads
	// then writes.
	TryAddUsage(ctx context.Context, accountID uuid.UUID, delta UsageDelta, defaultValues EffectiveQuota) (bool, error)

	// RemoveUsage subtracts delta from the account usage, clamping each field at
	// zero. It must run inside a write transaction: it reads then writes.
	RemoveUsage(ctx context.Context, accountID uuid.UUID, delta UsageDelta) error
}
