package sqlite

import (
	"fmt"
	"time"
	"uuid"

	j "github.com/go-jet/jet/v2/sqlite"
)

func Timestamp(t time.Time) j.TimestampExpression {
	// Matches time.Time serialization for models.
	return j.RawTimestamp("#t", j.RawArgs{"#t": t})
}

func OptUUID(id uuid.UUID) *[]byte {
	if id == (uuid.UUID{}) {
		return nil
	}
	b := id[:]
	return &b
}

func UUIDFromBlob(b []byte) (uuid.UUID, error) {
	var id uuid.UUID
	if len(b) != len(id) {
		return id, fmt.Errorf("invalid ULID length: %d", len(b))
	}
	copy(id[:], b)
	return id, nil
}

func ULID(id uuid.UUID) j.BlobExpression {
	return j.Blob(id[:])
}

func ULIDList(ids []uuid.UUID) []j.Expression {
	res := make([]j.Expression, len(ids))
	for i, id := range ids {
		res[i] = ULID(id)
	}
	return res
}

// LikeEscape builds "col LIKE pattern ESCAPE escape", jet has no native ESCAPE support.
func LikeEscape(col j.Column, pattern, escape string) j.BoolExpression {
	return j.RawBool(
		"("+col.TableName()+"."+col.Name()+" LIKE #pattern ESCAPE '"+escape+"')",
		j.RawArgs{"#pattern": pattern},
	)
}

func StringValues(ss []string) []j.Expression {
	res := make([]j.Expression, len(ss))
	for i, s := range ss {
		res[i] = j.String(s)
	}
	return res
}

func IntValues[T ~uint32 | ~int](vals []T) []j.Expression {
	res := make([]j.Expression, len(vals))
	for i, v := range vals {
		res[i] = j.Int(int64(v))
	}
	return res
}

// https://github.com/go-jet/jet/issues/356

type FilteredAggregate struct {
	agg j.Expression
}

func (f *FilteredAggregate) WHERE(cond j.BoolExpression) j.Expression {
	return j.CustomExpression(f.agg, j.Token("FILTER (WHERE"), cond, j.Token(")"))
}

func FILTER(agg j.Expression) *FilteredAggregate {
	return &FilteredAggregate{agg}
}
