package quotapostgres

import (
	"fmt"
	"math"

	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
	"github.com/foxcpp/maddy-storage/internal/repository/postgres/kernel"
	ps "github.com/go-jet/jet/v2/postgres"
)

// nullInteger yields a typed SQL NULL for a bigint column, required where jet
// expects an integer expression rather than a bare expression. The cast must be
// AS_BIGINT: every quota column is bigint (design D3), and AS_INTEGER would
// produce an integer-typed NULL that widens the wrong way.
func nullInteger() ps.IntegerExpression {
	return kernel.NullInteger()
}

// intExpr renders an optional uint32 override, using SQL NULL to mean "inherit".
func intExpr(v *uint32) ps.IntegerExpression {
	if v == nil {
		return nullInteger()
	}
	return ps.Int(int64(*v))
}

// int64Expr renders an optional uint64 override, using SQL NULL to mean
// "inherit" and refusing values that do not fit a bigint.
func int64Expr(v *uint64, field string) (ps.IntegerExpression, error) {
	if v == nil {
		return nullInteger(), nil
	}
	if *v > math.MaxInt64 {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("%s out of range: %d", field, *v)}
	}
	return ps.Int(int64(*v)), nil
}
