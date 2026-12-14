package stores3

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptrace"
	"os"
	"sync"

	"github.com/minio/minio-go/v7"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	"github.com/foxcpp/maddy-storage/internal/pkg/contextlib"
	"go.uber.org/zap"
)

// writer stages bytes in a private temporary file and publishes them on Close
// with a conditional S3 write. State changes are serialized under mu; terminal
// calls are idempotent.
type writer struct {
	mu    sync.Mutex
	store *Store
	ctx   context.Context
	key   string

	file     *os.File
	tempPath string
	size     int64
	writeErr error
	done     bool
	finalErr error
}

func (w *writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.done {
		return 0, fs.ErrClosed
	}
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	n, err := w.file.Write(p)
	if n > 0 {
		w.size += int64(n)
	}
	if err != nil {
		w.writeErr = err
		return n, err
	}
	return n, nil
}

// Close publishes the staged object with If-None-Match: *. A definitive
// precondition failure reports ErrExists; a transport failure after the
// publishing request may have reached the server reports ErrPublicationUnknown
// and never deletes the destination key.
func (w *writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.done {
		return w.finalErr
	}
	w.done = true

	if w.writeErr != nil {
		_ = w.cleanup()
		w.finalErr = w.writeErr
		return w.finalErr
	}
	if err := w.ctx.Err(); err != nil {
		_ = w.cleanup()
		w.finalErr = err
		return w.finalErr
	}

	if err := w.finalize(); err != nil {
		_ = w.cleanup()
		w.finalErr = err
		return w.finalErr
	}

	_ = w.cleanup()
	return nil
}

// Abort discards the staged bytes. It is a no-op after Close or a prior Abort.
func (w *writer) Abort() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.done {
		return nil
	}
	w.done = true
	return w.cleanup()
}

func (w *writer) finalize() error {
	if w.file == nil {
		return errors.New("s3: spool file is not open")
	}

	if _, err := w.file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("s3: rewind spool: %w", err)
	}

	if w.size > w.store.threshold {
		return w.publishMultipart()
	}

	md5Base64, sha256Hex, err := w.computeHashes()
	if err != nil {
		return err
	}
	return w.publishSingle(md5Base64, sha256Hex)
}

func (w *writer) computeHashes() (md5Base64, sha256Hex string, err error) {
	md5h := md5.New()
	sha := sha256.New()
	if _, err := io.Copy(io.MultiWriter(md5h, sha), w.file); err != nil {
		return "", "", fmt.Errorf("s3: hash spool: %w", err)
	}
	if _, err := w.file.Seek(0, io.SeekStart); err != nil {
		return "", "", fmt.Errorf("s3: rewind spool: %w", err)
	}
	return base64.StdEncoding.EncodeToString(md5h.Sum(nil)), hex.EncodeToString(sha.Sum(nil)), nil
}

type publishAttempt struct {
	mu           sync.Mutex
	wroteHeaders bool
	wroteRequest bool
}

func (a *publishAttempt) sentBytes() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.wroteHeaders || a.wroteRequest
}

func (a *publishAttempt) markHeaders() {
	a.mu.Lock()
	a.wroteHeaders = true
	a.mu.Unlock()
}

func (a *publishAttempt) markRequest() {
	a.mu.Lock()
	a.wroteRequest = true
	a.mu.Unlock()
}

func (w *writer) publishContext() (context.Context, *publishAttempt) {
	attempt := &publishAttempt{}
	// Intentionally conservative: WroteHeaders fires before the transport has
	// finished flushing a buffered request and WroteRequestInfo.Err is ignored.
	// A transport failure after headers were handed off may therefore be
	// classified as ErrPublicationUnknown even when the request never reached
	// the server.
	trace := &httptrace.ClientTrace{
		WroteHeaders: attempt.markHeaders,
		WroteRequest: func(httptrace.WroteRequestInfo) {
			attempt.markRequest()
		},
	}
	ctx := httptrace.WithClientTrace(w.ctx, trace)
	return ctx, attempt
}

func (w *writer) publishSingle(md5Base64, sha256Hex string) error {
	ctx, attempt := w.publishContext()

	opts := minio.PutObjectOptions{}
	// If-None-Match: * — create only if the key is absent.
	opts.SetMatchETagExcept("*")

	if _, err := w.file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("s3: rewind spool: %w", err)
	}

	_, err := w.store.core.PutObject(ctx, w.store.cfg.Bucket, w.key, w.file, w.size,
		md5Base64, sha256Hex, opts)
	if err == nil {
		return nil
	}
	return classifyPublishError(ctx, attempt, err, w.key)
}

