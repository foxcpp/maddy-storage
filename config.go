package maddystorage

import (
	"github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"
	"github.com/foxcpp/maddy-storage/internal/domain/quota"
)

// Config is the library consumer-facing configuration, it is the subset of values
// supported by the maddy-storage.
//
// Config should be created via Default to ensure all defaults are populated.
type Config struct {
	Deduplicate dedup.Config

	// DefaultQuotas are the account-wide limits used for accounts without an
	// override. It is the single source of the policy: the message and quota
	// use cases both receive this value.
	DefaultQuotas quota.EffectiveQuota
}

func Default() Config {
	return Config{
		Deduplicate: dedup.DefaultConfig(false),
		DefaultQuotas: quota.EffectiveQuota{
			MaxMessageSize: 100 * 1024 * 1024,
			// Message count and total storage stay unlimited (zero) by default.
		},
	}
}
