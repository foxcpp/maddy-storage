package folderpostgres

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime/trace"
	"sort"
	"strings"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"github.com/foxcpp/maddy-storage/internal/pkg/conv"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	ps "github.com/go-jet/jet/v2/postgres"
	"github.com/go-jet/jet/v2/qrm"
)

type repo struct {
	db       sqlcommon.DB
	executor sqlcommon.Tx
}

func New(db sqlcommon.DB) folder.Repo {
	return repo{
		db:       db,
		executor: db,
	}
}

func NewTx(tx sqlcommon.Tx) folder.Repo {
	return repo{
		executor: tx,
	}
}

var _ folder.Repo = &repo{}

func (r repo) inTx(ctx context.Context, readOnly bool, fn func(r repo) error) error {
	if r.db == nil {
		contextlib.Logger(ctx).Debug("nested transactions not supported, reusing outer transaction")
		return fn(r)
	}

	return r.db.Tx(ctx, readOnly, func(tx sqlcommon.Tx) error {
		return fn(repo{
			// db: nil  To prevent accidental query leak outside of used transaction.
			executor: tx,
		})
	})
}

func (r repo) getOne(ctx context.Context, where ps.BoolExpression) (*folder.Folder, error) {
	var dto model.Folders

	stmt := ps.SELECT(table.Folders.AllColumns).
		FROM(table.Folders).
		WHERE(where).
		LIMIT(1)
	if err := r.executor.Query(ctx, stmt, &dto); err != nil {
		if errors.Is(err, qrm.ErrNoRows) {
			return nil, folder.ErrNotFound
		}
		return nil, storeerrors.InternalError{Reason: err}
	}

	m, err := foldercore.AsModel(&dto)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}
	return m, nil
}

func (r repo) GetByID(ctx context.Context, id uuid.UUID) (*folder.Folder, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.GetByID").End()

	return r.getOne(ctx, table.Folders.ID.EQ(postgres.UUID(id)))
}

func (r repo) GetByPath(ctx context.Context, accountID uuid.UUID, path string) (*folder.Folder, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.GetByPath").End()

	return r.getOne(ctx, table.Folders.AccountID.EQ(postgres.UUID(accountID)).
		AND(table.Folders.Path.EQ(ps.String(path))))
}

