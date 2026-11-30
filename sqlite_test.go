package maddystorage

import (
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/stretchr/testify/require"
)

// TestDefaultsSQLiteCarriesDeduplicationDefaults pins that the documented
// deduplication defaults travel with the container. A caller that starts from
// DefaultsSQLite gets them without naming a single value; the feature itself
// stays off, so default behaviour is unchanged.
func TestDefaultsSQLiteCarriesDeduplicationDefaults(t *testing.T) {
	require.Equal(t, dedup.DefaultConfig(false), DefaultsSQLite.Deduplicate)
}

// TestDefaultsSQLiteEnablesDocumentedDeduplication pins the regression the
// defaults exist for: enabling deduplication the way cmd/imapd does — start
// from DefaultsSQLite, set Enabled — must yield exactly the documented
// configuration. If a field is ever dropped from DefaultsSQLite, this fails
// even though enabling still "works", because the defaults would silently
// degrade to zero values.
func TestDefaultsSQLiteEnablesDocumentedDeduplication(t *testing.T) {
	cfg := DefaultsSQLite
	cfg.Deduplicate.Enabled = true

	require.Equal(t, dedup.DefaultConfig(true), cfg.Deduplicate)
}
