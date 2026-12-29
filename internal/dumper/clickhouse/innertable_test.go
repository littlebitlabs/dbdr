package clickhouse

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/tablefilter"
)

// Bug 0022: the rows of a materialized view without TO are loaded into
// its hidden table while the view is detached.

const (
	innerUUID  = "a32f0453-81a3-4980-bbb9-ab4ab9b2559a"
	innerTable = "`d1`.`.inner_id." + innerUUID + "`"
	innerDDL   = "CREATE MATERIALIZED VIEW d1.mv (`h` DateTime) ENGINE = MergeTree ORDER BY h AS SELECT h FROM d1.src"
)

func viewRow(name, create string) string {
	return fmt.Sprintf("{\"database\":\"d1\",\"name\":%q,\"create_table_query\":%q}\n", name, create)
}

func ownRow(uuid, create string) string {
	return fmt.Sprintf("{\"uuid\":%q,\"create_table_query\":%q}\n", uuid, create)
}

func innerServer() *fakeServer {
	return &fakeServer{rows: "0", views: viewRow("mv", innerDDL), own: ownRow(innerUUID, innerDDL),
		insert: func(n int, w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) }}
}

func (f *fakeServer) cfg(t *testing.T) *config.Config {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	return serverCfg(t, srv, config.TLS{Mode: config.TLSDisable})
}

func (f *fakeServer) tablesSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tables...)
}

var mvRefs = []dumper.TableRef{{Database: "d1", Table: "mv"}, {Database: "d1", Table: "src"}}

func TestBeforeLoad_FindsTheHiddenTable(t *testing.T) {
	const quoted = "CREATE MATERIALIZED VIEW d1.`m v` (`h` DateTime) ENGINE = MergeTree ORDER BY h AS SELECT h FROM d1.src"
	for _, tc := range []struct{ name, view, create, uuid, want string }{
		{"with a UUID", "mv", innerDDL, innerUUID, innerTable},
		{"without a UUID", "mv", innerDDL, nilUUID, "`d1`.`.inner.mv`"},
		{"a name that needs quoting", "m v", quoted, nilUUID, "`d1`.`.inner.m v`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := innerServer()
			f.views, f.own = viewRow(tc.view, tc.create), ownRow(tc.uuid, tc.create)
			d, cfg := &Dumper{}, f.cfg(t)
			after, err := d.BeforeLoad(context.Background(), cfg, []dumper.TableRef{{Database: "d1", Table: tc.view}})
			if err != nil || after == nil {
				t.Fatalf("BeforeLoad: %v (after nil: %v)", err, after == nil)
			}
			if _, err := d.HasRows(context.Background(), cfg, "d1", tc.view); err != nil {
				t.Fatal(err)
			}
			// strings.Fields cuts a name with a space; compare what is left.
			want := strings.Fields("count " + tc.want)
			if got := f.tablesSeen(); len(got) != 1 || got[0] != want[0]+" "+want[1] {
				t.Errorf("counted %v, want %s", got, tc.want)
			}
			// Attached again, the view is addressed by its own name.
			if err := after(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := d.HasRows(context.Background(), cfg, "d1", "src"); err != nil {
				t.Fatal(err)
			}
			if got := d.hidden.of("d1", tc.view); got != tc.view {
				t.Errorf("after the load %s is still addressed as %s", tc.view, got)
			}
		})
	}
}

func TestBeforeLoad_NoHiddenTable_StopsBeforeTheFirstDetach(t *testing.T) {
	f := innerServer()
	f.views = viewRow("a_first", "CREATE MATERIALIZED VIEW d1.a_first TO d1.src AS SELECT 1 FROM d1.x") + f.views
	f.noOwn = true
	_, err := (&Dumper{}).BeforeLoad(context.Background(), f.cfg(t), mvRefs)
	if err == nil || !strings.Contains(err.Error(), "d1.mv") || exitcode.Of(err) != exitcode.Refused {
		t.Fatalf("want a refusal that names the view, got %v", err)
	}
	for _, r := range f.requests() {
		if strings.HasPrefix(r, "detach") {
			t.Errorf("a view was detached before the refusal: %v", f.requests())
		}
	}
}

// Every statement of the load goes to the hidden table, also after a
// network error, and the messages name the view.
func TestLoad_DetachedViewGoesToItsHiddenTable(t *testing.T) {
	f := innerServer()
	f.insert = func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			dropReply(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
	}
	l := f.loader(t, 5)
	if _, err := l.detachViews(context.Background(), mvRefs); err != nil {
		t.Fatal(err)
	}
	if err := l.load(context.Background(), "d1", "mv", openRows); err != nil {
		t.Fatalf("load: %v", err)
	}
	want := []string{"count " + innerTable, "insert " + innerTable, "truncate " + innerTable, "insert " + innerTable}
	if got := f.tablesSeen(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}

	f.insert = func(n int, w http.ResponseWriter, r *http.Request) { dropReply(w, r) }
	l.cfg.FetchRetries = 0
	err := l.load(context.Background(), "d1", "mv", openRows)
	if err == nil || !strings.Contains(err.Error(), "load d1.mv ") {
		t.Errorf("want an error that names the view, got %v", err)
	}
}

