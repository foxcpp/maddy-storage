// Package locker defines name-keyed exclusive locks.
package locker

import "context"

// Locker serializes access to each complete name. Release is idempotent.
type Locker interface {
	Lock(ctx context.Context, name string) (release func() error, err error)
}
