package account

import (
	"fmt"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
)

type Account struct {
	ID        uuid.UUID
	Name      string
	CreatedAt time.Time
	UpdatedAt time.Time
	Namespace folder.Namespace // Root folder namespace configuration.
}

func NewAccount(name string) (*Account, error) {
	if !utf8.ValidString(name) {
		return nil, fmt.Errorf("account name must be valid utf8")
	}

	now := time.Now()
	return &Account{
		ID:        uuid.NewV7(),
		Name:      name,
		CreatedAt: now,
		UpdatedAt: now,
	}, nil
}
