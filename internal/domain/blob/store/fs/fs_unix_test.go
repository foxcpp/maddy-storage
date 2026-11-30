//go:build unix

package storefs_test

import (
	"fmt"
	"os"
	"syscall"
)

// nlinkOf reports the link count of path. It lives in a build-tagged file
// because syscall.Stat_t and its Nlink field are absent on windows and plan9,
// which would otherwise break compilation of this package on those targets.
func nlinkOf(path string) (uint64, error) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("unexpected stat type %T", st.Sys())
	}
	return uint64(sys.Nlink), nil //nolint:unconvert // Nlink is uint32 on 386 and uint16 on darwin; the conversion keeps one return type.
}
