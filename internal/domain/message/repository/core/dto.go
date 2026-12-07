package messagecore

import (
	"fmt"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/message"
	foldercore "github.com/foxcpp/maddy-storage/internal/pkg/conv"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/table"
	j "github.com/go-jet/jet/v2/sqlite"
	"github.com/goccy/go-json"
)

// AsDTO converts a message and its parts to their database rows.
func AsDTO(m *message.Msg) (*model.Messages, []model.MessageFlags, []model.MessageParts, error) {
	metaJSON, err := json.Marshal(m.Meta)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to marshal metadata: %w", err)
	}
	contentJSON, err := json.Marshal(m.Content)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to marshal content data: %w", err)
	}

	msg := &model.Messages{
		ID: m.ID[:],
		// IMAP internal date, there is no separate field in message.Msg.
		Date:            m.ReceivedAt,
		ReceivedAt:      m.ReceivedAt,
		TotalSize:       int64(m.TotalSize),
		Modseq:          int64(m.ModSeq),
		CreatedAtModseq: int64(m.CreatedAtModSeq),
		CreatedAt:       m.CreatedAt.UnixMilli(),
		UpdatedAt:       m.UpdatedAt.UnixMilli(),
		Meta:            metaJSON,
		Content:         contentJSON,
	}

	AsDTOEnvelopeColumns(m.Content, msg)

	flags := FlagsAsDTO(m.ID, m.Flags)

	parts := make([]model.MessageParts, len(m.Parts))
	for i, p := range m.Parts {
		partJSON, err := json.Marshal(p.Content)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to marshal part content data: %w", err)
		}

		infoJSON, err := json.Marshal(p.Info)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to marshal part compression info: %w", err)
		}

		parts[i] = model.MessageParts{
			ID:           p.ID[:],
			MessageID:    m.ID[:],
			Order:        int64(p.Order),
			Path:         p.Path.String(),
			Content:      partJSON,
			CompressInfo: infoJSON,
			Inline:       NilIfNil(p.Inline),
		}
		if p.ExternalBlobID != "" {
			parts[i].ExternalBlobID = &p.ExternalBlobID
		}
	}

	return msg, flags, parts, nil
}

// AsDTOEnvelopeColumns fills the denormalized envelope columns on the messages
// row. They exist so the searcher can filter and sort without reading the
// content blob; the blob itself stays the source of truth.
//
// The values mirror json_extract(content, ...) exactly rather than being
// normalised, because the searcher's ordering depends on the distinction
// between a missing value and an empty one:
//
//   - a NULL column means the JSON path is absent (no envelope, or an empty
//     address list), which is what sorts NULLS FIRST;
//   - an empty string means the path exists but holds "", which is a distinct
//     and later sort position;
//   - a zero date is stored as-is rather than dropped, so that the sent-date
//     sort orders it first (as the JSON text did) while the filters can still
//     NULLIF it away in favour of received_at.
func AsDTOEnvelopeColumns(content *message.ContentData, msg *model.Messages) {
	if content == nil || content.Envelope == nil {
		return
	}
	env := content.Envelope

	date := env.Date
	msg.EnvelopeDate = &date

	msg.FromAddr, msg.FromName = FirstAddress(env.From)
	msg.ToAddr, msg.ToName = FirstAddress(env.To)
	msg.CcAddr, _ = FirstAddress(env.Cc)
}

// FirstAddress splits the first address of a list into its address and display
// name parts, both NULL only when the list is empty.
func FirstAddress(addrs []*message.Address) (addr, name *string) {
	if len(addrs) == 0 || addrs[0] == nil {
		return nil, nil
	}

	a, n := addrs[0].Address, addrs[0].Name
	return &a, &n
}

// FlagsAsDTO converts flag strings into message_flags rows for one message.
func FlagsAsDTO(id uuid.UUID, flags []string) []model.MessageFlags {
	dtos := make([]model.MessageFlags, len(flags))
	for i, f := range flags {
		dtos[i] = model.MessageFlags{MessageID: id[:], Flag: f}
	}
	return dtos
}

// NilIfNil maps a nil slice to SQL NULL; an empty non-nil slice is stored as is.
func NilIfNil(b []byte) *[]byte {
	if b == nil {
		return nil
	}
	return &b
}

