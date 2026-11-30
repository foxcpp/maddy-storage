package dedup

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"

	"golang.org/x/crypto/blake2b"
)

const namePrefix = "dedup/"

// NamePrefix is the blob-name namespace deduplicated parts live in. It is
// exported so tests outside this package can distinguish shared content-
// addressed blobs from per-part generated names without mirroring the string.
const NamePrefix = namePrefix

// resolveHash validates the configured hash function and resolves the effective
// pepper. Empty values mean the documented defaults; an unknown name is an error
// so a config typo fails at construction rather than silently falling back.
func resolveHash(cfg Config) (name, pepper string, err error) {
	name = cfg.Hash
	if name == "" {
		name = DefaultHash
	}
	if _, err := newHasher(name); err != nil {
		return "", "", err
	}

	pepper = cfg.HashPepper
	if pepper == "" {
		pepper = DefaultPepper
	}
	return name, pepper, nil
}

func newHasher(name string) (hash.Hash, error) {
	switch name {
	case "blake2b":
		// New256 only fails for an invalid key length, and we pass no key.
		return blake2b.New256(nil)
	case "sha256":
		return sha256.New(), nil
	default:
		return nil, fmt.Errorf("dedup: unsupported hash function %q (want %q or %q)",
			name, "blake2b", "sha256")
	}
}

// nameFor renders the blob name for a digest. Names live under a fixed prefix so
// they can never collide with the generated <account>_<message>_<part> names,
// which contain no slash. Sharding is the blob store's business, not ours.
func nameFor(h hash.Hash) string {
	return namePrefix + hex.EncodeToString(h.Sum(nil))
}
