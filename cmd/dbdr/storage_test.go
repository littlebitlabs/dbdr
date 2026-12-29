package main

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/schema"
	"github.com/littlebitlabs/dbdr/internal/store"
	"github.com/littlebitlabs/dbdr/internal/store/s3test"
)

// Issue #37 at the level of the commands.

func s3Server(t *testing.T) (*s3test.Server, []string) {
	t.Helper()
	resetFake(t)
	resetOutcome(t)
	srv := s3test.New(t)
	t.Cleanup(func() { store.Use(nil) })
	return srv, []string{"--s3-endpoint=" + srv.URL, "--s3-allow-http"}
}

func TestDumpToS3AndVerify(t *testing.T) {
	srv, s3 := s3Server(t)
	pub, priv := keyPair(t)
	args := append([]string{"-e=mysql", "-un=u", "-db=a,b", "-o=s3://bk/nightly/dump.sql", "--encrypt-to=" + pub}, s3...)
	if err := run(args); err != nil {
		t.Fatal(err)
	}
	want := []string{"bk/nightly/dump.sql.manifest.json", "bk/nightly/dump_a.sql.enc", "bk/nightly/dump_b.sql.enc"}
	if got := srv.Names(); !reflect.DeepEqual(got, want) {
		t.Fatalf("objects %v, want %v", got, want)
	}
	for _, op := range srv.Ops {
		if op != "create" && op != "part" && op != "complete" && op != "put" {
			t.Errorf("a dump asked for %q, which a write-only credential may not", op)
		}
	}
	verify := append([]string{"s3://bk/nightly/dump.sql.manifest.json", "--decrypt-key=" + priv}, s3...)
	out := captureStdout(t, func() {
		if err := runVerify(verify); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "2 file(s): present, size and SHA-256 as recorded") {
		t.Errorf("verify said: %s", out)
	}
	out = captureStdout(t, func() {
		if err := runDecrypt(append([]string{"--decrypt-key=" + priv}, append(s3, "s3://bk/nightly/dump_a.sql.enc")...)); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "CREATE TABLE t") {
		t.Errorf("decrypt wrote %q", out)
	}

	data, _ := srv.Get("bk/nightly/dump_a.sql.enc")
	srv.Set("bk/nightly/dump_a.sql.enc", append([]byte{'x'}, data[1:]...))
	captureStdout(t, func() {
		if err := runVerify(append([]string{"s3://bk/nightly/dump.sql.manifest.json"}, s3...)); exitcode.Of(err) != exitcode.VerifyFailed {
			t.Errorf("verify of a changed object: %v", err)
		}
	})
}

// A run that fails leaves no object, also not of the databases that were
// already dumped, and no manifest.
func TestFailedDumpToS3LeavesNothing(t *testing.T) {
	refuse := func(op, suffix string) func(string, http.ResponseWriter, *http.Request) bool {
		return func(o string, w http.ResponseWriter, r *http.Request) bool {
			if o == op && strings.HasSuffix(r.URL.Path, suffix) {
				s3test.Error(w, 403, "AccessDenied")
				return true
			}
			return false
		}
	}
	for name, fail := range map[string]func(string, http.ResponseWriter, *http.Request) bool{
		"the server":               nil,
		"the second database":      refuse("create", "dump_b.sql"),
		"completing the second":    refuse("complete", "dump_b.sql"),
		"writing the manifest":     refuse("put", ".json"),
		"a part of the first file": refuse("part", "dump_a.sql"),
	} {
		t.Run(name, func(t *testing.T) {
			srv, s3 := s3Server(t)
			srv.Fail = fail
			if fail == nil {
				fakeDumpErr = errors.New("server went away")
				defer func() { fakeDumpErr = nil }()
			}
			if err := run(append([]string{"-e=mysql", "-un=u", "-db=a,b", "-o=s3://bk/dump.sql"}, s3...)); err == nil {
				t.Fatal("the dump succeeded")
			}
			if len(srv.Names()) != 0 || srv.Uploads() != 0 {
				t.Errorf("left: %v and %d uploads", srv.Names(), srv.Uploads())
			}
		})
	}
}

func TestDumpToS3Prefix(t *testing.T) {
	srv, s3 := s3Server(t)
	if err := run(append([]string{"-e=mysql", "-un=u", "-db=a", "-o=s3://bk/nightly/"}, s3...)); err != nil {
		t.Fatal(err)
	}
	for _, n := range srv.Names() {
		if !strings.HasPrefix(n, "bk/nightly/a_20") {
			t.Errorf("object %s", n)
		}
	}
	if len(srv.Names()) != 2 {
		t.Errorf("objects %v", srv.Names())
	}
}

func TestS3Refusals(t *testing.T) {
	_, s3 := s3Server(t)
	dir := t.TempDir()
	base := []string{"-e=mysql", "-un=u", "-db=a", "--only=data", "-fmt=native"}
	for name, args := range map[string][]string{
		"flag without an object":  append(base, "-o="+dir+"/x.zip", "--s3-region=eu"),
		"output and schema apart": append(append(base, "-o=s3://bk/x.zip", "--schema-output="+dir+"/s.sql"), s3...),
		"two buckets":             append(append(base, "-o=s3://bk/x.zip", "--schema-output=s3://other/s.sql"), s3...),
		"no key":                  append(append(base, "-o=s3://bk", "--schema-output=s3://bk/s.sql"), s3...),
		"http":                    append(base, "-o=s3://bk/x.zip", s3[0]),
	} {
		if err := run(args); exitcode.Of(err) != exitcode.Usage {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := runDecrypt(append([]string{"--decrypt-key=x", "-o=s3://bk/plain", "s3://bk/x.enc"}, s3...)); exitcode.Of(err) != exitcode.Usage {
		t.Errorf("decrypt to a bucket: %v", err)
	}
}

func TestDiscoverPortableFilesInS3(t *testing.T) {
	srv, _ := s3Server(t)
	s, err := store.NewS3(t.Context(), store.Options{Endpoint: srv.URL, AllowHTTP: true, Buckets: []string{"bk"}})
	if err != nil {
		t.Fatal(err)
	}
	store.Use(s)
	for _, n := range []string{"shop.dbdata", "shop_orders.dbdata", "shop_other.dbdata", "shop_orders.dbdata.enc"} {
		srv.Set("bk/d/"+n, []byte("x"))
	}
	for _, c := range []struct {
		data   string
		tables []schema.Table
		want   []string
	}{
		{"shop.dbdata", []schema.Table{{Name: "orders"}, {Name: "small"}}, []string{"shop.dbdata", "shop_orders.dbdata"}},
		{"shop.dbdata", nil, []string{"shop.dbdata", "shop_orders.dbdata", "shop_other.dbdata"}},
		{"shop.dbdata" + envelope.Ext, nil, []string{"shop_orders.dbdata.enc"}},
	} {
		got, err := discoverPortableDataFiles("s3://bk/d/"+c.data, c.tables)
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, g := range got {
			names[filepath.Base(g)] = true
		}
		for _, w := range c.want {
			if !names[w] {
				t.Errorf("%s: %v lacks %s", c.data, got, w)
			}
		}
		if len(got) != len(c.want) {
			t.Errorf("%s: %v, want %v", c.data, got, c.want)
		}
	}
}

func TestRestoreFromS3(t *testing.T) {
	srv, s3 := s3Server(t)
	path := nativeZip(t, "shop/orders.native", "shop/users.native")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	srv.Set("bk/data.zip", data)
	if err := runRestore(append([]string{"-e=mysql", "-un=u", "--data=s3://bk/data.zip"}, s3...)); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(lastFake.events, " "); !strings.Contains(got, "load shop.orders") || !strings.Contains(got, "load shop.users") {
		t.Errorf("events: %s", got)
	}
	err = runRestore(append([]string{"-e=mysql", "-un=u", "--data=s3://bk/none.zip"}, s3...))
	if err == nil || lastFake.connected || !strings.Contains(err.Error(), "s3://bk/none.zip") {
		t.Errorf("a missing object: %v", err)
	}
}
