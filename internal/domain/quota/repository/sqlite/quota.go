package quotasqlite

import (
	"context"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
)

type Repo struct {
	executor sqlcommon.Tx
}

func New(db sqlcommon.Tx) quota.Repo {
	return Repo{executor: db}
}

func (r Repo) GetAccountQuota(ctx context.Context, accountID uuid.UUID) (*quota.Quota, error) {
	//TODO implement me
	panic("implement me")
}

func (r Repo) UpdateAccountQuota(ctx context.Context, accountID uuid.UUID, q *quota.Quota) error {
	//TODO implement me
	panic("implement me")
}

func (r Repo) TryAddUsage(ctx context.Context, accountID uuid.UUID, delta quota.UsageDelta, defaultValues quota.EffectiveQuota) (bool, error) {
	//TODO implement me
	panic("implement me")
}

func (r Repo) RemoveUsage(ctx context.Context, accountID uuid.UUID, delta quota.UsageDelta) error {
	//TODO implement me
	panic("implement me")
}

func (r Repo) GetUsage(ctx context.Context, accountID uuid.UUID) (*quota.Usage, error) {
	//TODO implement me
	panic("implement me")
}
