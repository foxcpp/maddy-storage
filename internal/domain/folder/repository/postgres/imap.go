package folderpostgres

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"runtime/trace"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/folder"
	"github.com/foxcpp/maddy-storage/internal/domain/folder/repository/core"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/kernel"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	ps "github.com/go-jet/jet/v2/postgres"
	"github.com/go-jet/jet/v2/qrm"
)

func imapFolderAsModel(dto *model.ImapFolders) (folder.IMAPFolder, error) {
	id, err := foldercore.UUIDFromBlob(dto.FolderID)
	if err != nil {
		return folder.IMAPFolder{}, err
	}

	return folder.IMAPFolder{
		ID:            id,
		UIDNext:       uint32(dto.UIDNext),
		UIDValidity:   uint32(dto.UIDValidity),
		HighestModSeq: folder.ModSeq(dto.HighestModseq),
	}, nil
}

// IMAPRepo is the PostgreSQL implementation of folder.IMAPRepo.
type IMAPRepo struct {
	executor sqlcommon.Tx
}

func NewIMAP(db sqlcommon.Tx) folder.IMAPRepo {
	return IMAPRepo{executor: db}
}

var _ folder.IMAPRepo = IMAPRepo{}

func (r IMAPRepo) CreateIMAPFolders(ctx context.Context, ids ...uuid.UUID) ([]folder.IMAPFolder, error) {
	if len(ids) == 0 {
		return []folder.IMAPFolder{}, nil
	}

	dtos := make([]model.ImapFolders, len(ids))
	models := make([]folder.IMAPFolder, len(ids))
	for i, id := range ids {
		dtos[i] = model.ImapFolders{
			FolderID:      id[:],
			UIDNext:       1,
			UIDValidity:   int64(rand.Uint32()),
			HighestModseq: 1,
		}
		models[i] = folder.IMAPFolder{
			ID:            id,
			UIDNext:       1,
			UIDValidity:   uint32(dtos[i].UIDValidity),
			HighestModSeq: 1,
		}
	}

	stmt := table.ImapFolders.INSERT(table.ImapFolders.AllColumns).MODELS(dtos)
	if _, err := r.executor.Exec(ctx, stmt); err != nil {
		return nil, err
	}

	return models, nil
}

func (r IMAPRepo) GetIMAPFolder(ctx context.Context, id uuid.UUID) (folder.IMAPFolder, error) {
	var dto model.ImapFolders

	stmt := ps.SELECT(table.ImapFolders.AllColumns).
		FROM(table.ImapFolders).
		WHERE(table.ImapFolders.FolderID.EQ(kernel.ULID(id))).
		LIMIT(1)
	if err := r.executor.Query(ctx, stmt, &dto); err != nil {
		if errors.Is(err, qrm.ErrNoRows) {
			return folder.IMAPFolder{}, folder.ErrNotFound
		}
		return folder.IMAPFolder{}, storeerrors.InternalError{Reason: fmt.Errorf("failed to fetch imap folder info: %w", err)}
	}

	m, err := imapFolderAsModel(&dto)
	if err != nil {
		return folder.IMAPFolder{}, storeerrors.InternalError{Reason: err}
	}
	return m, nil
}

func (r IMAPRepo) GetIMAPFolders(ctx context.Context, ids []uuid.UUID) ([]folder.IMAPFolder, error) {
	if len(ids) == 0 {
		return []folder.IMAPFolder{}, nil
	}

	var dtos []model.ImapFolders

	stmt := ps.SELECT(table.ImapFolders.AllColumns).
		FROM(table.ImapFolders).
		WHERE(table.ImapFolders.FolderID.IN(kernel.ULIDList(ids)...))
	if err := r.executor.Query(ctx, stmt, &dtos); err != nil {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("failed to fetch imap folder info: %w", err)}
	}

	models := make([]folder.IMAPFolder, len(dtos))
	for i := range dtos {
		m, err := imapFolderAsModel(&dtos[i])
		if err != nil {
			return nil, storeerrors.InternalError{Reason: err}
		}
		models[i] = m
	}

	return models, nil
}

