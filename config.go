package maddystorage

import (
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
	"github.com/foxcpp/maddy-storage/internal/pkg/compress"
)

// Config is the library consumer-facing configuration, it is the subset of values
// supported by the maddy-storage.
//
// Config should be created via Default to ensure all defaults are populated.
type Config struct {
	Deduplicate dedup.Config

	// Compress controls how newly stored part bodies are encoded. The zero value
	// disables compression; existing messages are readable regardless of this
	// value, because decoding follows the per-part record.
	Compress compress.Config

	// DefaultQuotas are the account-wide limits used for accounts without an
	// override. It is the single source of the policy: the message and quota
	// use cases both receive this value.
	DefaultQuotas quota.EffectiveQuota
}

type CompressionAlgorithm = compress.Algorithm

const (
	CompressZSTD = compress.AlgorithmZstd
	CompressLZW  = compress.AlgorithmLZW
)

func Default() Config {
	return Config{
		Deduplicate: dedup.DefaultConfig(false),
		DefaultQuotas: quota.EffectiveQuota{
			MaxMessageSize: 100 * 1024 * 1024,
			// Message count and total storage stay unlimited (zero) by default.
		},
	}
}
