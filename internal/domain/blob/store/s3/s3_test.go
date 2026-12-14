package stores3_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/foxcpp/maddy-storage/internal/domain/blob"
	stores3 "github.com/foxcpp/maddy-storage/internal/domain/blob/store/s3"
	"github.com/foxcpp/maddy-storage/internal/pkg/blobtest/s3mock"
	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/minio/minio-go/v7"
	"github.com/stretchr/testify/require"
)

// minMultipartPartSize is the smallest non-final part size accepted by S3;
// payloads larger than it exercise the multi-part upload loop.
const minMultipartPartSize = 5 * 1024 * 1024

func newStore(t *testing.T, cfg stores3.Config) blob.Store {
	t.Helper()
	st, err := stores3.New(cfg)
	require.NoError(t, err)
	return st
}

func writeBlob(t *testing.T, s blob.Store, name string, content []byte) {
	t.Helper()
	w, err := s.Create(context.Background(), name)
	require.NoError(t, err)
	_, err = w.Write(content)
	require.NoError(t, err)
	require.NoError(t, w.Close())
}

func readBlob(t *testing.T, s blob.Store, name string) []byte {
	t.Helper()
	r, err := s.Open(context.Background(), name)
	require.NoError(t, err)
	b, readErr := io.ReadAll(r)
	closeErr := r.Close()
	require.NoError(t, readErr)
	require.NoError(t, closeErr)
	return b
}

// isolateTempDir points os temp storage at a fresh directory so spool cleanup
// can be observed without touching the host temp directory.
func isolateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	return dir
}

func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestS3VisibilityAndAbort(t *testing.T) {
	spoolDir := isolateTempDir(t)
	cfg := s3mock.New(t)
	s := newStore(t, cfg)
	ctx := context.Background()

	// A writer is invisible before Close.
	w, err := s.Create(ctx, "obj")
	require.NoError(t, err)
	_, err = w.Write([]byte("payload"))
	require.NoError(t, err)

	// The spool file is private and lives outside the destination.
	entries, err := os.ReadDir(spoolDir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "one private spool file is expected during the write")
	info, err := entries[0].Info()
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm(), "spool file must be private")

	_, err = s.Open(ctx, "obj")
	require.True(t, blob.IsNotFound(err), "object must not be readable before Close, got %v", err)

	require.NoError(t, w.Close())
	require.Equal(t, []byte("payload"), readBlob(t, s, "obj"))
	requireEmptyDir(t, spoolDir)

	// Repeated terminal calls are no-ops and do not republish or delete.
	require.NoError(t, w.Close(), "repeated Close must not publish again")
	require.NoError(t, w.Abort(), "Abort after Close must not remove a published object")
	require.Equal(t, []byte("payload"), readBlob(t, s, "obj"))
	_, err = w.Write([]byte("late"))
	require.Error(t, err, "Write after Close must fail")

	// A name held by an existing object rejects Create and preserves the object.
	_, err = s.Create(ctx, "obj")
	require.ErrorIs(t, err, blob.ErrExists)
	require.Equal(t, []byte("payload"), readBlob(t, s, "obj"))

	// Abort leaves the key free and removes the spool.
	w, err = s.Create(ctx, "aborted")
	require.NoError(t, err)
	_, err = w.Write([]byte("discarded"))
	require.NoError(t, err)
	require.NoError(t, w.Abort())
	require.NoError(t, w.Abort(), "repeated Abort is a no-op")
	require.NoError(t, w.Close(), "Close after Abort publishes nothing")
	_, err = s.Open(ctx, "aborted")
	require.True(t, blob.IsNotFound(err))
	requireEmptyDir(t, spoolDir)
	_, err = w.Write([]byte("late"))
	require.Error(t, err, "Write after Abort must fail")

	// An aborted name can be created again and published.
	w, err = s.Create(ctx, "reuse")
	require.NoError(t, err)
	require.NoError(t, w.Abort())
	w, err = s.Create(ctx, "reuse")
	require.NoError(t, err)
	_, err = w.Write([]byte("second try"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.Equal(t, []byte("second try"), readBlob(t, s, "reuse"))

	// Empty objects are visible complete objects and occupy the name.
	writeBlob(t, s, "empty", nil)
	require.Empty(t, readBlob(t, s, "empty"))
	_, err = s.Create(ctx, "empty")
	require.ErrorIs(t, err, blob.ErrExists, "empty object still occupies the name")

	// Missing object is an error.
	_, err = s.Open(ctx, "missing")
	require.True(t, blob.IsNotFound(err), "missing key must report not found, got %v", err)
	require.NotErrorIs(t, err, blob.ErrExists)
	requireEmptyDir(t, spoolDir)
}

func TestS3ConcurrentPublication(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{name: "single PUT", size: 0},
		{name: "forced multipart", size: stores3.TestMultipartThreshold + 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spoolDir := isolateTempDir(t)
			cfg := s3mock.New(t)
			cfg.MultipartThreshold = stores3.TestMultipartThreshold

			// Independent store instances mean independent SDK clients.
			storeA := newStore(t, cfg)
			storeB := newStore(t, cfg)
			ctx := context.Background()

			payloadA := bytes.Repeat([]byte("W"), max(1, tc.size))
			payloadB := bytes.Repeat([]byte("L"), max(1, tc.size))
			if tc.size == 0 {
				payloadA = []byte("winner")
				payloadB = []byte("loser")
			}

			wA, err := storeA.Create(ctx, "race")
			require.NoError(t, err)
			wB, err := storeB.Create(ctx, "race")
			require.NoError(t, err)

			_, err = wA.Write(payloadA)
			require.NoError(t, err)
			_, err = wB.Write(payloadB)
			require.NoError(t, err)

			errs := make([]error, 2)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); errs[0] = wA.Close() }()
			go func() { defer wg.Done(); errs[1] = wB.Close() }()
			wg.Wait()

			successes := 0
			losers := 0
			winnerPayload := payloadA
			for i, err := range errs {
				if err == nil {
					successes++
					if i == 0 {
						winnerPayload = payloadA
					} else {
						winnerPayload = payloadB
					}
					continue
				}
				require.ErrorIs(t, err, blob.ErrExists, "losing transaction must report ErrExists, got %v", err)
				losers++
			}
			require.Equal(t, 1, successes, "exactly one transaction must succeed")
			require.Equal(t, 1, losers, "exactly one transaction must lose with ErrExists")

			require.Equal(t, winnerPayload, readBlob(t, storeA, "race"))
			requireEmptyDir(t, spoolDir)
		})
	}
}

