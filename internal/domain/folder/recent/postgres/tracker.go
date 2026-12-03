// Package recentpostgres is the PostgreSQL implementation of recent.Tracker,
// the in-progress \Recent set maintained by the IMAP backend.
//
// It mirrors the SQLite sibling (internal/domain/folder/recent/sqlite): only
// the statement assembly and the dialect-specific bits live here, while model
// <-> domain conversion comes from recentcore.
//
// `where` stays here rather than moving to recentcore because it calls `blob`,
// the UUID literal primitive, which is ps.Bytea on this side and j.Blob on the
// SQLite side. That is a deliberate exception to the columns-struct pattern,
// recorded in core-contracts.md §4.
package recentpostgres

import (
	"context"
	"fmt"
	"uuid"

	"github.com/emersion/go-imap/v2"
	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/recent"
	recentcore "github.com/foxcpp/maddy-storage/internal/domain/folder/recent/core"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/kernel"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	ps "github.com/go-jet/jet/v2/postgres"
)

type Tracker struct {
	// TODO: Limit recents set size.
	db sqlcommon.DB
}

func New(db sqlcommon.DB) recent.Tracker {
	return Tracker{db: db}
}

func blob(id uuid.UUID) ps.ByteaExpression {
	return kernel.ULID(id)
}

func where(folderID uuid.UUID, modSeqLe folder.ModSeq) ps.BoolExpression {
	return table.RecentUids.FolderID.EQ(blob(folderID)).
		AND(table.RecentUids.Modseq.LT_EQ(ps.Int(int64(modSeqLe))))
}

func (t Tracker) PopRecents(ctx context.Context, folderID uuid.UUID, modSeqLe folder.ModSeq) (recent.Set, error) {
	var rows []model.RecentUids
	stmt := table.RecentUids.DELETE().
		WHERE(where(folderID, modSeqLe)).
		RETURNING(table.RecentUids.UID)
	if err := t.db.Query(ctx, stmt, &rows); err != nil {
		return recent.Set{}, storeerrors.InternalError{Reason: fmt.Errorf("failed to fetch recent flag state: %w", err)}
	}
	return recentcore.AsSet(rows), nil
}

func (t Tracker) GetRecents(ctx context.Context, folderID uuid.UUID, modSeqLe folder.ModSeq) (recent.Set, error) {
	var rows []model.RecentUids
	stmt := ps.SELECT(table.RecentUids.AllColumns).
		FROM(table.RecentUids).
		WHERE(where(folderID, modSeqLe))
	if err := t.db.Query(ctx, stmt, &rows); err != nil {
		return recent.Set{}, storeerrors.InternalError{Reason: fmt.Errorf("failed to fetch recent flag state: %w", err)}
	}
	return recentcore.AsSet(rows), nil
}

func (t Tracker) insert(ctx context.Context, rows []model.RecentUids) error {
	if len(rows) == 0 {
		return nil
	}

	// A bare ON CONFLICT is valid PostgreSQL and means the same as SQLite's:
	// a duplicate (folder_id, uid) is ignored, keeping the first modseq.
	stmt := table.RecentUids.INSERT(table.RecentUids.AllColumns).
		MODELS(rows).
		ON_CONFLICT().
		DO_NOTHING()
	if _, err := t.db.Exec(ctx, stmt); err != nil {
		return storeerrors.InternalError{Reason: fmt.Errorf("failed to save recent flag state: %w", err)}
	}
	return nil
}

func (t Tracker) AddRecent(ctx context.Context, folderID uuid.UUID, uid imap.UID, modSeq folder.ModSeq) error {
	return t.insert(ctx, []model.RecentUids{recentcore.AsDTO(folderID, uint32(uid), modSeq)})
}

func (t Tracker) AddRecentEntries(ctx context.Context, ents []folder.Entry) error {
	rows := make([]model.RecentUids, len(ents))
	for i, ent := range ents {
		rows[i] = recentcore.AsDTO(ent.FolderID, ent.IMAPUID, ent.ModSeq)
	}
	return t.insert(ctx, rows)
}

func (t Tracker) CountRecent(ctx context.Context, folderID uuid.UUID) (uint32, error) {
	var dest struct{ Count int64 }
	stmt := ps.SELECT(ps.COUNT(ps.STAR).AS("count")).
		FROM(table.RecentUids).
		WHERE(table.RecentUids.FolderID.EQ(blob(folderID)))
	if err := t.db.Query(ctx, stmt, &dest); err != nil {
		return 0, storeerrors.InternalError{Reason: fmt.Errorf("failed to fetch recent flag state: %w", err)}
	}

	return uint32(dest.Count), nil
}

var _ recent.Tracker = Tracker{}
