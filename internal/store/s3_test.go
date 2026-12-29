package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"io"
	"io/fs"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/store/s3test"
)

func setup(t *testing.T) (*s3test.Server, *S3) {
	t.Helper()
	srv := s3test.New(t)
	s, err := NewS3(context.Background(), Options{Endpoint: srv.URL, AllowHTTP: true, PartSize: MinPartSize, Buckets: []string{"b"}})
	if err != nil {
		t.Fatal(err)
	}
	Use(s)
	t.Cleanup(func() { Use(nil) })
	return srv, s
}

func random(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(int64(n))).Read(b)
	return b
}

func write(t *testing.T, p string, data []byte) {
	t.Helper()
	w, err := Create(p)
	if err != nil {
		t.Fatal(err)
	}
	for len(data) > 0 { // in uneven pieces
		n := min(len(data), 1_300_007)
		if _, err := w.Write(data[:n]); err != nil {
			t.Fatal(err)
		}
		data = data[n:]
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestUploadAppearsOnlyAtCommit(t *testing.T) {
	srv, _ := setup(t)
	files := map[string][]byte{
		"b/d/empty": {}, "b/d/small": []byte("x"),
		"b/d/exact": random(2 * MinPartSize), "b/d/large": random(2*MinPartSize + 12345),
	}
	for name, data := range files {
		write(t, Scheme+name, data)
	}
	if got := srv.Names(); len(got) != 0 {
		t.Fatalf("objects before the commit: %v", got)
	}
	if err := Commit(); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if got, ok := srv.Get(name); !ok || !bytes.Equal(got, data) {
			t.Errorf("%s: %d bytes there (%v), want %d", name, len(got), ok, len(data))
		}
		sum := sha256.Sum256(data)
		if n, got, ok := Uploaded(Scheme + name); !ok || n != int64(len(data)) || got != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: recorded %d bytes, sha256 %s (%v)", name, n, got, ok)
		}
	}
	if n := srv.Uploads(); n != 0 {
		t.Errorf("%d uploads left open", n)
	}
}

func TestRollbackBeforeCommit(t *testing.T) {
	srv, _ := setup(t)
	srv.Set("b/old", []byte("an older dump"))
	write(t, "s3://b/old", random(MinPartSize+1))
	w, err := Create("s3://b/half")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(random(MinPartSize + 1))
	if left := Rollback(); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if got, _ := srv.Get("b/old"); string(got) != "an older dump" || !reflect.DeepEqual(srv.Names(), []string{"b/old"}) || srv.Uploads() != 0 {
		t.Errorf("objects %v, %d uploads, old is %q", srv.Names(), srv.Uploads(), got)
	}
	if _, err := w.Write([]byte("more")); err == nil {
		t.Error("a write after the rollback succeeded")
	}
}

// A cancelled run must still take back what it started.
func TestRollbackAfterCancel(t *testing.T) {
	srv := s3test.New(t)
	ctx, cancel := context.WithCancel(context.Background())
	s, err := NewS3(ctx, Options{Endpoint: srv.URL, AllowHTTP: true, Buckets: []string{"b"}})
	if err != nil {
		t.Fatal(err)
	}
	Use(s)
	defer Use(nil)
	write(t, "s3://b/x", []byte("rows"))
	cancel()
	if err := Commit(); !errors.Is(err, context.Canceled) {
		t.Errorf("commit after the cancel: %v", err)
	}
	Rollback()
	if srv.Uploads() != 0 || len(srv.Names()) != 0 {
		t.Errorf("%d uploads, objects %v", srv.Uploads(), srv.Names())
	}
}

func TestCommitFailsHalfWay(t *testing.T) {
	for _, versioned := range []bool{false, true} {
		srv, _ := setup(t)
		srv.Versioned = versioned
		srv.Set("b/one", []byte("last week's"))
		write(t, "s3://b/one", []byte("1"))
		write(t, "s3://b/two", []byte("2"))
		srv.Fail = func(op string, w http.ResponseWriter, r *http.Request) bool {
			if op == "complete" && strings.HasSuffix(r.URL.Path, "/two") {
				s3test.Error(w, 403, "AccessDenied")
				return true
			}
			return false
		}
		if err := Commit(); err == nil || !strings.Contains(err.Error(), "s3://b/two") {
			t.Fatalf("commit: %v", err)
		}
		if left := Rollback(); len(left) != 0 {
			t.Errorf("left behind: %v", left)
		}
		want := []string{}
		if versioned { // the older backup is current again
			want = []string{"b/one"}
			if got, _ := srv.Get("b/one"); string(got) != "last week's" {
				t.Errorf("b/one is %q", got)
			}
		}
		if got := srv.Names(); !reflect.DeepEqual(got, want) || srv.Uploads() != 0 {
			t.Errorf("versioned=%v: objects %v, want %v; %d uploads", versioned, got, want, srv.Uploads())
		}
	}
}

