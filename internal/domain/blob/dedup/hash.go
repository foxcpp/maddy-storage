package dedup

import (
	"crypto/sha256"
	"crypto/sha512"
	"fmt"
	"hash"

	"golang.org/x/crypto/blake2b"
)

var hashes = map[string]func() hash.Hash{
	"sha256": func() hash.Hash { return sha256.New() },
	"sha512": func() hash.Hash { return sha512.New() },
	"blake2b": func() hash.Hash {
		h, _ := blake2b.New256(nil)
		return h
	},
	"blake2b-512": func() hash.Hash {
		h, _ := blake2b.New512(nil)
		return h
	},
}

func isHashSupported(name string) bool {
	return hashes[name] != nil
}

func createHash(name, pepper string) hash.Hash {
	if name == "" {
		name = DefaultHash
	}
	if !isHashSupported(name) {
		panic(fmt.Sprintf("%s is not a hash function", name))
	}

	if pepper == "" {
		pepper = DefaultPepper
	}

	h := hashes[name]()
	h.Write([]byte(pepper))
	return h
}
