package postgres

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// SQLSTATE codes reported by PostgreSQL for the two constraint classes the
// domain layer maps to its own error types. See Appendix A of the PostgreSQL
// documentation.
const (
	pgUniqueViolation     = "23505" // unique_violation
	pgForeignKeyViolation = "23503" // foreign_key_violation
)

// IsUniqueConstraintError reports whether err is a SQL error caused by a
// unique constraint or primary key violation.
func IsUniqueConstraintError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation
}

// IsForeignConstraintError reports whether err is a SQL error caused by a
// foreign key violation.
func IsForeignConstraintError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgForeignKeyViolation
}
