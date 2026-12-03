package metaonlycore

import (
	"time"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	foldercore "github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	"github.com/foxcpp/maddy-storage/internal/domain/message/searcher"
)

// FoundRow is a single row of the "return all" query. Fields are matched to
// the projections by the "found_row.<field>" aliases.
type FoundRow struct {
	FolderID  []byte
	MessageID []byte
	UID       uint32
	Seq       uint32
	Modseq    int64
	UpdatedAt int64
	TotalSize int64
	DeletedAt *int64
}

// AsModel converts a row of the "return all" query into a searcher.FoundMsg.
func (r *FoundRow) AsModel() (searcher.FoundMsg, error) {
	folderID, err := foldercore.UUIDFromBlob(r.FolderID)
	if err != nil {
		return searcher.FoundMsg{}, err
	}
	msgID, err := foldercore.UUIDFromBlob(r.MessageID)
	if err != nil {
		return searcher.FoundMsg{}, err
	}

	m := searcher.FoundMsg{
		FolderID:  folderID,
		UID:       r.UID,
		SeqNum:    r.Seq,
		ModSeq:    folder.ModSeq(r.Modseq),
		MessageID: msgID,
		UpdatedAt: time.UnixMilli(r.UpdatedAt),
		TotalSize: r.TotalSize,
	}
	if r.DeletedAt != nil {
		m.DeletedAt = time.UnixMilli(*r.DeletedAt)
	}
	return m, nil
}

// AggregatedRow is a single row of the aggregating query. Fields are matched
// to the projections by the "aggregated_row.<field>" aliases.
type AggregatedRow struct {
	FolderID  []byte
	MinUID    uint32
	MaxUID    uint32
	MinSeq    uint32
	MaxSeq    uint32
	Count     uint32
	MaxModSeq int64
	TotalSize int64
}

// AsModel converts a row of the aggregating query into a search result.
func (r *AggregatedRow) AsModel() searcher.SearchResult {
	return searcher.SearchResult{
		Count:     r.Count,
		MinUID:    r.MinUID,
		MaxUID:    r.MaxUID,
		MinSeq:    r.MinSeq,
		MaxSeq:    r.MaxSeq,
		TotalSize: r.TotalSize,
		MaxModSeq: folder.ModSeq(r.MaxModSeq),
	}
}
