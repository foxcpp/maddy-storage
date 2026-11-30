// Package dedup stores external MIME part content once, under a name derived
// from the content, so identical parts share one blob.
package dedup

// Defaults applied to an enabled configuration.
const (
	DefaultHash                  = "blake2b"
	DefaultMinSize         int64 = 16 << 10 // 16 KiB
	DefaultAttachmentsOnly       = true
	DefaultPepper                = "MADDY-STORAGE"
)

// Config controls deduplication. The zero value means disabled: MinSize 0 and
// AttachmentsOnly false are meaningful values there, so they cannot also mean
// "unset". Start from DefaultConfig(true) to get the documented defaults.
//
// HashPepper is prepended to the part content before hashing. Changing it, or
// Hash, renames every newly stored blob and leaves existing blobs readable but
// unused. That is intended operator behaviour, not a defect.
type Config struct {
	Enabled         bool
	AttachmentsOnly bool
	MinSize         int64
	Hash            string
	HashPepper      string
}

// DefaultConfig returns the documented defaults with Enabled set to enable.
func DefaultConfig(enable bool) Config {
	return Config{
		Enabled:         enable,
		AttachmentsOnly: DefaultAttachmentsOnly,
		MinSize:         DefaultMinSize,
		Hash:            DefaultHash,
		HashPepper:      DefaultPepper,
	}
}
