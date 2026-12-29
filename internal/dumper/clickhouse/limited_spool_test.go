package clickhouse

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/compress"
)

// Issue #37: a range larger than the spool of a dump to object storage
// arrives whole; a failure in its last bytes is still found, and is not
// followed by a second attempt, whose rows would come after the first's.
func TestFetchLargerThanTheSpool(t *testing.T) {
	old := compress.MaxSpoolLimit
	compress.MaxSpoolLimit = 100_000
	defer func() { compress.MaxSpoolLimit = old }()
	body := strings.Repeat("row-", 200_000)

	for _, c := range []struct{ name, end, want string }{
		{"whole", "", ""},
		{"the server fails at the end", exceptionTail(testTag, serverMessage), "TOO_MANY_ROWS"},
		{"the connection breaks", "cut", "not retried"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var asked atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				w.Header().Set(exceptionTagHeader, testTag)
				if c.end == "cut" {
					w.Header().Set("Content-Length", "9999999")
					_, _ = io.WriteString(w, body)
					return
				}
				_, _ = io.WriteString(w, body+c.end)
			}))
			defer srv.Close()
			f := plainFetcher(t, srv, 5)
			spool, err := compress.OpenSpool("s3://b/x.zip", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer spool.Close()
			f.spool = spool
			var out bytes.Buffer
			err = fetchRangeNative(context.Background(), f, testEntity, "", &out)
			if n := asked.Load(); n != 1 {
				t.Errorf("%d requests", n)
			}
			if c.want == "" {
				if err != nil || out.String() != body {
					t.Errorf("%d bytes arrived, %v", out.Len(), err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error: %v", err)
			}
		})
	}
}