func (r repo) getByRegexp(ctx context.Context, accountID uuid.UUID, f folder.Filter, order folder.Order, regex *regexp.Regexp) ([]folder.Folder, error) {
	prefix, complete := regex.LiteralPrefix()

	var prefixCond ps.BoolExpression
	if complete && foldercore.IsAnchored(regex.String()) {
		// The pattern names exactly one path, "path =" can use the unique
		// index while LIKE cannot. LiteralPrefix ignores the anchors, so the
		// "complete" flag alone is not enough (it is true for "^abc$").
		prefixCond = table.Folders.Path.EQ(ps.String(prefix))
	} else {
		prefixCond = postgres.LikeEscape(table.Folders.Path, foldercore.EscapeLike.Replace(prefix)+"%", `\`)
	}

	var dtos []model.Folders
	stmt := ps.SELECT(table.Folders.AllColumns).
		FROM(table.Folders).
		WHERE(foldercore.AccountWhere(accountID, &f, columnsFrom(table.Folders), postgresHelpersImpl, prefixCond)).
		ORDER_BY(foldercore.OrderKey(order, columnsFrom(table.Folders))...)
	if err := r.executor.Query(ctx, stmt, &dtos); err != nil {
		return nil, err
	}

	models, err := foldercore.FoldersAsModels(dtos)
	if err != nil {
		return nil, err
	}

	filtered := models[:0]
	for _, m := range models {
		if regex.MatchString(m.Path) {
			filtered = append(filtered, m)
		}
	}
	return filtered, nil
}

func (r repo) GetByAccount(ctx context.Context, accountID uuid.UUID, f folder.Filter, order folder.Order) ([]folder.Folder, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.GetByAccount").End()

	var (
		models []folder.Folder
		err    error
	)
	switch len(f.PathRegex) {
	case 0:
		var dtos []model.Folders
		stmt := ps.SELECT(table.Folders.AllColumns).
			FROM(table.Folders).
			WHERE(foldercore.AccountWhere(accountID, &f, columnsFrom(table.Folders), postgresHelpersImpl)).
			ORDER_BY(foldercore.OrderKey(order, columnsFrom(table.Folders))...)
		if err = r.executor.Query(ctx, stmt, &dtos); err == nil {
			models, err = foldercore.FoldersAsModels(dtos)
		}
	case 1:
		models, err = r.getByRegexp(ctx, accountID, f, order, f.PathRegex[0])
	default:
		// A folder matching several patterns must be returned once.
		seen := make(map[uuid.UUID]struct{})
		err = r.inTx(ctx, true, func(tx repo) error {
			for _, re := range f.PathRegex {
				found, err := tx.getByRegexp(ctx, accountID, f, order, re)
				if err != nil {
					return err
				}
				for _, m := range found {
					if _, ok := seen[m.ID]; ok {
						continue
					}
					seen[m.ID] = struct{}{}
					models = append(models, m)
				}
			}
			return nil
		})
	}
	if err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	if models == nil {
		models = []folder.Folder{}
	}
	return models, nil
}

func (r repo) CountByAccount(ctx context.Context, accountID uuid.UUID, f folder.Filter) (int, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.CountByAccount").End()

	if len(f.PathRegex) == 0 {
		var dest struct{ Count int64 }
		stmt := ps.SELECT(ps.COUNT(ps.STAR).AS("count")).
			FROM(table.Folders).
			WHERE(foldercore.AccountWhere(accountID, &f, columnsFrom(table.Folders), postgresHelpersImpl))
		if err := r.executor.Query(ctx, stmt, &dest); err != nil {
			return 0, storeerrors.InternalError{Reason: err}
		}
		return int(dest.Count), nil
	}

	// Regexps are matched in Go, so folders have to be fetched anyway.
	found, err := r.GetByAccount(ctx, accountID, f, folder.OrderByCreatedAt)
	if err != nil {
		return 0, err
	}
	return len(found), nil
}

func (r repo) GetByPrefix(ctx context.Context, accountID uuid.UUID, f folder.Filter, prefixes ...string) ([]folder.Folder, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.GetByPrefix").End()

	found := make(map[uuid.UUID]folder.Folder)

	err := r.inTx(ctx, true, func(tx repo) error {
		for _, p := range prefixes {
			prefixCond := table.Folders.Path.EQ(ps.String(p)).
				OR(postgres.LikeEscape(table.Folders.Path, foldercore.EscapeLike.Replace(p)+folder.PathSeparator+"%", `\`))

			var dtos []model.Folders
			stmt := ps.SELECT(table.Folders.AllColumns).
				FROM(table.Folders).
				WHERE(foldercore.AccountWhere(accountID, &f, columnsFrom(table.Folders), postgresHelpersImpl, prefixCond))
			if err := tx.executor.Query(ctx, stmt, &dtos); err != nil {
				return err
			}

			models, err := foldercore.FoldersAsModels(dtos)
			if err != nil {
				return err
			}
			for _, m := range models {
				found[m.ID] = m
			}
		}
		return nil
	})
	if err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	models := make([]folder.Folder, 0, len(found))
	for _, m := range found {
		models = append(models, m)
	}
	sort.Slice(models, func(i, j int) bool {
		return models[i].CreatedAt.Before(models[j].CreatedAt)
	})

	return models, nil
}

func (r repo) Create(ctx context.Context, f *folder.Folder) error {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.Create").End()

	dto, err := foldercore.AsDTO(f)
	if err != nil {
		return storeerrors.InternalError{Reason: err}
	}

	stmt := table.Folders.INSERT(table.Folders.AllColumns).MODEL(dto)
	if _, err := r.executor.Exec(ctx, stmt); err != nil {
		if postgres.IsUniqueConstraintError(err) {
			return folder.ErrAlreadyExists
		}
		if postgres.IsForeignConstraintError(err) {
			if f.ParentID == (uuid.UUID{}) {
				return storeerrors.LogicError{Text: "user account does not exist"}
			}
			return storeerrors.LogicError{Text: "parent folder does not exist"}
		}
		return storeerrors.InternalError{Reason: err}
	}

	return nil
}

func (r repo) Update(ctx context.Context, f *folder.Folder) error {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.Update").End()

	dto, err := foldercore.AsDTO(f)
	if err != nil {
		return storeerrors.InternalError{Reason: err}
	}

	stmt := table.Folders.UPDATE(table.Folders.Subscribed, table.Folders.Role).
		MODEL(dto).
		WHERE(table.Folders.ID.EQ(postgres.UUID(f.ID)).
			AND(table.Folders.UpdatedAt.EQ(ps.Int64(f.InitialUpdatedAt.UnixMilli()))))
	res, err := r.executor.Exec(ctx, stmt)
	if err != nil {
		return storeerrors.InternalError{Reason: err}
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return folder.ErrNotFound // XXX: Figure out a way to differentiate OCC failure from missing object
	}

	return nil
}

func (r repo) Delete(ctx context.Context, folderID uuid.UUID) error {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.Delete").End()

	stmt := table.Folders.DELETE().WHERE(table.Folders.ID.EQ(postgres.UUID(folderID)))
	if _, err := r.executor.Exec(ctx, stmt); err != nil {
		if postgres.IsForeignConstraintError(err) {
			return folder.ErrHasChildren
		}
		return storeerrors.InternalError{Reason: err}
	}

	return nil
}

func (r repo) RenameMove(
	ctx context.Context, accountID uuid.UUID,
	oldParent, newParent *folder.Folder,
	oldName, newName string,
) ([]folder.RenamedFolder, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.RenameMove").End()

	oldPath, newPath := oldName, newName
	oldParentCond := table.Folders.ParentID.IS_NULL()
	newParentID := ps.ByteaExp(ps.NULL)
	if oldParent != nil {
		oldPath = oldParent.Path + folder.PathSeparator + oldName
		oldParentCond = table.Folders.ParentID.EQ(postgres.UUID(oldParent.ID))
	}
	if newParent != nil {
		newPath = newParent.Path + folder.PathSeparator + newName
		newParentID = postgres.UUID(newParent.ID)
	}

	var data []model.Folders

	err := r.inTx(ctx, false, func(tx repo) error {
		// 1. Change parent, update path and name.
		var moved []model.Folders
		stmt := table.Folders.UPDATE().
			SET(
				table.Folders.ParentID.SET(newParentID),
				table.Folders.Path.SET(ps.String(newPath)),
				table.Folders.Name.SET(ps.String(newName)),
			).
			WHERE(table.Folders.AccountID.EQ(postgres.UUID(accountID)). // Constraints below are redundant for consistency.
											AND(oldParentCond).
											AND(table.Folders.Path.EQ(ps.String(oldPath))).
											AND(table.Folders.Name.EQ(ps.String(oldName)))).
			RETURNING(table.Folders.ID, table.Folders.Path)
		if err := tx.executor.Query(ctx, stmt, &moved); err != nil {
			if postgres.IsUniqueConstraintError(err) {
				return folder.ErrAlreadyExists
			}
			if postgres.IsForeignConstraintError(err) {
				return storeerrors.NotExistsError{Text: "parent folder does not exist"}
			}
			return storeerrors.InternalError{Reason: err}
		}
		if len(moved) == 0 {
			return folder.ErrNotFound
		}

		// 2. Update path for children directories (parent_id stays the same).
		children := make([]model.Folders, 0, len(moved))
		stmt = table.Folders.UPDATE().
			SET(table.Folders.Path.SET(
				ps.String(newPath).CONCAT(ps.SUBSTR(table.Folders.Path, ps.Int(int64(len(oldPath)+1)))),
			)).
			WHERE(table.Folders.AccountID.EQ(postgres.UUID(accountID)).
				AND(postgres.LikeEscape(table.Folders.Path, foldercore.EscapeLike.Replace(oldPath)+folder.PathSeparator+"%", `\`))).
			RETURNING(table.Folders.ID, table.Folders.Path)
		if err := tx.executor.Query(ctx, stmt, &children); err != nil {
			if postgres.IsUniqueConstraintError(err) { // Pretty much should be impossible, but check just in case.
				return folder.ErrAlreadyExists
			}
			return storeerrors.InternalError{Reason: err}
		}

		data = append(children, moved...)
		return nil
	})
	if err != nil {
		if postgres.IsForeignConstraintError(err) {
			return nil, storeerrors.NotExistsError{Text: "parent folder does not exist"}
		}
		return nil, err
	}

	res := make([]folder.RenamedFolder, len(data))
	for i, f := range data {
		id, err := conv.UUIDFromBlob(f.ID)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: err}
		}
		res[i] = folder.RenamedFolder{
			ID:      id,
			OldPath: strings.Replace(f.Path, newPath, oldPath, 1),
			NewPath: f.Path,
		}
	}

	return res, nil
}

func (r repo) DeleteTree(ctx context.Context, accountID uuid.UUID, root string) ([]folder.DeletedFolder, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.DeleteTree").End()

	var data []model.Folders

	stmt := table.Folders.DELETE().
		WHERE(table.Folders.AccountID.EQ(postgres.UUID(accountID)).
			AND(table.Folders.Path.EQ(ps.String(root)).
				OR(postgres.LikeEscape(table.Folders.Path, foldercore.EscapeLike.Replace(root)+folder.PathSeparator+"%", `\`)))).
		RETURNING(table.Folders.ID, table.Folders.Path)
	if err := r.executor.Query(ctx, stmt, &data); err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	deleted := make([]folder.DeletedFolder, len(data))
	for i, d := range data {
		id, err := conv.UUIDFromBlob(d.ID)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: err}
		}
		deleted[i] = folder.DeletedFolder{ID: id, Path: d.Path}
	}

	return deleted, nil
}

// seqNums returns a sub-query numbering entries of the folders the way they
// were visible at the specified state. Exposed columns are "folder_id", "uid"
// and "seq". If folders is empty, all folders are numbered.
//
// The WHERE clause comes from the shared foldercore.SeqNumsWhere; this is only
// the statement shell, which must stay per-dialect because AS/AsTable yield the
// dialect's ReadableTable/SelectTable types.
func seqNums(folders []uuid.UUID, at *folder.ModSeqState, maxUID uint32) (
	sub ps.SelectTable, folderID ps.ColumnBytea, uid, seq ps.ColumnInteger) {
	e := table.FolderEntries.AS("seqnums_entries")

	sub = ps.SELECT(
		e.FolderID,
		e.UID,
		ps.ROW_NUMBER().OVER(ps.PARTITION_BY(e.FolderID).ORDER_BY(e.UID)).AS("seq"),
	).
		FROM(e).
		WHERE(foldercore.SeqNumsWhere(entryColumnsFrom(e), folders, at, maxUID, postgresHelpersImpl)).
		AsTable("seqnums")

	return sub, e.FolderID.From(sub), e.UID.From(sub), ps.IntegerColumn("seq").From(sub)
}

// entriesQuery describes the part of a query shared by everything that selects
// folder entries by range.
type entriesQuery struct {
	from  ps.ReadableTable
	where ps.BoolExpression
	seq   ps.ColumnInteger // only if the sequence numbers are joined
}

func newEntriesQuery(folderID uuid.UUID, ranges folder.Range, withSeq bool) entriesQuery {
	e := table.FolderEntries

	q := entriesQuery{
		from:  e,
		where: e.FolderID.EQ(postgres.UUID(folderID)),
	}

	switch {
	case withSeq:
		sub, subFolder, subUID, subSeq := seqNums([]uuid.UUID{folderID}, ranges.At, ranges.MaxUID())
		q.from = e.INNER_JOIN(sub, subUID.EQ(e.UID).AND(subFolder.EQ(e.FolderID)))
		q.seq = subSeq
	case ranges.At != nil:
		q.where = q.where.AND(foldercore.VisibleAt(entryColumnsFrom(e), ranges.At))
	default:
		q.where = q.where.AND(e.DeletedAtModseq.IS_NULL())
	}

	// A sequence-number range applies to the computed seq column; a UID range
	// applies to folder_entries.uid. Resolving the column here keeps the shared
	// RangeConds dialect-neutral.
	col := e.UID
	if ranges.SeqNum {
		col = q.seq
	}
	if cond := foldercore.RangeConds(ranges, col); cond != nil {
		q.where = q.where.AND(cond)
	}

	return q
}

func (r repo) CreateEntry(ctx context.Context, entry ...folder.Entry) error {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.CreateEntry").End()

	if len(entry) == 0 {
		return nil
	}

	dtos := make([]model.FolderEntries, len(entry))
	for i := range entry {
		dtos[i] = foldercore.EntryAsDTO(&entry[i])
	}

	stmt := table.FolderEntries.INSERT(table.FolderEntries.AllColumns).MODELS(dtos)
	if _, err := r.executor.Exec(ctx, stmt); err != nil {
		if postgres.IsForeignConstraintError(err) {
			return folder.ErrDanglingEntry
		}
		return storeerrors.InternalError{Reason: err}
	}

	// One statement covers the whole batch, which may span folders (MOVE's
	// target, or an append to several folders). The allocated modseq is carried
	// by the entries themselves; CreateEntry has no modSeq parameter.
	folderIDs := make([]uuid.UUID, 0, len(entry))
	maxModSeq := folder.ModSeq(0)
	for i := range entry {
		if entry[i].ModSeq > maxModSeq {
			maxModSeq = entry[i].ModSeq
		}
		folderIDs = append(folderIDs, entry[i].FolderID)
	}
	if err := BumpHighestModSeq(ctx, r.executor, folderIDs, maxModSeq); err != nil {
		return err
	}

	return nil
}

func (r repo) ReplaceEntries(ctx context.Context, old []folder.Entry, new []folder.Entry, modSeq folder.ModSeq) error {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.ReplaceEntries").End()

	return r.inTx(ctx, false, func(tx repo) error {
		var tombstoned []uuid.UUID
		for _, ent := range old {
			stmt := table.FolderEntries.UPDATE().
				SET(
					table.FolderEntries.DeletedAt.SET(ps.Int64(time.Now().UnixMilli())),
					table.FolderEntries.DeletedAtModseq.SET(ps.Int(int64(modSeq))),
				).
				WHERE(table.FolderEntries.FolderID.EQ(postgres.UUID(ent.FolderID)).
					AND(table.FolderEntries.MessageID.EQ(postgres.UUID(ent.MsgID))).
					AND(table.FolderEntries.DeletedAt.IS_NULL()))
			res, err := tx.executor.Exec(ctx, stmt)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err == nil && n > 0 {
				tombstoned = append(tombstoned, ent.FolderID)
			}
		}

		// A tombstoned entry is a visible change in its source folder, so MOVE
		// raises both the source and the target counter. CreateEntry below bumps
		// the target folders.
		if err := BumpHighestModSeq(ctx, tx.executor, tombstoned, modSeq); err != nil {
			return err
		}

		return tx.CreateEntry(ctx, new...)
	})
}

func (r repo) selectEntries(ctx context.Context, q entriesQuery) ([]folder.Entry, error) {
	proj := ps.ProjectionList{table.FolderEntries.AllColumns}
	if q.seq != nil {
		proj = append(proj, q.seq.AS("entry_row.seq"))
	}

	var rows []entryRow
	stmt := ps.SELECT(proj[0], proj[1:]...).
		FROM(q.from).
		WHERE(q.where).
		ORDER_BY(table.FolderEntries.UID)
	if err := r.executor.Query(ctx, stmt, &rows); err != nil {
		return nil, fmt.Errorf("find: %w", err)
	}

	return entriesAsModels(rows)
}

func (r repo) GetEntryByRange(ctx context.Context, folderID uuid.UUID, ranges folder.Range, returnSeq bool) ([]folder.Entry, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.GetEntryByRange").End()

	return r.selectEntries(ctx, newEntriesQuery(folderID, ranges, ranges.SeqNum || returnSeq))
}

func (r repo) GetEntryByIDs(ctx context.Context, folderID uuid.UUID, msgIDs []uuid.UUID) ([]folder.Entry, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.GetEntryByIDs").End()

	if len(msgIDs) == 0 {
		return []folder.Entry{}, nil
	}

	return r.selectEntries(ctx, entriesQuery{
		from: table.FolderEntries,
		where: table.FolderEntries.FolderID.EQ(postgres.UUID(folderID)).
			AND(table.FolderEntries.MessageID.IN(postgres.UUIDList(msgIDs)...)).
			AND(table.FolderEntries.DeletedAt.IS_NULL()),
	})
}

func (r repo) CountEntryByRange(ctx context.Context, folderID uuid.UUID, ranges folder.Range) (int, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.CountEntryByRange").End()

	q := newEntriesQuery(folderID, ranges, ranges.SeqNum)

	var dest struct{ Count int64 }
	stmt := ps.SELECT(ps.COUNT(ps.STAR).AS("count")).
		FROM(q.from).
		WHERE(q.where)
	if err := r.executor.Query(ctx, stmt, &dest); err != nil {
		return 0, err
	}

	return int(dest.Count), nil
}

func (r repo) DeleteEntryByIDs(ctx context.Context, folderID uuid.UUID, ids []uuid.UUID, modSeq folder.ModSeq) ([]folder.Entry, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.DeleteEntryByIDs").End()

	if len(ids) == 0 {
		return []folder.Entry{}, nil
	}

	var rows []entryRow
	stmt := table.FolderEntries.UPDATE().
		SET(
			table.FolderEntries.DeletedAt.SET(ps.Int64(time.Now().UnixMilli())),
			table.FolderEntries.DeletedAtModseq.SET(ps.Int(int64(modSeq))),
		).
		WHERE(table.FolderEntries.FolderID.EQ(postgres.UUID(folderID)).
			AND(table.FolderEntries.MessageID.IN(postgres.UUIDList(ids)...)).
			AND(table.FolderEntries.DeletedAt.IS_NULL())).
		RETURNING(table.FolderEntries.AllColumns)
	if err := r.executor.Query(ctx, stmt, &rows); err != nil {
		return nil, err
	}

	// Only a delete that actually affected rows is a change: an idempotent
	// delete must not inflate HIGHESTMODSEQ, or the client re-fetches and learns
	// nothing.
	if len(rows) > 0 {
		if err := BumpHighestModSeq(ctx, r.executor, []uuid.UUID{folderID}, modSeq); err != nil {
			return nil, err
		}
	}

	return entriesAsModels(rows)
}

func (r repo) DeleteEntryByRange(ctx context.Context, folderID uuid.UUID, ranges folder.Range, returnSeq bool, modSeq folder.ModSeq) ([]folder.Entry, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.DeleteEntryByRange").End()

	var deleted []folder.Entry

	err := r.inTx(ctx, false, func(tx repo) error {
		entries, err := tx.GetEntryByRange(ctx, folderID, ranges, returnSeq)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return nil
		}

		uids := make([]ps.Expression, len(entries))
		for i, e := range entries {
			uids[i] = ps.Int(int64(e.IMAPUID))
		}

		now := time.Now()

		var rows []model.FolderEntries
		stmt := table.FolderEntries.UPDATE().
			SET(
				table.FolderEntries.DeletedAt.SET(ps.Int64(now.UnixMilli())),
				table.FolderEntries.DeletedAtModseq.SET(ps.Int(int64(modSeq))),
			).
			WHERE(table.FolderEntries.FolderID.EQ(postgres.UUID(folderID)).
				AND(table.FolderEntries.UID.IN(uids...)).
				AND(table.FolderEntries.DeletedAt.IS_NULL())).
			RETURNING(table.FolderEntries.UID)
		if err := tx.executor.Query(ctx, stmt, &rows); err != nil {
			return err
		}

		// Guarded like DeleteEntryByIDs: a range that matched nothing (or only
		// already-deleted entries) is not a change.
		if len(rows) > 0 {
			if err := BumpHighestModSeq(ctx, tx.executor, []uuid.UUID{folderID}, modSeq); err != nil {
				return err
			}
		}

		updated := make(map[uint32]struct{}, len(rows))
		for _, row := range rows {
			updated[uint32(row.UID)] = struct{}{}
		}
		for _, e := range entries {
			if _, ok := updated[e.IMAPUID]; ok {
				e.DeletedAt = now
				deleted = append(deleted, e)
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	if deleted == nil {
		deleted = []folder.Entry{}
	}
	return deleted, nil
}

func (r repo) UsedFlags(ctx context.Context, folderID uuid.UUID, at *folder.ModSeqState) ([]string, error) {
	// "SELECT DISTINCT flag ... ORDER BY created_at" is rejected by PostgreSQL
	// (SQLSTATE 42P10: for SELECT DISTINCT, ORDER BY expressions must appear in
	// the select list). The query means "each used flag, ordered by when it was
	// first seen", which is GROUP BY flag ORDER BY MIN(created_at); spelling it
	// that way is both portable and unambiguous about which created_at orders
	// the distinct rows.
	var rows []struct {
		Flag      string
		FirstSeen int64
	}

	firstSeen := ps.MIN(table.FolderEntries.CreatedAt)
	stmt := ps.SELECT(
		table.MessageFlags.Flag.AS("flag"),
		firstSeen.AS("firstseen"),
	).
		FROM(table.FolderEntries.INNER_JOIN(table.MessageFlags,
			table.FolderEntries.MessageID.EQ(table.MessageFlags.MessageID))).
		WHERE(table.FolderEntries.FolderID.EQ(postgres.UUID(folderID)).
			AND(table.FolderEntries.DeletedAt.IS_NULL()).
			AND(foldercore.VisibleAt(entryColumnsFrom(table.FolderEntries), at))).
		GROUP_BY(table.MessageFlags.Flag).
		ORDER_BY(firstSeen)
	if err := r.executor.Query(ctx, stmt, &rows); err != nil {
		return nil, fmt.Errorf("failed to fetch used flags for folder %v: %w", folderID, err)
	}

	flags := make([]string, len(rows))
	for i, row := range rows {
		flags[i] = row.Flag
	}
	return flags, nil
}

func (r repo) DeletedEntries(ctx context.Context, folderID uuid.UUID, deletedLt time.Time, limit int) ([]folder.Entry, error) {
	var rows []entryRow
	stmt := ps.SELECT(table.FolderEntries.AllColumns).
		FROM(table.FolderEntries).
		WHERE(table.FolderEntries.FolderID.EQ(postgres.UUID(folderID)).
			AND(table.FolderEntries.DeletedAt.LT(ps.Int64(deletedLt.UnixMilli())))).
		ORDER_BY(table.FolderEntries.DeletedAt).
		LIMIT(int64(limit))
	if err := r.executor.Query(ctx, stmt, &rows); err != nil {
		return nil, err
	}

	return entriesAsModels(rows)
}

// PurgeDeletedEntries permanently removes the tombstones of the given UIDs that
// are still deleted and older than deletedLt. The cutoff guards against removing
// an entry that was re-created and deleted again after the caller inspected it,
// which would drop a message reference the caller never saw.
func (r repo) PurgeDeletedEntries(ctx context.Context, folderID uuid.UUID, uids []uint32, deletedLt time.Time) ([]folder.Entry, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.PurgeDeletedEntries").End()

	if len(uids) == 0 {
		return []folder.Entry{}, nil
	}

	uidExprs := make([]ps.Expression, len(uids))
	for i, uid := range uids {
		uidExprs[i] = ps.Int(int64(uid))
	}

	var rows []entryRow
	stmt := table.FolderEntries.DELETE().
		WHERE(table.FolderEntries.FolderID.EQ(postgres.UUID(folderID)).
			AND(table.FolderEntries.UID.IN(uidExprs...)).
			AND(table.FolderEntries.DeletedAt.IS_NOT_NULL()).
			AND(table.FolderEntries.DeletedAt.LT(ps.Int64(deletedLt.UnixMilli())))).
		RETURNING(table.FolderEntries.AllColumns)
	if err := r.executor.Query(ctx, stmt, &rows); err != nil {
		return nil, err
	}

	return entriesAsModels(rows)
}

func (r repo) TouchEntries(ctx context.Context, folderID uuid.UUID, ids []uuid.UUID, modSeq folder.ModSeq) (map[uuid.UUID]folder.ModSeq, error) {
	resMap := make(map[uuid.UUID]folder.ModSeq, len(ids))
	if len(ids) == 0 {
		return resMap, nil
	}

	var rows []model.FolderEntries
	stmt := table.FolderEntries.UPDATE().
		SET(table.FolderEntries.Modseq.SET(
			postgres.Greatest(table.FolderEntries.Modseq, ps.Int(int64(modSeq))),
		)).
		WHERE(table.FolderEntries.FolderID.EQ(postgres.UUID(folderID)).
			AND(table.FolderEntries.MessageID.IN(postgres.UUIDList(ids)...))).
		RETURNING(table.FolderEntries.MessageID, table.FolderEntries.Modseq)
	if err := r.executor.Query(ctx, stmt, &rows); err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	if err := BumpHighestModSeq(ctx, r.executor, []uuid.UUID{folderID}, modSeq); err != nil {
		return nil, err
	}

	for _, row := range rows {
		if row.MessageID == nil {
			continue
		}
		id, err := conv.UUIDFromBlob(*row.MessageID)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: err}
		}
		resMap[id] = folder.ModSeq(row.Modseq)
	}
	return resMap, nil
}

func (r repo) CurrentModSeq(ctx context.Context, folderID uuid.UUID) (folder.ModSeqState, error) {
	var row struct {
		ModSeq          folder.ModSeq `alias:"state.modseq"`
		CreatedAtModSeq folder.ModSeq `alias:"state.created"`
		DeletedAtModSeq folder.ModSeq `alias:"state.deleted"`
	}

	stmt := ps.SELECT(
		ps.COALESCE(ps.MAX(table.Messages.Modseq), ps.Int(0)).AS("state.modseq"),
		ps.COALESCE(ps.MAX(table.FolderEntries.CreatedAtModseq), ps.Int(0)).AS("state.created"),
		ps.COALESCE(
			postgres.FILTER(ps.MAX(table.FolderEntries.DeletedAtModseq)).WHERE(table.FolderEntries.DeletedAtModseq.IS_NOT_NULL()),
			ps.Int(0),
		).AS("state.deleted"),
	).FROM(table.FolderEntries.INNER_JOIN(table.Messages, table.Messages.ID.EQ(table.FolderEntries.MessageID))).WHERE(table.FolderEntries.FolderID.EQ(postgres.UUID(folderID)))
	if err := r.executor.Query(ctx, stmt, &row); err != nil {
		return folder.ModSeqState{}, fmt.Errorf("failed to fetch max mod sequence for folder %v: %w", folderID, err)
	}

	return folder.ModSeqState{
		CreatesAt: row.CreatedAtModSeq,
		UpdatesAt: row.ModSeq,
		DeletesAt: row.DeletedAtModSeq,
	}, nil
}

func (r repo) EntryTotals(ctx context.Context, folderIDs []uuid.UUID) (uint32, uint64, error) {
	if len(folderIDs) == 0 {
		return 0, 0, nil
	}

	var row struct {
		Count int64 `alias:"totals.count"`
		Size  int64 `alias:"totals.size"`
	}

	stmt := ps.SELECT(
		ps.COUNT(ps.STAR).AS("totals.count"),
		ps.COALESCE(ps.SUM(table.Messages.TotalSize), ps.Int(0)).AS("totals.size"),
	).
		FROM(table.FolderEntries.INNER_JOIN(table.Messages, table.Messages.ID.EQ(table.FolderEntries.MessageID))).
		WHERE(table.FolderEntries.FolderID.IN(postgres.UUIDList(folderIDs)...).
			AND(table.FolderEntries.DeletedAt.IS_NULL()))
	if err := r.executor.Query(ctx, stmt, &row); err != nil {
		return 0, 0, storeerrors.InternalError{Reason: fmt.Errorf("failed to count entries for folders: %w", err)}
	}

	if row.Count < 0 || row.Size < 0 {
		return 0, 0, storeerrors.InternalError{Reason: fmt.Errorf("negative entry totals: count %d, size %d", row.Count, row.Size)}
	}

	return uint32(row.Count), uint64(row.Size), nil
}

func (r repo) Tx(ctx context.Context, readOnly bool, f func(r folder.Repo) error) error {
	return r.inTx(ctx, readOnly, func(tx repo) error {
		return f(tx)
	})
}
