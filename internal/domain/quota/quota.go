package quota

import (
	"errors"

	"uuid"
)

var (
	// ErrQuotaExceeded means the account has no room for another message under
	// its message count or total storage limit.
	ErrQuotaExceeded = errors.New("quota exceeded")

	// ErrMessageTooLarge means a single message exceeds the account's maximum
	// message size. Distinct from ErrQuotaExceeded so a mail server can bounce
	// instead of retrying.
	ErrMessageTooLarge = errors.New("message exceeds message size limit")
)

type Root struct {
	// Root folder path where quota applies. Empty value means namespace root.
	FolderPath string

	EffectiveQuota
}

type EffectiveQuota struct {
	MaxMessageSize   uint32
	MaxMessagesCount uint32
	MaxStorageBytes  uint64
}

type Quota struct {
	AccountID uuid.UUID

	MaxMessageSize   *uint32
	MaxMessagesCount *uint32
	MaxStorageBytes  *uint64
}

func (q Quota) Effective(defaultValues EffectiveQuota) EffectiveQuota {
	eff := defaultValues
	if q.MaxMessageSize != nil {
		eff.MaxMessageSize = *q.MaxMessageSize
	}
	if q.MaxMessagesCount != nil {
		eff.MaxMessagesCount = *q.MaxMessagesCount
	}
	if q.MaxStorageBytes != nil {
		eff.MaxStorageBytes = *q.MaxStorageBytes
	}
	return eff
}

type Usage struct {
	AccountID uuid.UUID

	MessagesCount uint32
	StorageBytes  uint64
}

type UsageDelta struct {
	MessagesCount uint32
	StorageBytes  uint64
}
