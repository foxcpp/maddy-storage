//go:build !unix

package storefs_test

import "errors"

// errNlinkUnsupported is returned by the stub below on platforms that have no
// POSIX link count. fs_test.go checks nlinkSupported before using the value.
var errNlinkUnsupported = errors.New("link count is not supported on this platform")

func nlinkOf(string) (uint64, error) {
	return 0, errNlinkUnsupported
}
