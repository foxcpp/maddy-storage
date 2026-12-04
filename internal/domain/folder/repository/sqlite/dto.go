package foldersqlite

import (
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
)

// entryRow is folder_entries plus the sequence number computed by the
// "seqnums" sub-query, see SeqNums.
//
// It embeds the shared model.FolderEntries (the model package is byte-identical
// on both backends) and carries the "entry_row.seq" QRM alias contract, so the
// struct definition is identical in both repositories.
type entryRow struct {
	model.FolderEntries

	// Projected as "entry_row.seq".
	Seq uint32
}

// entriesAsModels converts the queried rows, pairing each row's embedded model
// with its optional sequence number.
func entriesAsModels(rows []entryRow) ([]folder.Entry, error) {
	entries := make([]folder.Entry, len(rows))
	for i := range rows {
		e, err := entryAsModel(&rows[i])
		if err != nil {
			return nil, err
		}
		entries[i] = *e
	}
	return entries, nil
}

// entryAsModel converts one row, keeping the watcher's existing call shape
// (it wraps a changedEntryRow's embedded model).
func entryAsModel(row *entryRow) (*folder.Entry, error) {
	return foldercore.EntryAsModel(&row.FolderEntries, row.Seq)
}
