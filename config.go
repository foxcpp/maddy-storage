package maddystorage

import "github.com/foxcpp/maddy-storage/internal/domain/blob/dedup"

// Config is the library consumer-facing configuration, it is the subset of values
// supported by the maddy-storage.
//
// Config should be created via Default to ensure all defaults are populated.
type Config struct {
	Deduplicate dedup.Config
}

func Default() Config {
	return Config{
		Deduplicate: dedup.DefaultConfig(false),
	}
}