func TestRollbackSaysWhatItCannotDelete(t *testing.T) {
	srv, _ := setup(t)
	write(t, "s3://b/one", []byte("1"))
	if err := Commit(); err != nil {
		t.Fatal(err)
	}
	srv.Fail = func(op string, w http.ResponseWriter, r *http.Request) bool {
		if op == "delete" || op == "put" {
			s3test.Error(w, 403, "AccessDenied")
			return true
		}
		return false
	}
	if err := WriteFile("s3://b/m.json", []byte("{}")); err == nil {
		t.Fatal("the manifest was written")
	}
	if left := Rollback(); len(left) != 1 || !strings.Contains(left[0], "s3://b/one") {
		t.Errorf("left behind: %v", left)
	}
}

// The answer to a completion is lost: the SDK asks again and is told that
// there is no such upload, while the object is there.
func TestCommitAnswerLost(t *testing.T) {
	srv, _ := setup(t)
	write(t, "s3://b/x", random(MinPartSize+5))
	var lost atomic.Bool
	srv.After = func(op string, r *http.Request) bool { return op == "complete" && lost.CompareAndSwap(false, true) }
	if err := Commit(); err != nil {
		t.Fatal(err)
	}
	if !lost.Load() {
		t.Fatal("no answer was dropped")
	}
	if got, _ := srv.Get("b/x"); len(got) != MinPartSize+5 {
		t.Errorf("%d bytes", len(got))
	}
}

func TestPartIsSentAgain(t *testing.T) {
	srv, _ := setup(t)
	var failed atomic.Int32
	srv.Fail = func(op string, w http.ResponseWriter, r *http.Request) bool {
		if op == "part" && failed.Add(1) <= 2 {
			s3test.Error(w, 503, "SlowDown")
			return true
		}
		return false
	}
	data := random(MinPartSize + 5)
	write(t, "s3://b/x", data)
	if err := Commit(); err != nil {
		t.Fatal(err)
	}
	if got, _ := srv.Get("b/x"); !bytes.Equal(got, data) {
		t.Error("the content differs")
	}
}

func TestPartFailureReachesTheWriter(t *testing.T) {
	srv, _ := setup(t)
	srv.Fail = func(op string, w http.ResponseWriter, r *http.Request) bool {
		if op == "part" {
			s3test.Error(w, 403, "AccessDenied")
			return true
		}
		return false
	}
	w, err := Create("s3://b/x")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(random(MinPartSize))
	if err := w.Close(); err == nil || !strings.Contains(err.Error(), "part 1") {
		t.Errorf("close: %v", err)
	}
	if err := Commit(); err == nil {
		t.Error("an upload with a missing part was completed")
	}
}

func TestTooManyParts(t *testing.T) {
	_, s := setup(t)
	w, err := Create("s3://b/x")
	if err != nil {
		t.Fatal(err)
	}
	s.uploads[0].next = MaxParts + 1
	_, err = w.Write(random(MinPartSize))
	if err == nil || !strings.Contains(err.Error(), "--s3-part-size") {
		t.Errorf("write: %v", err)
	}
	for est, want := range map[int64]int64{0: DefaultPartSize, 100 << 30: DefaultPartSize, 4 << 40: 420 << 20, 1 << 60: MaxPartSize} {
		if got := PartSizeFor(est); got != want {
			t.Errorf("PartSizeFor(%d) = %d MiB, want %d MiB", est, got>>20, want>>20)
		}
	}
}

func TestReadAtAnyPosition(t *testing.T) {
	srv, _ := setup(t)
	data := random(2*blockSize + 777)
	srv.Set("b/x", data)
	f, err := Open("s3://b/x")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if f.Size() != int64(len(data)) {
		t.Fatalf("size %d", f.Size())
	}
	all, err := io.ReadAll(io.NewSectionReader(f, 0, f.Size()))
	if err != nil || !bytes.Equal(all, data) {
		t.Fatalf("read whole: %d bytes, %v", len(all), err)
	}
	for _, at := range []int64{0, blockSize - 3, 2*blockSize - 1, int64(len(data)) - 5} {
		got := make([]byte, 5)
		if n, err := f.ReadAt(got, at); n != 5 || err != nil || !bytes.Equal(got, data[at:at+5]) {
			t.Errorf("at %d: %d bytes, %v", at, n, err)
		}
	}
	if n, err := f.ReadAt(make([]byte, 9), f.Size()-4); n != 4 || err != io.EOF {
		t.Errorf("past the end: %d, %v", n, err)
	}
}

func TestObjectReplacedWhileRead(t *testing.T) {
	srv, _ := setup(t)
	srv.Set("b/x", random(blockSize+10))
	f, err := Open("s3://b/x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadAt(make([]byte, 5), 0); err != nil {
		t.Fatal(err)
	}
	srv.Set("b/x", random(blockSize+11))
	_, err = f.ReadAt(make([]byte, 5), blockSize)
	if err == nil || !strings.Contains(err.Error(), "replaced") || exitcode.Of(err) != exitcode.Archive {
		t.Errorf("read of the replaced object: %v", err)
	}
}

