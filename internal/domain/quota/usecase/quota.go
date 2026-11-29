package quotausecase

import (
	"context"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/repos"
)

type reposProvider interface {
	Quota() quota.Repo
	repos.HasTx
}

type Config struct {
	Default quota.EffectiveQuota
}

type Usecase struct {
	cfg   Config
	repos reposProvider
}

func New(cfg Config, repos reposProvider) *Usecase {
	return &Usecase{
		cfg:   cfg,
		repos: repos,
	}
}

func (uc *Usecase) SetMaxStorageBytes(ctx context.Context, accountID uuid.UUID, value *uint64) error {
	// TODO: in tx: read account Quota, update MaxStorageBytes to value, save
	panic("implement me")
}

func (uc *Usecase) SetMaxMessageCount(ctx context.Context, accountID uuid.UUID, value *uint32) error {
	// TODO: in tx: read account Quota, update MaxMessageCount to value, save
	panic("implement me")
}

func (uc *Usecase) GetQuotaAtFolder(ctx context.Context, accountID uuid.UUID, folderPath string) (*quota.EffectiveQuota, error) {
	// TODO: get accountID Quota, apply defaults to get EffectiveQuota, folderPath is currently is unused.
	panic("implement me")
}

func (uc *Usecase) GetQuotaRoot(ctx context.Context, accountID uuid.UUID, folderPath string) (*quota.EffectiveQuota, error) {
	// TODO: get accountID Quota, apply defaults to get EffectiveQuota, folderPath is currently is unused and
	// only one quota root exists per account.
	panic("implement me")
}
