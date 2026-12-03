// Package accountpostgres is the PostgreSQL implementation of account.Repo.
//
// It mirrors the SQLite sibling (internal/domain/account/repository/sqlite):
// only the statement assembly and the dialect-specific bits live here, while
// model <-> domain conversion and ordering come from accountcore.
package accountpostgres

import (
	"context"
	"errors"
	"runtime/trace"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/account"
	accountcore "github.com/foxcpp/maddy-storage/internal/domain/account/repository/core"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	j "github.com/go-jet/jet/v2/postgres"
	"github.com/go-jet/jet/v2/qrm"
)

type repo struct {
	executor sqlcommon.Tx
}

func New(db sqlcommon.Tx) account.Repo {
	return repo{executor: db}
}

func (r repo) GetAll(ctx context.Context, createdAtGt time.Time, order account.Order) ([]account.Account, error) {
	defer trace.StartRegion(ctx, "maddy-storage/account.repository.postgres.GetAll").End()

	var dtos []model.Accounts

	stmt := j.SELECT(table.Accounts.AllColumns).
		FROM(table.Accounts).
		WHERE(table.Accounts.CreatedAt.GT(j.Int64(createdAtGt.UnixMilli()))).
		ORDER_BY(accountcore.OrderKey(order))
	if err := r.executor.Query(ctx, stmt, &dtos); err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	models := make([]account.Account, len(dtos))
	for i, d := range dtos {
		dto, err := accountcore.AsModel(&d)
		if err != nil {
			return nil, storeerrors.InternalError{Reason: err}
		}
		models[i] = *dto
	}

	return models, nil
}

func (r repo) GetByID(ctx context.Context, id uuid.UUID) (*account.Account, error) {
	defer trace.StartRegion(ctx, "maddy-storage/account.repository.postgres.GetByID").End()

	var dto model.Accounts

	// TODO(task 9): use kernel.ULID once it exists.
	stmt := j.SELECT(table.Accounts.AllColumns).
		FROM(table.Accounts).
		WHERE(table.Accounts.ID.EQ(j.Bytea(id[:]))).
		LIMIT(1)
	if err := r.executor.Query(ctx, stmt, &dto); err != nil {
		if errors.Is(err, qrm.ErrNoRows) {
			return nil, account.ErrNotFound
		}
		return nil, storeerrors.InternalError{Reason: err}
	}

	m, err := accountcore.AsModel(&dto)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	return m, nil
}

func (r repo) GetByName(ctx context.Context, name string) (*account.Account, error) {
	defer trace.StartRegion(ctx, "maddy-storage/account.repository.postgres.GetByName").End()

	var dto model.Accounts

	stmt := j.SELECT(table.Accounts.AllColumns).
		FROM(table.Accounts).
		WHERE(table.Accounts.Name.EQ(j.String(name))).
		LIMIT(1)
	if err := r.executor.Query(ctx, stmt, &dto); err != nil {
		if errors.Is(err, qrm.ErrNoRows) {
			return nil, account.ErrNotFound
		}
		return nil, storeerrors.InternalError{Reason: err}
	}

	m, err := accountcore.AsModel(&dto)
	if err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	return m, nil
}

func (r repo) Create(ctx context.Context, acct *account.Account) error {
	defer trace.StartRegion(ctx, "maddy-storage/account.repository.postgres.Create").End()

	dto, err := accountcore.AsDTO(acct)
	if err != nil {
		return storeerrors.InternalError{Reason: err}
	}

	stmt := table.Accounts.INSERT(table.Accounts.AllColumns).MODEL(dto)
	if _, err := r.executor.Exec(ctx, stmt); err != nil {
		if postgres.IsUniqueConstraintError(err) {
			return account.ErrAlreadyExists
		}
		return storeerrors.InternalError{Reason: err}
	}

	return nil
}

func (r repo) Delete(ctx context.Context, id uuid.UUID) error {
	defer trace.StartRegion(ctx, "maddy-storage/account.repository.postgres.Delete").End()

	// TODO(task 9): use kernel.ULID once it exists.
	stmt := table.Accounts.DELETE().WHERE(table.Accounts.ID.EQ(j.Bytea(id[:])))
	if _, err := r.executor.Exec(ctx, stmt); err != nil {
		return storeerrors.InternalError{Reason: err}
	}

	return nil
}
