package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// restate is st as a later process reads it.
func restate(t *testing.T, k Kept) State {
	t.Helper()
	st, err := k.State()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var out State
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func put(t *testing.T, k Kept, data []byte) {
	t.Helper()
	if _, err := k.Write(data); err != nil {
		t.Fatal(err)
	}
}

func TestKeptLocal(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	t.Cleanup(Suspend)
	k, err := CreateKept(p)
	if err != nil {
		t.Fatal(err)
	}
	put(t, k, []byte("one"))
	if ok, err := k.Settle(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	st := restate(t, k)
	put(t, k, []byte("lost"))
	Suspend()

	if k, err = Reopen(st); err != nil {
		t.Fatal(err)
	}
	put(t, k, []byte("two"))
	if err := Commit(); err == nil {
		t.Error("an open file was committed")
	}
	if err := k.Close(); err != nil {
		t.Fatal(err)
	}
	st = restate(t, k)
	if _, err := os.Stat(p); err == nil {
		t.Error("the file has its name before Commit")
	}
	info, _ := os.Stat(p + Partial)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	if err := Commit(); err != nil {
		t.Fatal(err)
	}
	Suspend()
	// A run that ended between Commit and its last step does it again.
	if _, err = Reopen(st); err != nil {
		t.Fatal(err)
	}
	if err := Commit(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != "onetwo" {
		t.Errorf("content %q", got)
	}

	// Too short, or gone.
	_ = os.WriteFile(p+Partial, []byte("on"), 0o600)
	if _, err := Reopen(State{Path: p, Size: 3}); err == nil || !strings.Contains(err.Error(), "2 bytes") {
		t.Errorf("a shortened file: %v", err)
	}
	_ = os.Remove(p + Partial)
	if _, err := Reopen(State{Path: p, Size: 3}); err == nil {
		t.Error("a file that is gone was taken up")
	}
}

func TestKeptRollback(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	k, err := CreateKept(p)
	if err != nil {
		t.Fatal(err)
	}
	put(t, k, []byte("x"))
	if left := Rollback(); len(left) > 0 {
		t.Error(left)
	}
	if left, _ := filepath.Glob(p + "*"); len(left) > 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestKeptUpload(t *testing.T) {
	srv, s := setup(t)
	want := random(3*MinPartSize + 1234)
	k, err := CreateKept("s3://b/k")
	if err != nil {
		t.Fatal(err)
	}
	put(t, k, want[:1000])
	if ok, err := k.Settle(); ok || err != nil {
		t.Fatalf("a part under the minimum was sent: %v, %v", ok, err)
	}
	put(t, k, want[1000:MinPartSize]) // fills a part
	if ok, err := k.Settle(); !ok || err != nil {
		t.Fatal(ok, err)
	}
	st := restate(t, k)
	put(t, k, random(MinPartSize))
	if ok, err := k.Settle(); !ok || err != nil { // a part a killed run sent and never recorded
		t.Fatal(ok, err)
	}
	Suspend()

	// A new client, as in a new process.
	s2, err := NewS3(context.Background(), Options{Endpoint: srv.URL, AllowHTTP: true, PartSize: MinPartSize + 99, Buckets: s.buckets})
	if err != nil {
		t.Fatal(err)
	}
	Use(s2)
	if k, err = Reopen(st); err != nil {
		t.Fatal(err)
	}
	put(t, k, want[MinPartSize:])
	if err := k.Close(); err != nil {
		t.Fatal(err)
	}
	if _, there := srv.Get("b/k"); there {
		t.Error("the object is there before Commit")
	}
	st = restate(t, k)
	Suspend()
	if k, err = Reopen(st); err != nil {
		t.Fatal(err)
	}
	if err := Commit(); err != nil {
		t.Fatal(err)
	}
	got, _ := srv.Get("b/k")
	if !bytes.Equal(got, want) {
		t.Errorf("the object has %d bytes, want %d, and differs", len(got), len(want))
	}
	n, sum, ok := Uploaded("s3://b/k")
	h := sha256.Sum256(want)
	if w := hex.EncodeToString(h[:]); !ok || n != int64(len(want)) || sum != w {
		t.Errorf("recorded %d %s %v", n, sum, ok)
	}
}

func TestKeptUploadGone(t *testing.T) {
	_, _ = setup(t)
	k, err := CreateKept("s3://b/k")
	if err != nil {
		t.Fatal(err)
	}
	put(t, k, random(MinPartSize))
	if _, err := k.Settle(); err != nil {
		t.Fatal(err)
	}
	st := restate(t, k)
	Rollback() // stands for the bucket's lifecycle rule
	if k, err = Reopen(st); err != nil {
		t.Fatal(err)
	}
	_, err = k.Write(random(MinPartSize))
	if cerr := k.Close(); err == nil {
		err = cerr
	}
	if err == nil || !strings.Contains(err.Error(), "lifecycle") {
		t.Errorf("an upload that is gone: %v", err)
	}
	Rollback()
}

// Whatever the sizes of the tables, each can be recorded once the upload
// has 5 MiB: what is held never falls short of a part.
func TestKeptUploadAlwaysSettles(t *testing.T) {
	srv, _ := setup(t)
	k, err := CreateKept("s3://b/k")
	if err != nil {
		t.Fatal(err)
	}
	var want []byte
	for i, n := range []int{MinPartSize, 8_000_000, 8_000_001, 2*MinPartSize + 1, 3*MinPartSize - 1} {
		data := random(n)
		want = append(want, data...)
		put(t, k, data)
		if ok, err := k.Settle(); !ok || err != nil {
			t.Errorf("after table %d: %v, %v", i, ok, err)
		}
	}
	if err := k.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Commit(); err != nil {
		t.Fatal(err)
	}
	if got, _ := srv.Get("b/k"); !bytes.Equal(got, want) {
		t.Errorf("%d bytes, want %d", len(got), len(want))
	}
}
