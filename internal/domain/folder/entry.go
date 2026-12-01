package folder

import (
	"fmt"
	"time"
	"uuid"
)

type Entry struct {
	FolderID        uuid.UUID
	MsgID           uuid.UUID
	IMAPUID         uint32
	ModSeq          ModSeq
	CreatedAtModSeq ModSeq
	SeqNum          uint32 // Read-only from DB, empty on creation
	CreatedAt       time.Time
	DeletedAt       time.Time // Returned only by watcher or DeletedEntries
	DeletedAtModSeq ModSeq    // Returned only by watcher or DeletedEntries
}

func (e Entry) String() string {
	return fmt.Sprintf("{FolderID: %v, MsgID: %v, UID: %v}", e.FolderID, e.MsgID, e.IMAPUID)
}

func NewEntry(folderID, msgID uuid.UUID, uid uint32, modSeq ModSeq, createdAt time.Time) Entry {
	return Entry{
		FolderID:        folderID,
		MsgID:           msgID,
		IMAPUID:         uid,
		CreatedAtModSeq: modSeq,
		ModSeq:          modSeq,
		CreatedAt:       createdAt,
	}
}
