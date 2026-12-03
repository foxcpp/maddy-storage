package quotacore

import (
	"fmt"
	"math"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/numconv"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
)

// QuotaFromModel converts a stored row into the domain type, refusing values
// the domain cannot represent.
func QuotaFromModel(accountID uuid.UUID, m model.AccountQuotas) (*quota.Quota, error) {
	size, err := numconv.ToUint32Ptr(m.MaxMessageSize, "max_message_size")
	if err != nil {
		return nil, err
	}
	count, err := numconv.ToUint32Ptr(m.MaxMessageCount, "max_message_count")
	if err != nil {
		return nil, err
	}
	total, err := numconv.ToUint64Ptr(m.MaxTotalSize, "max_total_size")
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

// UsageFromModel converts a stored usage row into the domain type, refusing
// values the domain cannot represent.
func UsageFromModel(accountID uuid.UUID, m model.AccountQuotasUsage) (*quota.Usage, error) {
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
