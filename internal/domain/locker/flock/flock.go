// Package flock implements cross-process name-keyed locks where supported.
package flock

import "errors"

// ErrUnsupported indicates that file locking is unavailable on this platform.
var ErrUnsupported = errors.New("flock: unsupported platform")
