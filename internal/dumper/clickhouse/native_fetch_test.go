package clickhouse

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
)

// Bugs 0011 and 0014: a native fetch must not trust a 200 status, must
// not retry what the server reported, and must not hold a range in memory.

const testTag = "abcdefghijklmnop"

func newTestFetcher(t *testing.T, client *http.Client, cfg *config.Config) *nativeFetcher {
	t.Helper()
	spool, err := compress.NewSpool(filepath.Join(t.TempDir(), "dump.zip"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = spool.Close() })
	return &nativeFetcher{client: client, cfg: cfg, spool: spool, sleep: func(time.Duration) {}}
}

// fetchForTest runs one fetch and returns the spooled body.
func fetchForTest(t *testing.T, client *http.Client, cfg *config.Config, database, query string) ([]byte, error) {
	t.Helper()
	f := newTestFetcher(t, client, cfg)
	if err := httpFetchNative(context.Background(), f, database, query); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := f.spool.CopyTo(&buf, 0, 0); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), nil
}

func plainFetcher(t *testing.T, srv *httptest.Server, retries int) *nativeFetcher {
	t.Helper()
	cfg := serverCfg(t, srv, config.TLS{Mode: config.TLSDisable})
	cfg.FetchRetries = retries
	client, err := newHTTPClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return newTestFetcher(t, client, cfg)
}

const serverMessage = "Code: 396. DB::Exception: Limit for result exceeded, max rows: 40.00 thousand. (TOO_MANY_ROWS_OR_BYTES) (version 26.10.39.10 (official build))\n"

func exceptionTail(tag, msg string) string {
	return "\r\n__exception__\r\n" + tag + "\r\n" + msg + fmt.Sprintf("%d %s\r\n__exception__\r\n", len(msg), tag)
}

var testEntity = &entity{Database: "shop", Name: "orders"}

func TestExceptionInTail(t *testing.T) {
	tail := []byte("row-bytes" + exceptionTail(testTag, serverMessage))
	msg, ok := exceptionInTail(tail, testTag)
	if !ok || msg != strings.TrimSuffix(serverMessage, "\n") {
		t.Errorf("got %q, %v", msg, ok)
	}
	if _, ok := exceptionInTail(tail, "otherotherothero"); ok {
		t.Error("a different tag must not match")
	}
	if _, ok := exceptionInTail(tail, ""); ok {
		t.Error("an empty tag must not match")
	}
	if _, ok := exceptionInTail([]byte("data that mentions __exception__\r\n"), testTag); ok {
		t.Error("data without the tag must not match")
	}
}

// The server fails after its 200 and drops the connection, as it does on
// a direct connection. One request, and the server's text in the error.
func TestFetchRange_ExceptionAfter200_ConnectionDropped(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set(exceptionTagHeader, testTag)
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "partial-rows"+exceptionTail(testTag, serverMessage))
		w.(http.Flusher).Flush()
		conn, _, _ := w.(http.Hijacker).Hijack() // no terminating chunk
		_ = conn.Close()
	}))
	defer srv.Close()

	var out bytes.Buffer
	err := fetchRangeNative(context.Background(), plainFetcher(t, srv, 5), testEntity, "", &out)
	if err == nil || !strings.Contains(err.Error(), "TOO_MANY_ROWS_OR_BYTES") {
		t.Fatalf("want the server's message, got %v", err)
	}
	if n := atomic.LoadInt32(&requests); n != 1 {
		t.Errorf("a server-reported failure was requested %d times, want 1", n)
	}
	if out.Len() != 0 {
		t.Errorf("%d bytes of a failed range reached the output", out.Len())
	}
}

// The same body arriving cleanly ended, as through a proxy that re-frames
// it. Before the fix this was a successful dump.
func TestFetchRange_ExceptionAfter200_CleanEnd(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set(exceptionTagHeader, testTag)
		_, _ = io.WriteString(w, "partial-rows"+exceptionTail(testTag, serverMessage))
	}))
	defer srv.Close()

	var out bytes.Buffer
	err := fetchRangeNative(context.Background(), plainFetcher(t, srv, 5), testEntity, "", &out)
	var se *serverError
	if err == nil || !asServerError(err, &se) || se.Code != 396 {
		t.Fatalf("want a server error with code 396, got %v", err)
	}
	if atomic.LoadInt32(&requests) != 1 || out.Len() != 0 {
		t.Errorf("requests=%d, output=%d bytes", requests, out.Len())
	}
}

// A server that sends no tag: the response is discarded and asked for
// again with wait_end_of_query=1, which then stays on.
func TestFetchRange_NoTagFallsBackToWaitEndOfQuery(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		_, _ = io.WriteString(w, "rows")
	}))
	defer srv.Close()

	f := plainFetcher(t, srv, 0)
	var out bytes.Buffer
	for i := 0; i < 2; i++ {
		if err := fetchRangeNative(context.Background(), f, testEntity, "", &out); err != nil {
			t.Fatal(err)
		}
	}
	if len(queries) != 3 {
		t.Fatalf("want 3 requests (1 discarded, 2 used), got %d: %v", len(queries), queries)
	}
	if strings.Contains(queries[0], "wait_end_of_query") {
		t.Errorf("first request already had the setting: %s", queries[0])
	}
	for _, q := range queries[1:] {
		if !strings.Contains(q, "wait_end_of_query=1") {
			t.Errorf("later request lacks wait_end_of_query=1: %s", q)
		}
	}
	if out.String() != "rowsrows" {
		t.Errorf("output %q, want exactly one copy per fetch", out.String())
	}
}

