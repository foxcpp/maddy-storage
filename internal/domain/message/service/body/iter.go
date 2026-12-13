package body

import (
	"fmt"
	"io"

	"github.com/foxcpp/go-mimeiter"
)

// newIterator returns an iterator over r that tolerates up to maxNesting
// nested multipart frames. The caller must Free it.
func newIterator(r io.Reader, maxNesting int) (*mimeiter.Iter, error) {
	iter, err := mimeiter.New(r, mimeiter.WithMaxNesting(maxNesting))
	if err != nil {
		return nil, fmt.Errorf("create mime iterator: %w", err)
	}
	return iter, nil
}
