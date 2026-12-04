package foldercore

import (
	"fmt"
	"time"

	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/pkg/conv"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	"github.com/goccy/go-json"
)

// AsDTO converts a folder to its database row.
func AsDTO(f *folder.Folder) (*model.Folders, error) {
	meta, err := json.Marshal(f.Metadata_)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal metadata for folder %v: %w", f.ID, err)
	}

	var role *string
	if f.Role != folder.RoleNone {
		r := string(f.Role)
		role = &r
	}
	subscribed := int64(0)
	if f.Subscribed {
		subscribed = 1
	}
	var parentID *[]byte
	if f.ParentID != (uuid.UUID{}) {
		p := f.ParentID[:]
		parentID = &p
	}

	return &model.Folders{
		ID:         f.ID[:],
		ParentID:   parentID,
		AccountID:  f.AccountID[:],
		Name:       f.Name,
		Path:       f.Path,
		Role:       role,
		Subscribed: subscribed,
		SortOrder:  int64(f.SortOrder),
		Meta:       meta,
		CreatedAt:  f.CreatedAt.UnixMilli(),
		UpdatedAt:  f.UpdatedAt.UnixMilli(),
	}, nil
}

// AsModel converts a folder row back to the domain entity.
func AsModel(dto *model.Folders) (*folder.Folder, error) {
	f, err := conv.UUIDFromBlob(dto.ID)
	if err != nil {
		return nil, err
	}
	acctID, err := conv.UUIDFromBlob(dto.AccountID)
	if err != nil {
		return nil, err
	}

	fld := &folder.Folder{
		ID:               f,
		AccountID:        acctID,
		Name:             dto.Name,
		Path:             dto.Path,
		Subscribed:       dto.Subscribed != 0,
		SortOrder:        uint(dto.SortOrder),
		CreatedAt:        time.UnixMilli(dto.CreatedAt),
		UpdatedAt:        time.UnixMilli(dto.UpdatedAt),
		InitialUpdatedAt: time.UnixMilli(dto.UpdatedAt),
	}

	if dto.ParentID != nil {
		parentID, err := conv.UUIDFromBlob(*dto.ParentID)
		if err != nil {
			return nil, err
		}
		fld.ParentID = parentID
	}
	if dto.Role != nil {
		fld.Role = folder.Role(*dto.Role)
	}
	if dto.Meta != nil {
		if err := json.Unmarshal(dto.Meta, &fld.Metadata_); err != nil {
			return nil, fmt.Errorf("failed to unmarshal metadata for folder %v: %w", fld.ID, err)
		}
	}

	return fld, nil
}

// FoldersAsModels converts a slice of folder rows.
func FoldersAsModels(dtos []model.Folders) ([]folder.Folder, error) {
	models := make([]folder.Folder, len(dtos))
	for i := range dtos {
		m, err := AsModel(&dtos[i])
		if err != nil {
			return nil, err
		}
		models[i] = *m
	}
	return models, nil
}

// EntryAsDTO converts a folder entry to its database row.
func EntryAsDTO(entry *folder.Entry) model.FolderEntries {
	msgID := entry.MsgID[:]

	return model.FolderEntries{
		FolderID:        entry.FolderID[:],
		MessageID:       &msgID,
		UID:             int64(entry.IMAPUID),
		Modseq:          int64(entry.ModSeq),
		CreatedAtModseq: int64(entry.CreatedAtModSeq),
		CreatedAt:       entry.CreatedAt.UnixMilli(),
	}
}

// EntryAsModel converts a folder entry row plus its optional sequence number
// (zero when the seqnum subquery is not joined) back to the domain entity.
func EntryAsModel(row *model.FolderEntries, seq uint32) (*folder.Entry, error) {
	folderID, err := conv.UUIDFromBlob(row.FolderID)
	if err != nil {
		return nil, err
	}

	entry := &folder.Entry{
		FolderID:        folderID,
		IMAPUID:         uint32(row.UID),
		CreatedAtModSeq: folder.ModSeq(row.CreatedAtModseq),
		ModSeq:          folder.ModSeq(row.Modseq),
		SeqNum:          seq,
		CreatedAt:       time.UnixMilli(row.CreatedAt),
	}

	// message_id is set to NULL by ON DELETE SET NULL when the message is
	// removed.
	if row.MessageID != nil {
		msgID, err := conv.UUIDFromBlob(*row.MessageID)
		if err != nil {
			return nil, err
		}
		entry.MsgID = msgID
	}
	if row.DeletedAt != nil {
		entry.DeletedAt = time.UnixMilli(*row.DeletedAt)
	}
	if row.DeletedAtModseq != nil {
		entry.DeletedAtModSeq = folder.ModSeq(*row.DeletedAtModseq)
	}

	return entry, nil
}