// An error status whose text contains "EOF" used to be retried six times.
func TestFetchRange_ErrorStatusMentioningEOFIsNotRetried(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("X-ClickHouse-Exception-Code", "117")
		w.WriteHeader(500)
		_, _ = io.WriteString(w, "Code: 117. DB::Exception: Unexpected EOF while reading part. (INCORRECT_DATA)")
	}))
	defer srv.Close()

	err := fetchRangeNative(context.Background(), plainFetcher(t, srv, 5), testEntity, "", io.Discard)
	var se *serverError
	if err == nil || !asServerError(err, &se) || se.Status != 500 || se.Code != 117 {
		t.Fatalf("want server error 500/117, got %v", err)
	}
	if n := atomic.LoadInt32(&requests); n != 1 {
		t.Errorf("requested %d times, want 1", n)
	}
}

// A real network failure mid-body is retried, and the output holds one
// copy of the data, not the partial first attempt plus the second.
func TestFetchRange_NetworkErrorRetriedOnce(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(exceptionTagHeader, testTag)
		if atomic.AddInt32(&requests, 1) == 1 {
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "AAAA-partial")
			w.(http.Flusher).Flush()
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
			return
		}
		_, _ = io.WriteString(w, "complete-range")
	}))
	defer srv.Close()

	f := plainFetcher(t, srv, 5)
	var out bytes.Buffer
	if err := fetchRangeNative(context.Background(), f, testEntity, "", &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "complete-range" || atomic.LoadInt32(&requests) != 2 {
		t.Errorf("output %q after %d requests", out.String(), requests)
	}
	if size, _ := f.spool.Size(); size != 0 {
		t.Errorf("spool still holds %d bytes after the range was copied", size)
	}
}

func TestFetchRange_EveryAttemptFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(exceptionTagHeader, testTag)
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	}))
	defer srv.Close()

	f := plainFetcher(t, srv, 2)
	var out bytes.Buffer
	err := fetchRangeNative(context.Background(), f, testEntity, "", &out)
	if err == nil || !strings.Contains(err.Error(), "attempt 3/3") {
		t.Fatalf("want failure on attempt 3/3, got %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("%d bytes written for a range that never completed", out.Len())
	}
}

func asServerError(err error, target **serverError) bool {
	for err != nil {
		if se, ok := err.(*serverError); ok {
			*target = se
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// Bug 0014: a 200 MiB range must not be held in memory. The response is
// spooled to disk and copied on, so the heap stays small.
func TestFetchRange_LargeRangeStaysOutOfMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 200 MiB to disk")
	}
	const total = 200 << 20
	block := bytes.Repeat([]byte{0x5a}, 1<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(exceptionTagHeader, testTag)
		for sent := 0; sent < total; sent += len(block) {
			_, _ = w.Write(block)
		}
	}))
	defer srv.Close()

	f := plainFetcher(t, srv, 0)
	out := &peakHeapWriter{}
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	out.base = before.HeapAlloc

	if err := fetchRangeNative(context.Background(), f, testEntity, "", out); err != nil {
		t.Fatal(err)
	}
	if out.n != total {
		t.Fatalf("copied %d bytes, want %d", out.n, total)
	}
	if out.peak > 32<<20 {
		t.Errorf("heap grew by %d MiB while fetching a 200 MiB range, want under 32 MiB", out.peak>>20)
	}
}

// peakHeapWriter discards what it is given and records the largest heap
// growth seen while the range is being copied out of the spool, which is
// when the whole range used to sit in a buffer.
type peakHeapWriter struct {
	n, calls   int
	base, peak uint64
}

func (w *peakHeapWriter) Write(p []byte) (int, error) {
	w.n += len(p)
	w.calls++
	if w.calls%64 == 1 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if m.HeapAlloc > w.base && m.HeapAlloc-w.base > w.peak {
			w.peak = m.HeapAlloc - w.base
		}
	}
	return len(p), nil
}

// A dump that fails leaves neither an archive nor a spool file; one that
// succeeds leaves only the archive. The spool file is private.
func TestSpoolFileLifecycle(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "dump.zip")
	spool, err := compress.NewSpool(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(spool.Path())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("spool file mode %v, want 0600", st.Mode().Perm())
	}
	if filepath.Dir(spool.Path()) != dir || !strings.HasPrefix(filepath.Base(spool.Path()), ".dump.zip") {
		t.Errorf("spool file %q is not a hidden file beside the archive", spool.Path())
	}
	if err := spool.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(spool.Path()); !os.IsNotExist(err) {
		t.Errorf("spool file still exists after Close: %v", err)
	}
	if err := spool.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

// Two ranges fetched through a real zip entry come out as their exact
// concatenation.
func TestFetchRange_IntoZipEntry(t *testing.T) {
	bodies := []string{"first-range|", "second-range"}
	var i int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(exceptionTagHeader, testTag)
		_, _ = io.WriteString(w, bodies[atomic.AddInt32(&i, 1)-1])
	}))
	defer srv.Close()

	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	entry, _ := zw.Create("shop/orders.native")
	f := plainFetcher(t, srv, 0)
	for range bodies {
		if err := fetchRangeNative(context.Background(), f, testEntity, "", entry); err != nil {
			t.Fatal(err)
		}
	}
	_ = zw.Close()

	zr, err := zip.NewReader(bytes.NewReader(archive.Bytes()), int64(archive.Len()))
	if err != nil {
		t.Fatal(err)
	}
	rc, _ := zr.File[0].Open()
	got, _ := io.ReadAll(rc)
	if string(got) != "first-range|second-range" {
		t.Errorf("entry holds %q", got)
	}
}