func (r IMAPRepo) NextUID(ctx context.Context, folderID uuid.UUID, n int) ([]uint32, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.NextUID").End()

	if n <= 0 {
		panic("n must be positive")
	}

	var dto model.ImapFolders

	// Returns the value after increment, so the allocated range ends at
	// UIDNext-1.
	stmt := table.ImapFolders.UPDATE().
		SET(table.ImapFolders.UIDNext.SET(table.ImapFolders.UIDNext.ADD(ps.Int(int64(n))))).
		WHERE(table.ImapFolders.FolderID.EQ(kernel.ULID(folderID))).
		RETURNING(table.ImapFolders.UIDNext)
	if err := r.executor.Query(ctx, stmt, &dto); err != nil {
		if errors.Is(err, qrm.ErrNoRows) {
			return nil, folder.ErrNotFound
		}
		return nil, storeerrors.InternalError{Reason: err}
	}

	lastUID := uint32(dto.UIDNext) - 1

	uids := make([]uint32, 0, n)
	for i := lastUID - uint32(n) + 1; i <= lastUID; i++ {
		uids = append(uids, i)
	}

	return uids, nil
}

// BumpHighestModSeq raises the highest modseq of every folder in folderIDs to
// at least modSeq. It never lowers a counter: MOVE legitimately applies one
// modseq to two folders, and a stale allocation must not move a folder
// backwards.
//
// It must run inside the transaction that commits the change being ordered,
// otherwise a rolled-back change leaves a hole a client reads as "something
// changed here". Callers that were handed a folder.Repo created with NewTx are
// already inside one; the ones using the plain New(db) repo (CreateEntry,
// TouchEntries, DeleteEntryByIDs) rely on their caller's transaction, as every
// use case allocates the modseq in one and passes it down.
//
// See the design note in internal/domain/message/repository/postgres for the
// mirrored copy of this statement: messagepostgres cannot import this package.
func BumpHighestModSeq(ctx context.Context, exec sqlcommon.Tx, folderIDs []uuid.UUID, modSeq folder.ModSeq) error {
	if len(folderIDs) == 0 {
		return nil
	}

	stmt := table.ImapFolders.UPDATE().
		SET(table.ImapFolders.HighestModseq.SET(
			kernel.Greatest(table.ImapFolders.HighestModseq, ps.Int(int64(modSeq))),
		)).
		WHERE(table.ImapFolders.FolderID.IN(kernel.ULIDList(folderIDs)...))
	if _, err := exec.Exec(ctx, stmt); err != nil {
		return storeerrors.InternalError{Reason: fmt.Errorf("bump highest modseq: %w", err)}
	}

	return nil
}

func (r IMAPRepo) LastModSeq(ctx context.Context, accountID uuid.UUID) (folder.ModSeq, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.LastModSeq").End()

	var dto model.Modseq

	stmt := ps.SELECT(table.Modseq.Modseq).
		FROM(table.Modseq).
		WHERE(table.Modseq.AccountID.EQ(kernel.ULID(accountID))).
		LIMIT(1)
	if err := r.executor.Query(ctx, stmt, &dto); err != nil {
		if errors.Is(err, qrm.ErrNoRows) {
			return 0, nil
		}
		return 0, storeerrors.InternalError{Reason: err}
	}

	return folder.ModSeq(dto.Modseq), nil
}

func (r IMAPRepo) NextModSeq(ctx context.Context, accountID uuid.UUID) (folder.ModSeq, error) {
	defer trace.StartRegion(ctx, "maddy-storage/folder.repository.postgres.NextModSeq").End()

	var dto model.Modseq

	stmt := table.Modseq.INSERT(table.Modseq.AccountID, table.Modseq.Modseq).
		VALUES(kernel.ULID(accountID), ps.Int(1)).
		ON_CONFLICT(table.Modseq.AccountID).
		DO_UPDATE(ps.SET(table.Modseq.Modseq.SET(table.Modseq.Modseq.ADD(ps.Int(1))))).
		RETURNING(table.Modseq.Modseq)
	if err := r.executor.Query(ctx, stmt, &dto); err != nil {
		return 0, storeerrors.InternalError{Reason: err}
	}

	return folder.ModSeq(dto.Modseq), nil
}