func TestS3LookupErrors(t *testing.T) {
	spoolDir := isolateTempDir(t)
	cfg := s3mock.New(t)
	s := newStore(t, cfg)
	ctx := context.Background()

	// Missing key: recognizable not found.
	_, err := s.Open(ctx, "missing")
	require.Error(t, err)
	require.True(t, blob.IsNotFound(err), "got %v", err)
	require.NotErrorIs(t, err, blob.ErrExists)

	// Delete is idempotent for an absent key and removes present ones.
	require.NoError(t, s.Delete(ctx, "missing"))
	writeBlob(t, s, "present", []byte("x"))
	require.NoError(t, s.Delete(ctx, "present"))
	_, err = s.Open(ctx, "present")
	require.True(t, blob.IsNotFound(err))
	require.NoError(t, s.Delete(ctx, "present"))
	requireEmptyDir(t, spoolDir)

	// Missing bucket must not be reported as an absent key.
	missingBucket := cfg
	missingBucket.Bucket = "does-not-exist"
	bs := newStore(t, missingBucket)
	_, err = bs.Open(ctx, "missing")
	require.Error(t, err)
	require.False(t, blob.IsNotFound(err), "missing bucket must not be recognized as absent key: %v", err)
	_, err = bs.Create(ctx, "new")
	require.Error(t, err)
	require.False(t, blob.IsNotFound(err), "missing bucket must not be recognized as a free key: %v", err)
	require.NotErrorIs(t, err, blob.ErrExists)

	// Access denied must not be reported as an absent key.
	var probed atomic.Int32
	deny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probed.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
		}
	}))
	t.Cleanup(deny.Close)
	denyCfg := cfg
	denyCfg.Endpoint = strings.TrimPrefix(deny.URL, "http://")
	ds := newStore(t, denyCfg)
	_, err = ds.Open(ctx, "missing")
	require.Error(t, err)
	require.False(t, blob.IsNotFound(err), "access denied must not be recognized as absent key: %v", err)
	_, err = ds.Create(ctx, "new")
	require.Error(t, err)
	require.NotErrorIs(t, err, blob.ErrExists, "access denied must not look like an existing blob: %v", err)
	require.Positive(t, probed.Load())
}

