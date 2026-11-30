package dedup

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The hash names and pepper are spelled out here rather than referenced as
// DefaultHash/DefaultPepper on purpose: an assertion written against the
// package's own defaults cannot fail when a default changes value, which is
// exactly what these tests exist to catch.
const (
	hashBLAKE2b      = "blake2b"
	hashSHA256       = "sha256"
	defaultPepperLit = "MADDY-STORAGE"
)

func nameOf(t *testing.T, cfg Config, content string) string {
	t.Helper()
	name, pepper, err := resolveHash(cfg)
	require.NoError(t, err)
	h, err := newHasher(name)
	require.NoError(t, err)
	_, err = h.Write([]byte(pepper))
	require.NoError(t, err)
	_, err = h.Write([]byte(content))
	require.NoError(t, err)
	return nameFor(h)
}

func TestIdenticalContentYieldsIdenticalName(t *testing.T) {
	cfg := Config{Hash: hashBLAKE2b}
	first := nameOf(t, cfg, "same")
	second := nameOf(t, cfg, "same")
	require.Equal(t, first, second)
}

func TestOneByteDifferenceYieldsDifferentName(t *testing.T) {
	cfg := Config{Hash: hashBLAKE2b}
	require.NotEqual(t, nameOf(t, cfg, "same"), nameOf(t, cfg, "samf"))
}

func TestNamesArePrefixedAndLocal(t *testing.T) {
	n := nameOf(t, Config{Hash: hashSHA256}, "x")
	require.True(t, strings.HasPrefix(n, "dedup/"))
	require.NotContains(t, strings.TrimPrefix(n, "dedup/"), "/")
	require.Len(t, strings.TrimPrefix(n, "dedup/"), 64, "sha256 renders 32 bytes as hex")
}

func TestEmptyPepperEqualsDefaultPepper(t *testing.T) {
	implied := nameOf(t, Config{Hash: hashSHA256}, "content")
	explicit := nameOf(t, Config{Hash: hashSHA256, HashPepper: defaultPepperLit}, "content")
	require.Equal(t, explicit, implied)

	// And it really is the default pepper, not an empty one.
	sum := sha256.Sum256([]byte(defaultPepperLit + "content"))
	require.Equal(t, "dedup/"+hex.EncodeToString(sum[:]), implied)
}

func TestChangingPepperChangesName(t *testing.T) {
	a := nameOf(t, Config{Hash: hashSHA256, HashPepper: "a"}, "content")
	b := nameOf(t, Config{Hash: hashSHA256, HashPepper: "b"}, "content")
	require.NotEqual(t, a, b)
}

func TestHashSelectionChangesName(t *testing.T) {
	blake := nameOf(t, Config{Hash: hashBLAKE2b}, "content")
	sha := nameOf(t, Config{Hash: hashSHA256}, "content")
	require.NotEqual(t, blake, sha)
	require.Len(t, strings.TrimPrefix(blake, "dedup/"), 64, "blake2b must use a 32-byte digest")
}

func TestEmptyHashNameMeansDefault(t *testing.T) {
	explicit := nameOf(t, Config{Hash: hashBLAKE2b}, "c")
	implied := nameOf(t, Config{}, "c")
	require.Equal(t, explicit, implied)
}

func TestUnknownHashIsRejected(t *testing.T) {
	_, _, err := resolveHash(Config{Hash: "md5"})
	require.ErrorContains(t, err, "md5")
}

// TestKnownContentYieldsKnownName pins the exact name for a known input. The
// digest length checks elsewhere only catch a 64-byte variant; a swap to
// blake2s-256 is also 32 bytes but hashes to
// 87edcf2ded96fbf9bd9c91f37db769d3d3d46475926184490acabb4cf2dffd59 for this
// input, so these vectors are what stop such a swap from silently orphaning
// every already-written blob.
func TestKnownContentYieldsKnownName(t *testing.T) {
	for _, tc := range []struct {
		hash string
		want string
	}{
		{
			hash: hashBLAKE2b,
			want: "dedup/39ff769493b759d495ac315e13942c442c8ed91eefe7fc8fc510a470a3438f4e",
		},
		{
			hash: hashSHA256,
			want: "dedup/4d91f6fb6172e6cd90133de0858d5b9f26d0be6f856c6655aacd07b1efec12d7",
		},
	} {
		t.Run(tc.hash, func(t *testing.T) {
			require.Equal(t, tc.want, nameOf(t, Config{Hash: tc.hash}, "content"))
		})
	}
}

func TestDefaultConfig(t *testing.T) {
	enabled := Config{
		Enabled:         true,
		AttachmentsOnly: true,
		MinSize:         16 << 10,
		Hash:            hashBLAKE2b,
		HashPepper:      defaultPepperLit,
	}

	// Enabling must not be what supplies the other defaults, so the disabled
	// case differs in Enabled alone.
	disabled := enabled
	disabled.Enabled = false

	for _, tc := range []struct {
		name   string
		enable bool
		want   Config
	}{
		{name: "enabled", enable: true, want: enabled},
		{name: "disabled", enable: false, want: disabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, DefaultConfig(tc.enable))
		})
	}
}
