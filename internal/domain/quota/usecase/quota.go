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
	return uc.updateOverride(ctx, accountID, func(q *quota.Quota) {
		q.MaxStorageBytes = value
	})
}

func (uc *Usecase) SetMaxMessageCount(ctx context.Context, accountID uuid.UUID, value *uint32) error {
	return uc.updateOverride(ctx, accountID, func(q *quota.Quota) {
		q.MaxMessagesCount = value
	})
}

func (uc *Usecase) SetMaxMessageSize(ctx context.Context, accountID uuid.UUID, value *uint32) error {
	return uc.updateOverride(ctx, accountID, func(q *quota.Quota) {
		q.MaxMessageSize = value
	})
}

// updateOverride rewrites a single override, leaving the other fields as they
// are stored. A nil value is a valid request to clear the override.
func (uc *Usecase) updateOverride(ctx context.Context, accountID uuid.UUID, set func(*quota.Quota)) error {
	return uc.repos.Tx(ctx, nil, func(ctx context.Context, r repos.Repos) error {
		q, err := r.Quota().GetAccountQuota(ctx, accountID)
		if err != nil {
			return err
		}
		set(q)
		return r.Quota().UpdateAccountQuota(ctx, accountID, q)
	})
}

func (uc *Usecase) GetAccountQuota(ctx context.Context, accountID uuid.UUID) (*quota.Quota, error) {
	return uc.repos.Quota().GetAccountQuota(ctx, accountID)
}

func (uc *Usecase) GetUsage(ctx context.Context, accountID uuid.UUID) (*quota.Usage, error) {
	return uc.repos.Quota().GetUsage(ctx, accountID)
}

func (uc *Usecase) GetQuotaAtFolder(ctx context.Context, accountID uuid.UUID, folderPath string) (*quota.EffectiveQuota, error) {
	q, err := uc.repos.Quota().GetAccountQuota(ctx, accountID)
	if err != nil {
		return nil, err
	}

	eff := q.Effective(uc.cfg.Default)
	return &eff, nil
}

func (uc *Usecase) GetQuotaRoot(ctx context.Context, accountID uuid.UUID, folderPath string) (*quota.Root, error) {
	eff, err := uc.GetQuotaAtFolder(ctx, accountID, folderPath)
	if err != nil {
		return nil, err
	}

	if *eff == (quota.EffectiveQuota{}) {
		// RFC 9208 forbids a quota root whose resources all lack a limit.
		return nil, nil
	}

	return &quota.Root{FolderPath: "", EffectiveQuota: *eff}, nil
}
