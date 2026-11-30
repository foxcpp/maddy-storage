package dedup

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
	cfg := Config{Hash: "blake2b"}
	require.Equal(t, nameOf(t, cfg, "same"), nameOf(t, cfg, "same"))
}

func TestOneByteDifferenceYieldsDifferentName(t *testing.T) {
	cfg := Config{Hash: "blake2b"}
	require.NotEqual(t, nameOf(t, cfg, "same"), nameOf(t, cfg, "samf"))
}

func TestNamesArePrefixedAndLocal(t *testing.T) {
	n := nameOf(t, Config{Hash: "sha256"}, "x")
	require.True(t, strings.HasPrefix(n, "dedup/"))
	require.NotContains(t, strings.TrimPrefix(n, "dedup/"), "/")
	require.Len(t, strings.TrimPrefix(n, "dedup/"), 64, "sha256 renders 32 bytes as hex")
}

func TestEmptyPepperEqualsDefaultPepper(t *testing.T) {
	implied := nameOf(t, Config{Hash: "sha256"}, "content")
	explicit := nameOf(t, Config{Hash: "sha256", HashPepper: "MADDY-STORAGE"}, "content")
	require.Equal(t, explicit, implied)

	// And it really is the default pepper, not an empty one.
	sum := sha256.Sum256([]byte("MADDY-STORAGE" + "content"))
	require.Equal(t, "dedup/"+hex.EncodeToString(sum[:]), implied)
}

func TestChangingPepperChangesName(t *testing.T) {
	a := nameOf(t, Config{Hash: "sha256", HashPepper: "a"}, "content")
	b := nameOf(t, Config{Hash: "sha256", HashPepper: "b"}, "content")
	require.NotEqual(t, a, b)
}

func TestHashSelectionChangesName(t *testing.T) {
	blake := nameOf(t, Config{Hash: "blake2b"}, "content")
	sha := nameOf(t, Config{Hash: "sha256"}, "content")
	require.NotEqual(t, blake, sha)
	require.Len(t, strings.TrimPrefix(blake, "dedup/"), 64, "blake2b must use a 32-byte digest")
}

func TestEmptyHashNameMeansDefault(t *testing.T) {
	require.Equal(t, nameOf(t, Config{Hash: "blake2b"}, "c"), nameOf(t, Config{}, "c"))
}

func TestUnknownHashIsRejected(t *testing.T) {
	_, _, err := resolveHash(Config{Hash: "md5"})
	require.ErrorContains(t, err, "md5")
}

func TestDefaultConfig(t *testing.T) {
	on := DefaultConfig(true)
	require.True(t, on.Enabled)
	require.Equal(t, "blake2b", on.Hash)
	require.Equal(t, int64(16<<10), on.MinSize)
	require.True(t, on.AttachmentsOnly)
	require.Equal(t, "MADDY-STORAGE", on.HashPepper)

	off := DefaultConfig(false)
	require.False(t, off.Enabled)
	require.Equal(t, on.Hash, off.Hash, "defaults are values, not a side effect of enabling")
}
