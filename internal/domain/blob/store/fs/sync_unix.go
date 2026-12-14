//go:build unix

package storefs

import (
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

func syncFD(f *os.File) error {
	return unix.Fsync(int(f.Fd()))
}

func syncFS(f *os.File) error {
	if runtime.GOOS == "linux" {
		return unix.Syncfs(int(f.Fd()))
	}
	unix.Sync()
	return nil
}
