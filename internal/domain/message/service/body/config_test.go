package body

import (
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/stretchr/testify/require"
)

// TestConfigWithDefaults pins the package defaults, so raising one of them is a
// deliberate change with a failing test rather than a silent shift in what the
// staging path keeps inline.
func TestConfigWithDefaults(t *testing.T) {
	got := Config{}.withDefaults()
	require.Equal(t, defaultInlineMaxPartSize, got.InlineMaxPartSize)
	require.Equal(t, int64(defaultMemoryBufferMaxSize), got.MemoryBufferMaxSize)
	require.Equal(t, defaultMaxPartNesting, got.MaxPartNesting)
	require.Equal(t, defaultMaxEpilogueSize, got.MaxEpilogueSize)
	require.Equal(t, 8192, got.InlineMaxPartSize)
	require.Equal(t, int64(1<<20), got.MemoryBufferMaxSize)
	require.Equal(t, 10, got.MaxPartNesting)
	require.Equal(t, dedup.Config{}, got.Deduplicate, "withDefaults must not touch Deduplicate")

	// A partially filled config keeps what it set and fills only the zeros.
	got = Config{
		InlineMaxPartSize: 4096,
		MaxEpilogueSize:   2048,
		Deduplicate:       dedup.Config{Enabled: true},
	}.withDefaults()
	require.Equal(t, 4096, got.InlineMaxPartSize)
	require.Equal(t, int64(defaultMemoryBufferMaxSize), got.MemoryBufferMaxSize)
	require.Equal(t, defaultMaxPartNesting, got.MaxPartNesting)
	require.Equal(t, 2048, got.MaxEpilogueSize, "an explicit epilogue cap must survive withDefaults")
	require.Equal(t, dedup.Config{Enabled: true}, got.Deduplicate)

	// Applying the defaults again changes nothing.
	require.Equal(t, got, got.withDefaults())
}

// TestConfigDefaultsMaxEpilogueSize pins the cap on multipart epilogue bytes
// kept in ContentPartData.Epilogue.
func TestConfigDefaultsMaxEpilogueSize(t *testing.T) {
	cfg := Config{}.withDefaults()
	require.Equal(t, 1024, cfg.MaxEpilogueSize)
}