func TestS3Prefix(t *testing.T) {
	spoolDir := isolateTempDir(t)

	backend := s3mem.New()
	const bucket = "prefix-bucket"
	require.NoError(t, backend.CreateBucket(bucket))
	handler := gofakes3.New(backend, gofakes3.WithTimeSkewLimit(0)).Server()

	var paths []string
	var mu sync.Mutex
	records := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(records.Close)

	accessKey, secretKey := s3mock.SecretCredentials()
	cfg := stores3.Config{
		Endpoint:  strings.TrimPrefix(records.URL, "http://"),
		Region:    "us-east-1",
		Bucket:    bucket,
		Prefix:    "tenant/path/",
		AccessKey: accessKey,
		SecretKey: secretKey,
		CredsType: stores3.CredsTypeAccessKey,
	}
	s := newStore(t, cfg)
	ctx := context.Background()

	writeBlob(t, s, "key", []byte("prefixed"))
	require.Equal(t, []byte("prefixed"), readBlob(t, s, "key"))

	// Confirm objects live under the prefix in the configured bucket by
	// reading the backing store directly.
	obj, err := backend.GetObject(bucket, "tenant/path/key", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = obj.Contents.Close() })
	body, err := io.ReadAll(obj.Contents)
	require.NoError(t, err)
	require.Equal(t, []byte("prefixed"), body)

	// Requests address the prefixed path.
	mu.Lock()
	found := false
	for _, p := range paths {
		if strings.Contains(p, "/"+bucket+"/tenant/path/key") {
			found = true
		}
	}
	mu.Unlock()
	require.True(t, found, "wire requests must include the prefix: %v", paths)

	require.NoError(t, s.Delete(ctx, "key"))
	_, err = backend.GetObject(bucket, "tenant/path/key", nil)
	require.Error(t, err)
	requireEmptyDir(t, spoolDir)
}

type capturedRequest struct {
	Method      string
	Path        string
	Query       string
	IfNoneMatch string
}

func (c capturedRequest) isFinal(method, key string, multipart bool) bool {
	if c.Method != method {
		return false
	}
	if !strings.HasSuffix(c.Path, "/"+key) {
		return false
	}
	hasUploadID := strings.Contains(c.Query, "uploadId=")
	if multipart {
		return method == http.MethodPost && hasUploadID
	}
	return method == http.MethodPut && !hasUploadID
}

type faultServer struct {
	server  *httptest.Server
	backend *s3mem.Backend
	real    http.Handler

	mu       sync.Mutex
	requests []capturedRequest
	// handle runs before the real handler. It returns handled=true to skip
	// the real handler. When drop is true the real handler is still run into
	// a recorder (so the mock commits) and the connection is then closed
	// without writing a response.
	handle func(w http.ResponseWriter, r *http.Request, body []byte) (handled bool, status int, drop bool)
}

func newFaultServer(t *testing.T, bucket string) *faultServer {
	t.Helper()
	backend := s3mem.New()
	if bucket != "" {
		require.NoError(t, backend.CreateBucket(bucket))
	}
	fs := &faultServer{
		backend: backend,
		real:    gofakes3.New(backend, gofakes3.WithTimeSkewLimit(0)).Server(),
	}

	fs.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))

		fs.mu.Lock()
		fs.requests = append(fs.requests, capturedRequest{
			Method:      r.Method,
			Path:        r.URL.Path,
			Query:       r.URL.RawQuery,
			IfNoneMatch: r.Header.Get("If-None-Match"),
		})
		fs.mu.Unlock()

		if fs.handle != nil {
			handled, status, drop := fs.handle(w, r, body)
			if drop {
				rec := httptest.NewRecorder()
				r.Body = io.NopCloser(bytes.NewReader(body))
				fs.real.ServeHTTP(rec, r)
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
				panic("faultServer: response writer cannot be hijacked")
			}
			if handled {
				if status != 0 {
					w.WriteHeader(status)
				}
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		fs.real.ServeHTTP(w, r)
	}))
	t.Cleanup(fs.server.Close)
	return fs
}

func (f *faultServer) captured() []capturedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]capturedRequest, len(f.requests))
	copy(out, f.requests)
	return out
}

func (f *faultServer) finalRequests(method, key string, multipart bool) []capturedRequest {
	var out []capturedRequest
	for _, req := range f.captured() {
		if req.isFinal(method, key, multipart) {
			out = append(out, req)
		}
	}
	return out
}

