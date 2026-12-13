package body

import (
	"errors"
	"fmt"
	"io"

	"github.com/foxcpp/go-mimeiter"
)

// newIterator returns an iterator over r that tolerates up to maxNesting
// nested multipart frames. The caller must Free it.
//
// mimeiter counts the root multipart frame in its nesting budget, while the
// path-based limit in storePartsTree does not reach the message root at
// message.EmptyPath(). The library therefore gets one extra frame: it never
// rejects a message that the path check would have admitted, so
// ErrTooManyNestedParts, not the library error, reports excessive nesting.
func newIterator(r io.Reader, maxNesting int) (*mimeiter.Iter, error) {
	iter, err := mimeiter.New(r, mimeiter.WithMaxNesting(maxNesting+1))
	if err != nil {
		return nil, fmt.Errorf("create mime iterator: %w", err)
	}
	return iter, nil
}

// exitMultipart pops the current multipart frame. A truncated epilogue is
// tolerable and reported by the library after it has already popped the frame.
// Any other error leaves the frame open, so it must be propagated: swallowing
// it would strand the frame and silently drop the enclosing multipart's
// remaining siblings.
func exitMultipart(iter *mimeiter.Iter) error {
	if err := iter.ExitMultipart(); err != nil && !errors.Is(err, mimeiter.ErrTruncatedMultipart) {
		return err
	}
	return nil
}
