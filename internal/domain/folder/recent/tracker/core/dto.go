package recentcore

import (
	"uuid"

	"github.com/emersion/go-imap/v2"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
)

// AsDTO converts domain values to the recent_uids row those values describe.
func AsDTO(folderID uuid.UUID, uid uint32, modSeq folder.ModSeq) model.RecentUids {
	return model.RecentUids{
		FolderID: folderID[:],
		UID:      int64(uid),
		Modseq:   int64(modSeq),
	}
}

// AsSet converts recent_uids rows to the IMAP recent set they encode.
//
// Size is the row count, not the size of the UID set: a recent set tracks how
// many messages carry \Recent, and the tracker relies on the two agreeing.
func AsSet(rows []model.RecentUids) recent.Set {
	set := imap.UIDSet{}
	for _, r := range rows {
		set.AddNum(imap.UID(r.UID))
	}
	return recent.Set{Set: set, Size: len(rows)}
}