func faultConfig(fs *faultServer, bucket string, threshold int64) stores3.Config {
	accessKey, secretKey := s3mock.SecretCredentials()
	return stores3.Config{
		Endpoint:           strings.TrimPrefix(fs.server.URL, "http://"),
		Region:             "us-east-1",
		Bucket:             bucket,
		AccessKey:          accessKey,
		SecretKey:          secretKey,
		CredsType:          stores3.CredsTypeAccessKey,
		MultipartThreshold: threshold,
	}
}

func TestS3PublicationOutcome(t *testing.T) {
	t.Run("successful publication sends conditional header on both paths", func(t *testing.T) {
		isolateTempDir(t)
		const bucket = "fault-ok"
		fs := newFaultServer(t, bucket)
		s := newStore(t, faultConfig(fs, bucket, stores3.TestMultipartThreshold))

		writeBlob(t, s, "single", []byte("single-payload"))
		require.Equal(t, []byte("single-payload"), readBlob(t, s, "single"))
		final := fs.finalRequests(http.MethodPut, "single", false)
		require.Len(t, final, 1)
		require.Equal(t, "*", final[0].IfNoneMatch, "final PUT must send If-None-Match: *")

		large := bytes.Repeat([]byte("M"), stores3.TestMultipartThreshold+256)
		writeBlob(t, s, "multi", large)
		require.Equal(t, large, readBlob(t, s, "multi"))
		final = fs.finalRequests(http.MethodPost, "multi", true)
		require.Len(t, final, 1)
		require.Equal(t, "*", final[0].IfNoneMatch, "CompleteMultipartUpload must send If-None-Match: *")
	})

	t.Run("multi-part publish uploads every part and completes conditionally", func(t *testing.T) {
		spoolDir := isolateTempDir(t)
		const bucket = "fault-multi-part"
		fs := newFaultServer(t, bucket)
		s := newStore(t, faultConfig(fs, bucket, stores3.TestMultipartThreshold))

		payload := make([]byte, minMultipartPartSize+12345)
		for i := range payload {
			payload[i] = byte(i % 251)
		}

		writeBlob(t, s, "multi", payload)

		stored, getErr := fs.backend.GetObject(bucket, "multi", nil)
		require.NoError(t, getErr)
		storedBytes, readErr := io.ReadAll(stored.Contents)
		require.NoError(t, stored.Contents.Close())
		require.NoError(t, readErr)
		require.Equal(t, payload, storedBytes, "assembled multipart object must equal the payload")
		require.Equal(t, payload, readBlob(t, s, "multi"))

		var partNumbers []string
		for _, req := range fs.captured() {
			if req.Method == http.MethodPut && strings.Contains(req.Query, "uploadId=") &&
				strings.Contains(req.Query, "partNumber=") {
				q, parseErr := url.ParseQuery(req.Query)
				require.NoError(t, parseErr)
				partNumbers = append(partNumbers, q.Get("partNumber"))
			}
		}
		require.Equal(t, []string{"1", "2"}, partNumbers,
			"payload above one minimum part must upload two sequentially numbered parts")
		final := fs.finalRequests(http.MethodPost, "multi", true)
		require.Len(t, final, 1)
		require.Equal(t, "*", final[0].IfNoneMatch, "CompleteMultipartUpload must send If-None-Match: *")
		requireEmptyDir(t, spoolDir)
	})

	t.Run("failure before final send", func(t *testing.T) {
		spoolDir := isolateTempDir(t)
		const bucket = "fault-cancel"
		fs := newFaultServer(t, bucket)
		s := newStore(t, faultConfig(fs, bucket, stores3.TestMultipartThreshold))

		ctx, cancel := context.WithCancel(context.Background())
		w, err := s.Create(ctx, "key")
		require.NoError(t, err)
		_, err = w.Write([]byte("payload"))
		require.NoError(t, err)
		cancel()

		err = w.Close()
		require.Error(t, err)
		require.NotErrorIs(t, err, blob.ErrPublicationUnknown, "canceled before send must not be unknown: %v", err)
		require.NotErrorIs(t, err, blob.ErrExists)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, fs.finalRequests(http.MethodPut, "key", false), "no final request may be sent after cancellation")
		_, getErr := fs.backend.GetObject(bucket, "key", nil)
		require.Error(t, getErr)
		requireEmptyDir(t, spoolDir)
		_, err = w.Write([]byte("x"))
		require.Error(t, err)
		require.NoError(t, w.Abort())
	})

	t.Run("server failure before commit", func(t *testing.T) {
		spoolDir := isolateTempDir(t)
		const bucket = "fault-503"
		fs := newFaultServer(t, bucket)
		fs.handle = func(w http.ResponseWriter, r *http.Request, body []byte) (bool, int, bool) {
			if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/key") && r.URL.Query().Get("uploadId") == "" {
				return true, http.StatusServiceUnavailable, false
			}
			return false, 0, false
		}
		s := newStore(t, faultConfig(fs, bucket, stores3.TestMultipartThreshold))
		w, err := s.Create(context.Background(), "key")
		require.NoError(t, err)
		_, err = w.Write([]byte("payload"))
		require.NoError(t, err)

		err = w.Close()
		require.Error(t, err)
		require.NotErrorIs(t, err, blob.ErrPublicationUnknown, "definitive 503 must not be unknown: %v", err)
		require.NotErrorIs(t, err, blob.ErrExists)
		final := fs.finalRequests(http.MethodPut, "key", false)
		require.Len(t, final, 1, "final request must not be retried")
		require.Equal(t, "*", final[0].IfNoneMatch)
		_, getErr := fs.backend.GetObject(bucket, "key", nil)
		require.Error(t, getErr)
		requireEmptyDir(t, spoolDir)
		require.NoError(t, w.Abort())
	})

	t.Run("definitive 409", func(t *testing.T) {
		spoolDir := isolateTempDir(t)
		const bucket = "fault-409"
		fs := newFaultServer(t, bucket)
		fs.handle = func(w http.ResponseWriter, r *http.Request, body []byte) (bool, int, bool) {
			if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/key") && r.URL.Query().Get("uploadId") == "" {
				return true, http.StatusConflict, false
			}
			return false, 0, false
		}
		s := newStore(t, faultConfig(fs, bucket, stores3.TestMultipartThreshold))
		w, err := s.Create(context.Background(), "key")
		require.NoError(t, err)
		_, err = w.Write([]byte("payload"))
		require.NoError(t, err)

		err = w.Close()
		require.Error(t, err)
		require.NotErrorIs(t, err, blob.ErrPublicationUnknown, "409 is not ambiguous: %v", err)
		require.NotErrorIs(t, err, blob.ErrExists, "generic 409 is not proof of an existing blob: %v", err)
		final := fs.finalRequests(http.MethodPut, "key", false)
		require.Len(t, final, 1, "final request must not be replayed")
		require.Equal(t, "*", final[0].IfNoneMatch)
		_, getErr := fs.backend.GetObject(bucket, "key", nil)
		require.Error(t, getErr)
		requireEmptyDir(t, spoolDir)
		require.NoError(t, w.Abort())
	})

	t.Run("definitive 412 on multipart completion aborts session", func(t *testing.T) {
		spoolDir := isolateTempDir(t)
		const bucket = "fault-412-multipart"
		fs := newFaultServer(t, bucket)
		fs.handle = func(w http.ResponseWriter, r *http.Request, body []byte) (bool, int, bool) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/key") && r.URL.Query().Get("uploadId") != "" {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusPreconditionFailed)
				_, _ = io.WriteString(w, `<Error><Code>PreconditionFailed</Code><Message>precondition failed</Message></Error>`)
				return true, 0, false
			}
			return false, 0, false
		}
		s := newStore(t, faultConfig(fs, bucket, stores3.TestMultipartThreshold))
		payload := bytes.Repeat([]byte("P"), stores3.TestMultipartThreshold+128)
		w, err := s.Create(context.Background(), "key")
		require.NoError(t, err)
		_, err = w.Write(payload)
		require.NoError(t, err)

		err = w.Close()
		require.Error(t, err)
		require.ErrorIs(t, err, blob.ErrExists, "definitive 412 is a conflict: %v", err)
		var sdkResp minio.ErrorResponse
		require.ErrorAs(t, err, &sdkResp, "definitive conflict must preserve SDK cause: %v", err)
		require.Equal(t, minio.PreconditionFailed, sdkResp.Code)
		require.NotErrorIs(t, err, blob.ErrPublicationUnknown)
		final := fs.finalRequests(http.MethodPost, "key", true)
		require.Len(t, final, 1)
		require.Equal(t, "*", final[0].IfNoneMatch)

		// The failed multipart session must be aborted, leaving no uploads and
		// no final key.
		aborted := false
		for _, req := range fs.captured() {
			if req.Method == http.MethodDelete && strings.Contains(req.Query, "uploadId=") {
				aborted = true
			}
		}
		require.True(t, aborted, "failed multipart completion must abort the upload session")
		_, getErr := fs.backend.GetObject(bucket, "key", nil)
		require.Error(t, getErr)
		requireEmptyDir(t, spoolDir)
		require.NoError(t, w.Abort())
	})

	for _, tc := range []struct {
		name      string
		size      int
		multipart bool
	}{
		{name: "dropped response after commit single PUT", size: 7, multipart: false},
		{name: "dropped response after commit multipart", size: minMultipartPartSize + 128, multipart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spoolDir := isolateTempDir(t)
			const bucket = "fault-dropped"
			fs := newFaultServer(t, bucket)
			var dropped atomic.Bool
			fs.handle = func(w http.ResponseWriter, r *http.Request, body []byte) (bool, int, bool) {
				final := false
				if tc.multipart {
					final = r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/key") && r.URL.Query().Get("uploadId") != ""
				} else {
					final = r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/key") && r.URL.Query().Get("uploadId") == ""
				}
				if !final {
					return false, 0, false
				}
				if dropped.CompareAndSwap(false, true) {
					// Commit through the real handler and drop the response.
					return false, 0, true
				}
				// Any replay reaches the real handler, which now reports 412.
				return false, 0, false
			}

			s := newStore(t, faultConfig(fs, bucket, stores3.TestMultipartThreshold))
			payload := bytes.Repeat([]byte("D"), max(1, tc.size))
			if !tc.multipart {
				payload = []byte("payload")
			}
			w, err := s.Create(context.Background(), "key")
			require.NoError(t, err)
			_, err = w.Write(payload)
			require.NoError(t, err)

			err = w.Close()
			require.Error(t, err)
			require.ErrorIs(t, err, blob.ErrPublicationUnknown, "lost response after commit must report unknown outcome: %v", err)
			require.NotErrorIs(t, err, blob.ErrExists, "lost response must never be classified as ErrExists: %v", err)

			method := http.MethodPut
			if tc.multipart {
				method = http.MethodPost
			}
			final := fs.finalRequests(method, "key", tc.multipart)
			require.Len(t, final, 1, "publishing request must not be replayed")
			require.Equal(t, "*", final[0].IfNoneMatch)

			// The mock committed; the writer must not delete the final key.
			obj, getErr := fs.backend.GetObject(bucket, "key", nil)
			require.NoError(t, getErr, "ambiguous outcome must not delete the final key")
			committed, readErr := io.ReadAll(obj.Contents)
			require.NoError(t, obj.Contents.Close())
			require.NoError(t, readErr)
			require.Equal(t, payload, committed)

			// No request may delete the final key without an uploadId.
			for _, req := range fs.captured() {
				if req.Method == http.MethodDelete && strings.HasSuffix(req.Path, "/key") {
					require.NotEmpty(t, req.Query, "final key must not be deleted after unknown outcome: %v", req)
				}
			}

			requireEmptyDir(t, spoolDir)
			// Writer is terminal: no write, Abort is a no-op, Close repeats the
			// unknown outcome without a new transaction.
			_, err = w.Write([]byte("late"))
			require.Error(t, err)
			require.NoError(t, w.Abort())
			require.ErrorIs(t, w.Close(), blob.ErrPublicationUnknown)
			require.Len(t, fs.finalRequests(method, "key", tc.multipart), 1)
		})
	}
}

func TestS3ConfigValidation(t *testing.T) {
	cfg := s3mock.New(t)

	_, err := stores3.New(stores3.Config{Bucket: cfg.Bucket, CredsType: stores3.CredsTypeIAM})
	require.Error(t, err, "endpoint is required")

	_, err = stores3.New(stores3.Config{Endpoint: cfg.Endpoint, CredsType: stores3.CredsTypeIAM})
	require.Error(t, err, "bucket is required")

	bad := cfg
	bad.CredsType = "unknown-provider"
	_, err = stores3.New(bad)
	require.Error(t, err, "unknown credentials provider must be rejected")

	noKeys := cfg
	noKeys.AccessKey = ""
	noKeys.SecretKey = ""
	_, err = stores3.New(noKeys)
	require.Error(t, err, "static credentials require both key and secret")

	for _, creds := range []string{
		stores3.CredsTypeAccessKey,
		stores3.CredsTypeFileAWS,
		stores3.CredsTypeFileMinio,
		stores3.CredsTypeIAM,
	} {
		c := cfg
		c.CredsType = creds
		_, err := stores3.New(c)
		require.NoError(t, err, "provider %s must be accepted", creds)
	}
}
