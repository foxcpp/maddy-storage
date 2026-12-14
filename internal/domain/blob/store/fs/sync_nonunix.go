//go:build !unix

package storefs

import "os"

func syncFD(f *os.File) error {
	return nil
}

func syncFS(f *os.File) error {
	return nil
}
