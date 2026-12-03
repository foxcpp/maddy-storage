package accountcore

import (
	"fmt"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
)

func AsDTO(m *account.Account) (*model.Accounts, error) {
	// The namespace column is NOT NULL and has no readers left, but the
	// schema keeps it, so writes put an empty object there.
	return &model.Accounts{
		ID:        m.ID[:],
		Name:      m.Name,
		CreatedAt: m.CreatedAt.UnixMilli(),
		UpdatedAt: m.UpdatedAt.UnixMilli(),
		Namespace: []byte("{}"),
	}, nil
}

func AsModel(dto *model.Accounts) (*account.Account, error) {
	acct := &account.Account{
		Name:      dto.Name,
		CreatedAt: time.UnixMilli(dto.CreatedAt),
		UpdatedAt: time.UnixMilli(dto.UpdatedAt),
	}

	if len(dto.ID) != len(uuid.UUID{}) {
		return nil, fmt.Errorf("invalid ULID length: %d", len(dto.ID))
	}
	copy(acct.ID[:], dto.ID)

	return acct, nil
}