// What --resume does to a view whose load was cut off.
func TestEmptyTable_DetachedViewGoesToItsHiddenTable(t *testing.T) {
	f := innerServer()
	d, cfg := &Dumper{}, f.cfg(t)
	if _, err := d.BeforeLoad(context.Background(), cfg, mvRefs); err != nil {
		t.Fatal(err)
	}
	f.rows = "7"
	if err := d.EmptyTable(context.Background(), cfg, "d1", "mv"); err != nil {
		t.Fatal(err)
	}
	want := []string{"count " + innerTable, "truncate " + innerTable}
	if got := f.tablesSeen(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
}

func TestLoad_ViewWithTargetIsLoadedAsBefore(t *testing.T) {
	f := innerServer()
	f.views = viewRows
	d, cfg := &Dumper{}, f.cfg(t)
	if _, err := d.BeforeLoad(context.Background(), cfg, []dumper.TableRef{{Database: "d1", Table: "hourly"}}); err != nil {
		t.Fatal(err)
	}
	if err := d.RestoreNative(context.Background(), cfg, "d1", "hourly", openRows); err != nil {
		t.Fatal(err)
	}
	if want := []string{"count `d1`.`hourly`", "insert `d1`.`hourly`"}; !reflect.DeepEqual(f.tablesSeen(), want) {
		t.Errorf("got %v, want %v", f.tablesSeen(), want)
	}
	if want := []string{"views", "detach table `d1`.`mv_hourly`", "count", "deps", "insert"}; !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
}

func TestPutBack_AttachesWhatAKilledRunLeftOff(t *testing.T) {
	f := innerServer()
	d, cfg := &Dumper{}, f.cfg(t)
	if err := d.PutBack(context.Background(), cfg); err != nil || len(f.requests()) != 0 {
		t.Fatalf("without --resume there is nothing to do, got %v, %v", f.requests(), err)
	}
	r, err := resume.OpenRestore(filepath.Join(t.TempDir(), "state"), "v0", time.Now(), resume.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Fail()
	if err := r.SetDetached([]string{"`d1`.`mv`"}); err != nil {
		t.Fatal(err)
	}
	cfg.Loaded = r
	if err := d.PutBack(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if want := []string{"attach table `d1`.`mv`"}; !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
	f.attachFails = true
	if err := d.PutBack(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "`d1`.`mv`") {
		t.Errorf("want an error that names the view, got %v", err)
	}
}

func TestRefreshOf(t *testing.T) {
	const cols = " (`h` UInt32 COMMENT 'refresh every (append) day') ENGINE = MergeTree ORDER BY h AS SELECT h FROM d1.src"
	for create, want := range map[string]refreshKind{
		innerDDL:                                refreshNone,
		"CREATE MATERIALIZED VIEW d1.mv" + cols: refreshNone,
		"CREATE MATERIALIZED VIEW d1.mv REFRESH EVERY 1 HOUR" + cols:                                                         refreshReplaces,
		"CREATE MATERIALIZED VIEW d1.append REFRESH AFTER 1 DAY RANDOMIZE FOR 10 MINUTE" + cols:                              refreshReplaces,
		"CREATE MATERIALIZED VIEW d1.`REFRESH EVERY 1 HOUR APPEND`" + cols:                                                   refreshNone,
		"CREATE MATERIALIZED VIEW d1.`m (v` REFRESH EVERY 1 HOUR APPEND" + cols:                                              refreshAppends,
		"CREATE MATERIALIZED VIEW d1.mv REFRESH AFTER 1 HOUR DEPENDS ON d1.`a(b` SETTINGS refresh_retries = 3 APPEND" + cols: refreshAppends,
	} {
		if got := refreshOf(create); got != want {
			t.Errorf("%s: got %d, want %d", create, got, want)
		}
	}
}

func TestBeforeLoad_RefreshableViews(t *testing.T) {
	appends := strings.Replace(innerDDL, "d1.mv ", "d1.mv REFRESH EVERY 1 HOUR APPEND ", 1)
	server := func(create string) *fakeServer {
		f := innerServer()
		f.views, f.own = viewRow("mv", create), ownRow(innerUUID, create)
		return f
	}

	f := server(appends)
	_, err := (&Dumper{}).BeforeLoad(context.Background(), f.cfg(t), mvRefs)
	if err == nil || exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), "--exclude-table=mv") {
		t.Fatalf("want a refusal that says how to go on, got %v", err)
	}
	if got := strings.Join(f.requests(), " "); strings.Contains(got, "detach") || strings.Contains(got, "insert") {
		t.Errorf("something was changed before the refusal: %s", got)
	}

	// Left out of the run, as the refusal says to: off for the load, and
	// not refused.
	f = server(appends)
	cfg := f.cfg(t)
	if cfg.Tables, err = tablefilter.New(nil, []string{"mv"}); err != nil {
		t.Fatal(err)
	}
	if after, err := (&Dumper{}).BeforeLoad(context.Background(), cfg, mvRefs); err != nil || after == nil {
		t.Errorf("with --exclude-table=mv: %v (after nil: %v)", err, after == nil)
	}

	f = server(strings.Replace(appends, " APPEND", "", 1))
	if after, err := (&Dumper{}).BeforeLoad(context.Background(), f.cfg(t), mvRefs); err != nil || after == nil {
		t.Errorf("a view that replaces its rows: %v (after nil: %v)", err, after == nil)
	}
}
