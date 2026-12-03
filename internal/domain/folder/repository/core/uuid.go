package foldercore

import (
	"fmt"

	"uuid"
)

// UUIDFromBlob converts the 16-byte representation stored in a bytea/blob
// column into a uuid.UUID. It is plain Go and names no dialect, so both
// kernels (and the shared DTO conversion below) use this one copy.
func UUIDFromBlob(b []byte) (uuid.UUID, error) {
	var id uuid.UUID
	if len(b) != len(id) {
		return id, fmt.Errorf("invalid ULID length: %d", len(b))
	}
	copy(id[:], b)
	return id, nil
}

// OptUUID returns nil for the zero UUID, so a nullable bytea column is written
// as SQL NULL rather than 16 zero bytes (which would be a dangling FK).
func OptUUID(id uuid.UUID) *[]byte {
	if id == (uuid.UUID{}) {
		return nil
	}
	b := id[:]
	return &b
}
