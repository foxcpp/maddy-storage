package changelogcore

import (
	"fmt"
	"uuid"
)

func optUUID(id uuid.UUID) *[]byte {
	if id == (uuid.UUID{}) {
		return nil
	}
	b := id[:]
	return &b
}

func uuidFromBlob(b []byte) (uuid.UUID, error) {
	var id uuid.UUID
	if len(b) != len(id) {
		return id, fmt.Errorf("invalid ULID length: %d", len(b))
	}
	copy(id[:], b)
	return id, nil
}
