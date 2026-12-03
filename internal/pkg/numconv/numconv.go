// Package numconv converts stored signed integers into the unsigned widths the
// domain uses.
//
// A repository model column is a Go int64 because both SQLite and PostgreSQL
// store the quota figures as signed 64-bit integers, while the domain keeps
// these values unsigned. The converters here are plain Go: they name no dialect
// and no jet type, so they are usable from every repository and kernel. The
// field argument is only used to name the offending column in the error.
package numconv

import (
	"fmt"
	"math"

	"github.com/foxcpp/maddy-storage/internal/pkg/storeerrors"
)

// ToUint32Ptr converts an optional int64 into an optional uint32, refusing
// negative values and values above math.MaxUint32.
func ToUint32Ptr(v *int64, field string) (*uint32, error) {
	if v == nil {
		return nil, nil
	}
	if *v < 0 || *v > math.MaxUint32 {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("%s out of range: %d", field, *v)}
	}
	u := uint32(*v)
	return &u, nil
}

// ToUint64Ptr converts an optional int64 into an optional uint64, refusing
// negative values.
func ToUint64Ptr(v *int64, field string) (*uint64, error) {
	if v == nil {
		return nil, nil
	}
	if *v < 0 {
		return nil, storeerrors.InternalError{Reason: fmt.Errorf("%s out of range: %d", field, *v)}
	}
	u := uint64(*v)
	return &u, nil
}
