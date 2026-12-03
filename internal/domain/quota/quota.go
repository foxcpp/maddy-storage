package quota

import (
	"errors"
	"math"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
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

// Admits reports whether the usage fits the quota. A zero field means
// unlimited, and a usage exactly equal to a limit is admitted.
func (e EffectiveQuota) Admits(count uint32, size uint64) bool {
	if e.MaxMessagesCount != 0 && count > e.MaxMessagesCount {
		return false
	}
	if e.MaxStorageBytes != 0 && size > e.MaxStorageBytes {
		return false
	}
	return true
}

type Usage struct {
	AccountID uuid.UUID

	MessagesCount uint32
	StorageBytes  uint64
}

// Check adds delta to the usage, reporting the result and failing when either
// field would overflow its storage width.
func (u Usage) Check(delta UsageDelta) (count uint32, size uint64, err error) {
	// The count is widened before the addition so the comparison below sees the
	// true sum instead of a wrapped uint32.
	newCount := uint64(u.MessagesCount) + uint64(delta.MessagesCount)
	newSize := u.StorageBytes + delta.StorageBytes
	if newCount > math.MaxUint32 || newSize < u.StorageBytes {
		return 0, 0, storeerrors.InternalError{Reason: errors.New("quota usage overflow")}
	}

	return uint32(newCount), newSize, nil
}

type UsageDelta struct {
	MessagesCount uint32
	StorageBytes  uint64
}
