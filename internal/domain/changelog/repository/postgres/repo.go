// Package changelogpostgres is the PostgreSQL implementation of changelog.Repo.
//
// It mirrors the SQLite sibling (internal/domain/changelog/repository/sqlite):
// only the statement assembly and the dialect-specific bits live here, while
// model <-> domain conversion comes from changelogcore.
package changelogpostgres

import (
	"context"
	"errors"
	"runtime/trace"
	"time"
	"uuid"

	"github.com/foxcpp/maddy-storage/internal/domain/changelog"
	changelogcore "github.com/foxcpp/maddy-storage/internal/domain/changelog/repository/core"
	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/jetdb/table"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/foxcpp/maddy-storage/internal/repository/sqlite/jetdb/model"
	j "github.com/go-jet/jet/v2/postgres"
	"github.com/go-jet/jet/v2/qrm"
)

type repo struct {
	executor sqlcommon.Tx
}

func New(db sqlcommon.Tx) changelog.Repo {
	return repo{executor: db}
}

// lastTime returns the time of the newest entry whose idCol equals id or zero
// time if there are none.
//
// TODO(task 9): use kernel.ULID once it exists.
func (r repo) lastTime(ctx context.Context, idCol j.ColumnBytea, id uuid.UUID) (time.Time, error) {
	var dto model.ChangelogEntries

	stmt := j.SELECT(table.ChangelogEntries.At).
		FROM(table.ChangelogEntries).
		WHERE(idCol.EQ(j.Bytea(id[:]))).
		ORDER_BY(table.ChangelogEntries.At.DESC()).
		LIMIT(1)
	if err := r.executor.Query(ctx, stmt, &dto); err != nil {
		if errors.Is(err, qrm.ErrNoRows) {
			return time.Time{}, nil
		}
		return time.Time{}, storeerrors.InternalError{Reason: err}
	}

	return time.UnixMilli(dto.At), nil
}

// changes returns entries whose idCol equals id, oldest first. Zero atGt and
// zero limit disable the respective filter.
//
// TODO(task 9): use kernel.ULID once it exists.
func (r repo) changes(ctx context.Context, idCol j.ColumnBytea, id uuid.UUID, atGt time.Time, limit int) ([]changelog.Entry, error) {
	var dtos []model.ChangelogEntries

	cond := idCol.EQ(j.Bytea(id[:]))
	if !atGt.IsZero() {
		cond = cond.AND(table.ChangelogEntries.At.GT(j.Int64(atGt.UnixMilli())))
	}

	stmt := j.SELECT(table.ChangelogEntries.AllColumns).
		FROM(table.ChangelogEntries).
		WHERE(cond).
		ORDER_BY(table.ChangelogEntries.At.ASC())
	if limit != 0 {
		stmt = stmt.LIMIT(int64(limit))
	}
	if err := r.executor.Query(ctx, stmt, &dtos); err != nil {
		return nil, storeerrors.InternalError{Reason: err}
	}

	entries := make([]changelog.Entry, len(dtos))
	for i := range dtos {
		e, err := changelogcore.AsModel(&dtos[i])
		if err != nil {
			return nil, storeerrors.InternalError{Reason: err}
		}
		entries[i] = *e
	}

	return entries, nil
}

func (r repo) LastAccountTime(ctx context.Context, accountID uuid.UUID) (time.Time, error) {
	defer trace.StartRegion(ctx, "maddy-storage/changelog.repository.postgres.LastAccountTime").End()

	return r.lastTime(ctx, table.ChangelogEntries.AccountID, accountID)
}

func (r repo) LastFolderTime(ctx context.Context, folderID uuid.UUID) (time.Time, error) {
	defer trace.StartRegion(ctx, "maddy-storage/changelog.repository.postgres.LastFolderTime").End()

	return r.lastTime(ctx, table.ChangelogEntries.FolderID, folderID)
}

func (r repo) LastMessageTime(ctx context.Context, messageID uuid.UUID) (time.Time, error) {
	defer trace.StartRegion(ctx, "maddy-storage/changelog.repository.postgres.LastMessageTime").End()

	return r.lastTime(ctx, table.ChangelogEntries.MessageID, messageID)
}

func (r repo) GetAccountChanges(ctx context.Context, accountID uuid.UUID, atGt time.Time, limit int) ([]changelog.Entry, error) {
	defer trace.StartRegion(ctx, "maddy-storage/changelog.repository.postgres.GetAccountChanges").End()

	return r.changes(ctx, table.ChangelogEntries.AccountID, accountID, atGt, limit)
}

func (r repo) GetFolderChanges(ctx context.Context, folderID uuid.UUID, atGt time.Time, limit int) ([]changelog.Entry, error) {
	defer trace.StartRegion(ctx, "maddy-storage/changelog.repository.postgres.GetFolderChanges").End()

	return r.changes(ctx, table.ChangelogEntries.FolderID, folderID, atGt, limit)
}

func (r repo) GetMessageChanges(ctx context.Context, msgID uuid.UUID, atGt time.Time, limit int) ([]changelog.Entry, error) {
	defer trace.StartRegion(ctx, "maddy-storage/changelog.repository.postgres.GetMessageChanges").End()

	return r.changes(ctx, table.ChangelogEntries.MessageID, msgID, atGt, limit)
}

func (r repo) Create(ctx context.Context, entries ...changelog.Entry) error {
	defer trace.StartRegion(ctx, "maddy-storage/changelog.repository.postgres.Create").End()

	if len(entries) == 0 {
		return nil
	}

	dtos := make([]model.ChangelogEntries, len(entries))
	for i := range entries {
		dto, err := changelogcore.AsDTO(&entries[i])
		if err != nil {
			return storeerrors.InternalError{Reason: err}
		}
		dtos[i] = *dto
	}

	stmt := table.ChangelogEntries.INSERT(table.ChangelogEntries.AllColumns).MODELS(dtos)
	if _, err := r.executor.Exec(ctx, stmt); err != nil {
		return storeerrors.InternalError{Reason: err}
	}

	return nil
}