// PartialMsgColumnList is the projection a partial fetch selects. It stays in
// core because it names generated table columns, which are cross-dialect
// aliases even though the tables themselves are not.
func PartialMsgColumnList(partial message.PartialMsgMask) j.ColumnList {
	if partial == message.PartialMsgFull {
		return table.Messages.AllColumns
	}

	columns := j.ColumnList{
		table.Messages.ID,
		table.Messages.Date,
		table.Messages.ReceivedAt,
		table.Messages.TotalSize,
		table.Messages.Modseq,
		table.Messages.CreatedAtModseq,
		table.Messages.CreatedAt,
		table.Messages.UpdatedAt,
	}

	if partial.Has(message.PartialMsgMetadata) {
		columns = append(columns, table.Messages.Meta)
	}

	if partial.Has(message.PartialMsgContent) {
		columns = append(columns, table.Messages.Content)
	}

	return columns
}

// AsModel converts the queried rows back into a message.
func AsModel(partial message.PartialMsgMask, dto *model.Messages, flags []model.MessageFlags, parts []model.MessageParts) (*message.Msg, error) {
	id, err := foldercore.UUIDFromBlob(dto.ID)
	if err != nil {
		return nil, err
	}

	msg := &message.Msg{
		Partial:         partial,
		ID:              id,
		CreatedAtModSeq: folder.ModSeq(dto.CreatedAtModseq),
		ModSeq:          folder.ModSeq(dto.Modseq),
		ReceivedAt:      dto.ReceivedAt,
		TotalSize:       uint32(dto.TotalSize),
		CreatedAt:       time.UnixMilli(dto.CreatedAt),
		UpdatedAt:       time.UnixMilli(dto.UpdatedAt),
	}

	if partial.Has(message.PartialMsgMetadata) {
		if err := json.Unmarshal(dto.Meta, &msg.Meta); err != nil {
			return nil, fmt.Errorf("failed to unmarshal metadata: %w", err)
		}
		if msg.Meta == nil {
			return nil, fmt.Errorf("nil metadata")
		}
	}

	if partial.Has(message.PartialMsgContent) {
		if err := json.Unmarshal(dto.Content, &msg.Content); err != nil {
			return nil, fmt.Errorf("failed to unmarshal msg content: %w", err)
		}
		if msg.Content == nil {
			return nil, fmt.Errorf("nil message content data")
		}
	}

	if partial.Has(message.PartialMsgFlags) {
		msg.Flags = make([]string, len(flags))
		for i, f := range flags {
			msg.Flags[i] = f.Flag
		}
	}

	if partial.Has(message.PartialMsgParts) {
		msg.Parts = make([]message.Part, len(parts))
		for i, p := range parts {
			partID, err := foldercore.UUIDFromBlob(p.ID)
			if err != nil {
				return nil, err
			}
			path, err := message.PathFromString(p.Path)
			if err != nil {
				return nil, fmt.Errorf("failed to unmarshal part %v path: %w", partID, err)
			}

			msg.Parts[i] = message.Part{
				ID:    partID,
				Order: int(p.Order),
				Path:  path,
			}
			if p.Inline != nil {
				msg.Parts[i].Inline = *p.Inline
			}
			if p.ExternalBlobID != nil {
				msg.Parts[i].ExternalBlobID = *p.ExternalBlobID
			}

			if err := json.Unmarshal(p.Content, &msg.Parts[i].Content); err != nil {
				return nil, fmt.Errorf("failed to unmarshal part %v content data: %w", partID, err)
			}

			// The column is NOT NULL DEFAULT '{}', so an empty value should not
			// occur; the guard keeps a hand-written or pre-migration row loading.
			if len(p.CompressInfo) != 0 {
				if err := json.Unmarshal(p.CompressInfo, &msg.Parts[i].Info); err != nil {
					return nil, fmt.Errorf("failed to unmarshal part %v compression info: %w", partID, err)
				}
			}
		}
	}

	return msg, nil
}

// Rejected is the decision half of acceptGuarded: given the modseqs of the ids
// that passed the guard, it returns the ids the guard rejected, walked from the
// input slice (not the map) so that MODIFIED responses are stable and
// predictable (RFC 7162 §3.1.3).
//
// A nil modSeqLe means there is no guard: nothing is rejected. A guessed value
// would silently lock or reject messages that should not be touched. Duplicate
// inputs are reported once.
func Rejected(ids []uuid.UUID, prev map[uuid.UUID]folder.ModSeq, modSeqLe *folder.ModSeq) []uuid.UUID {
	if modSeqLe == nil {
		return nil
	}

	seen := make(map[uuid.UUID]struct{}, len(ids))
	var rejected []uuid.UUID
	for _, id := range ids {
		if _, ok := prev[id]; ok {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		rejected = append(rejected, id)
	}
	return rejected
}