func (w *writer) publishMultipart() error {
	ctx := w.ctx
	partSize := w.store.threshold
	if partSize < minPartSize {
		partSize = minPartSize
	}

	uploadID, err := w.store.core.NewMultipartUpload(ctx, w.store.cfg.Bucket, w.key, minio.PutObjectOptions{})
	if err != nil {
		return fmt.Errorf("s3: initiate multipart upload %s: %w", w.key, err)
	}

	// Best-effort abort independent of a canceled publishing context. Never
	// deletes the final key.
	abort := func() {
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commitAbortTimeout)
		defer cancel()
		_ = w.store.core.AbortMultipartUpload(abortCtx, w.store.cfg.Bucket, w.key, uploadID)
	}

	var parts []minio.CompletePart
	var offset int64
	partNumber := 1
	for offset < w.size {
		length := partSize
		if offset+length > w.size {
			length = w.size - offset
		}
		partReader := io.NewSectionReader(w.file, offset, length)
		part, uerr := w.store.core.PutObjectPart(ctx, w.store.cfg.Bucket, w.key, uploadID, partNumber,
			partReader, length, minio.PutObjectPartOptions{})
		if uerr != nil {
			abort()
			return fmt.Errorf("s3: upload part %d of %s: %w", partNumber, w.key, uerr)
		}
		parts = append(parts, minio.CompletePart{
			PartNumber:        part.PartNumber,
			ETag:              part.ETag,
			ChecksumCRC32:     part.ChecksumCRC32,
			ChecksumCRC32C:    part.ChecksumCRC32C,
			ChecksumSHA1:      part.ChecksumSHA1,
			ChecksumSHA256:    part.ChecksumSHA256,
			ChecksumCRC64NVME: part.ChecksumCRC64NVME,
			ChecksumMD5:       part.ChecksumMD5,
			ChecksumSHA512:    part.ChecksumSHA512,
			ChecksumXXHash64:  part.ChecksumXXHash64,
			ChecksumXXHash3:   part.ChecksumXXHash3,
			ChecksumXXHash128: part.ChecksumXXHash128,
		})
		offset += length
		partNumber++
	}

	completeCtx, attempt := w.publishContext()
	opts := minio.PutObjectOptions{}
	opts.SetMatchETagExcept("*")

	_, err = w.store.core.CompleteMultipartUpload(completeCtx, w.store.cfg.Bucket, w.key, uploadID, parts, opts)
	if err == nil {
		return nil
	}

	classified := classifyPublishError(completeCtx, attempt, err, w.key)
	// A failed completion may leave parts behind; the abort is bounded and
	// independent of a canceled publishing context. It never removes the final
	// object key, whether or not an earlier completion was committed.
	abort()
	return classified
}

// classifyPublishError maps a failed final publishing request. A definitive
// HTTP 412 is ErrExists. Generic HTTP errors (including 409) are ordinary
// errors. Transport errors after any request bytes may have been sent are
// ambiguous and report ErrPublicationUnknown.
func classifyPublishError(ctx context.Context, attempt *publishAttempt, err error, key string) error {
	resp := minio.ToErrorResponse(err)
	if resp.StatusCode != 0 || resp.Code != "" {
		if resp.StatusCode == http.StatusPreconditionFailed || resp.Code == minio.PreconditionFailed {
			return fmt.Errorf("s3: publish %s: %w: %w", key, blob.ErrExists, err)
		}
		return fmt.Errorf("s3: publish %s: %w", key, err)
	}

	if errCtx := ctx.Err(); errCtx != nil && !attempt.sentBytes() {
		return fmt.Errorf("s3: publish %s: %w: %w", key, errCtx, err)
	}

	if attempt.sentBytes() {
		return fmt.Errorf("s3: publish %s: %w: %w", key, blob.ErrPublicationUnknown, err)
	}
	return fmt.Errorf("s3: publish %s: %w", key, err)
}

func (w *writer) cleanup() error {
	var first error
	if w.file != nil {
		if err := w.file.Close(); err != nil {
			contextlib.Logger(w.ctx).Error("failed to close s3 spool file", zap.Error(err))
			if first == nil {
				first = err
			}
		}
		w.file = nil
	}
	if w.tempPath != "" {
		if err := os.Remove(w.tempPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			contextlib.Logger(w.ctx).Error("failed to remove s3 spool file", zap.String("path", w.tempPath), zap.Error(err))
			if first == nil {
				first = err
			}
		}
		w.tempPath = ""
	}
	return first
}
