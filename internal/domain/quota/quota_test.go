package quota_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	// Blank import so this package's test binary registers the shared -test.db
	// and -test.sqlite-file flags. testrepos is the single owner of those flags
	// (see DBImplementation), and without it "go test ./internal/domain/quota/..."
	// cannot be pointed at one backend as a whole, even though these particular
	// tests are backend-independent.
	_ "github.com/foxcpp/maddy-storage/internal/pkg/repos/test"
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