func TestMissingAndListed(t *testing.T) {
	srv, _ := setup(t)
	if _, err := Open("s3://b/none"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("open: %v", err)
	}
	if ok, err := Exists("s3://b/none"); ok || err != nil {
		t.Errorf("exists: %v, %v", ok, err)
	}
	srv.Fail = func(op string, w http.ResponseWriter, r *http.Request) bool {
		if op == "head" {
			w.WriteHeader(403)
			return true
		}
		return false
	}
	if _, err := Exists("s3://b/none"); err == nil {
		t.Error("a refusal was taken for a missing object")
	}
	for _, n := range []string{"b/d/t_a.dbdata", "b/d/t_a.dbdata.enc", "b/d/t.dbdata", "b/d/t_x/y.dbdata", "b/e/t_a.dbdata"} {
		srv.Set(n, nil)
	}
	got, err := List("s3://b/d/t_", ".dbdata")
	if err != nil || !reflect.DeepEqual(got, []string{"s3://b/d/t_a.dbdata"}) {
		t.Errorf("list: %v, %v", got, err)
	}
}

func TestCheckWriteLeavesNothing(t *testing.T) {
	srv, s := setup(t)
	if err := s.CheckWrite("s3://b/x"); err != nil {
		t.Fatal(err)
	}
	if srv.Uploads() != 0 || len(srv.Names()) != 0 {
		t.Errorf("%d uploads, %v", srv.Uploads(), srv.Names())
	}
	srv.Fail = func(op string, w http.ResponseWriter, r *http.Request) bool {
		s3test.Error(w, 404, "NoSuchBucket")
		return true
	}
	if err := s.CheckWrite("s3://b/x"); err == nil || exitcode.Of(err) != exitcode.Connect {
		t.Errorf("no bucket: %v", err)
	}
}

func TestSettingsRefused(t *testing.T) {
	srv := s3test.New(t)
	ctx := context.Background()
	new := func(o Options) error { _, err := NewS3(ctx, o); return err }
	want := func(what string, err error, text string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), text) || exitcode.Of(err) != exitcode.Usage {
			t.Errorf("%s: %v", what, err)
		}
	}
	want("http", new(Options{Endpoint: srv.URL}), "--s3-allow-http")
	want("user in the URL", new(Options{Endpoint: "https://me:secret@s3.example.com"}), "without a user name")
	t.Setenv("AWS_ENDPOINT_URL_S3", srv.URL)
	want("http from the environment", new(Options{}), "--s3-allow-http")
	t.Setenv("AWS_ENDPOINT_URL_S3", "")
	t.Setenv("AWS_REGION", "")
	want("no region", new(Options{}), "--s3-region")

	creds := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(creds, []byte("[default]\naws_access_key_id = a\naws_secret_access_key = b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", creds)
	if err := new(Options{Endpoint: srv.URL, AllowHTTP: true}); err != nil {
		t.Errorf("a private credentials file: %v", err)
	}
	if err := os.Chmod(creds, 0o644); err != nil {
		t.Fatal(err)
	}
	want("a readable credentials file", new(Options{Endpoint: srv.URL, AllowHTTP: true}), "chmod 600")
}

func TestPaths(t *testing.T) {
	for _, p := range []string{"s3://", "s3://b", "s3://b/", "s3:///k", "s3://b/a//b", "s3://b/../k", "s3://b/a/", "s3://u@b/k", "x/y"} {
		if _, _, err := Split(p); err == nil {
			t.Errorf("Split(%q) succeeded", p)
		}
	}
	if b, k, err := Split("s3://b/a/c d.zip"); b != "b" || k != "a/c d.zip" || err != nil {
		t.Errorf("Split: %q %q %v", b, k, err)
	}
	if got := Join(Dir("s3://b/a/m.json"), Rel(Dir("s3://b/a/m.json"), "s3://b/c/x")); got != "s3://b/c/x" {
		t.Errorf("Join and Rel: %q", got)
	}
}

func TestFlags(t *testing.T) {
	parse := func(paths []string, args ...string) (*Options, error) {
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		done := RegisterFlags(fs, true)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return done(paths...)
	}
	if o, err := parse([]string{"/tmp/x"}); o != nil || err != nil {
		t.Errorf("local: %v, %v", o, err)
	}
	if _, err := parse([]string{"/tmp/x"}, "--s3-region=eu"); err == nil {
		t.Error("a flag that does nothing was accepted")
	}
	o, err := parse([]string{"s3://b/x", ""}, "--s3-path-style=false", "--s3-part-size=64MiB")
	if err != nil || *o.PathStyle || o.PartSize != 64<<20 || o.Buckets[0] != "b" {
		t.Errorf("%+v, %v", o, err)
	}
	for _, bad := range []string{"--s3-part-size=1MiB", "--s3-part-size=6GiB", "--s3-path-style=maybe"} {
		if _, err := parse([]string{"s3://b/x"}, bad); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}
