package quota_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/stretchr/testify/require"
)

func TestQuotaEffective(t *testing.T) {
	def := quota.EffectiveQuota{MaxMessageSize: 1000, MaxMessagesCount: 10, MaxStorageBytes: 1 << 20}

	t.Run("no overrides inherit defaults", func(t *testing.T) {
		require.Equal(t, def, quota.Quota{}.Effective(def))
	})
	t.Run("overrides win and may lower or raise", func(t *testing.T) {
		size := uint32(1)
		count := uint32(100)
		bytes := uint64(1)
		got := quota.Quota{MaxMessageSize: &size, MaxMessagesCount: &count, MaxStorageBytes: &bytes}.Effective(def)
		require.Equal(t, quota.EffectiveQuota{MaxMessageSize: 1, MaxMessagesCount: 100, MaxStorageBytes: 1}, got)
	})
	t.Run("zero override clears the limit", func(t *testing.T) {
		zero := uint32(0)
		got := quota.Quota{MaxMessagesCount: &zero}.Effective(def)
		require.Equal(t, uint32(0), got.MaxMessagesCount)
	})
}

func TestQuotaSentinelsAreDistinct(t *testing.T) {
	require.False(t, errors.Is(quota.ErrQuotaExceeded, quota.ErrMessageTooLarge))
	require.True(t, errors.Is(fmt.Errorf("wrapped: %w", quota.ErrQuotaExceeded), quota.ErrQuotaExceeded))
	require.False(t, errors.Is(fmt.Errorf("wrapped: %w", quota.ErrMessageTooLarge), quota.ErrQuotaExceeded))
}
