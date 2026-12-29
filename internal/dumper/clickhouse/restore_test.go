package clickhouse

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
)

// Bug 0010: a native load that ends in a network error is repeated only
// when the table can first be put back as it was.

// fakeServer answers the statements a load sends and records them.
type fakeServer struct {
	mu   sync.Mutex
	seen []string // one word per request: count, deps, insert, processes, truncate, detach, attach, views

	rows          string                                              // answer to the row count
	deps          string                                              // answer to the dependent-view lookup
	views         string                                              // answer to the view listing (JSONEachRow)
	insert        func(n int, w http.ResponseWriter, r *http.Request) // n is 1 for the first insert
	truncateFails bool
	attachFails   bool
	gone          map[string]bool                                                // the tables that are detached, as SQL names
	noCreate      bool                                                           // the login may not attach
	inUse         int                                                            // how many times an ATTACH says that a query still uses the view
	detach        func(name string, w http.ResponseWriter, r *http.Request) bool // true: it has answered
	stillRunning  int                                                            // how many times the processes check says the insert is running

	own   string // answer to the lookup of a view with a table of its own (JSONEachRow)
	noOwn bool   // the server shows no such table
	// status is the state of the views that have a schedule, by SQL name.
	status     map[string]string
	noViews    bool     // the login lacks SYSTEM VIEWS
	checkGrant bool     // the server knows CHECK GRANT
	replicated string   // a database with that engine
	detached   string   // answer to system.detached_tables (JSONEachRow)
	noTable    bool     // the server shows no table that a view writes to
	tables     []string // the table of each count, insert and truncate, as SQL names

	columns string // answer to the lookup of a table's columns (JSONEachRow)

	inserts int
}

func (f *fakeServer) handler(w http.ResponseWriter, r *http.Request) {
	if q := r.URL.Query().Get("query"); strings.HasPrefix(q, "INSERT INTO") {
		f.mu.Lock()
		f.seen = append(f.seen, "insert")
		f.tables = append(f.tables, "insert "+strings.Fields(q)[2])
		f.inserts++
		n := f.inserts
		f.mu.Unlock()
		if r.URL.Query().Get("query_id") == "" {
			http.Error(w, "insert sent without a query_id", 400)
			return
		}
		f.insert(n, w, r)
		return
	}

	body, _ := io.ReadAll(r.Body)
	stmt := string(body)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.Contains(stmt, " FROM system.processes"):
		f.seen = append(f.seen, "processes")
		found, none := "1\n", "0\n"
		if strings.HasPrefix(stmt, "SELECT query_id") {
			found, none = "q1\n", ""
		}
		if f.stillRunning > 0 {
			f.stillRunning--
			none = found
		}
		_, _ = io.WriteString(w, none)
	case strings.HasPrefix(stmt, "SELECT name, default_kind FROM system.columns"):
		_, _ = io.WriteString(w, f.columns)
	case strings.HasPrefix(stmt, "SELECT count() FROM system.tables"):
		f.seen = append(f.seen, "exists "+stmt[strings.Index(stmt, "name = "):])
		n := "1\n"
		if f.noOwn {
			n = "0\n"
		}
		_, _ = io.WriteString(w, n)
	case strings.Contains(stmt, "engine LIKE '%View'"):
		f.seen = append(f.seen, "views")
		_, _ = io.WriteString(w, f.views+f.targets())
	case strings.Contains(stmt, "FROM system.databases"):
		if f.replicated != "" {
			fmt.Fprintf(w, "{\"name\":%q}\n", f.replicated)
		}
	case strings.Contains(stmt, "FROM system.detached_tables"):
		_, _ = io.WriteString(w, f.detached)
	case strings.Contains(stmt, "FROM system.view_refreshes WHERE status"):
		for _, name := range slices.Sorted(maps.Keys(f.status)) {
			if db, view, _ := strings.Cut(strings.ReplaceAll(name, "`", ""), "."); f.status[name] == disabled && strings.Contains(stmt, "database = '"+db+"'") {
				fmt.Fprintf(w, "{\"name\":%q}\n", view)
			}
		}
	case strings.Contains(stmt, "FROM system.view_refreshes"):
		m := regexp.MustCompile("database = '(.*)' AND view = '(.*)' ").FindStringSubmatch(stmt)
		if s := f.status[tableName(m[1], m[2])]; strings.HasPrefix(s, "Running, ") { // until the next look
			_, _ = io.WriteString(w, "Running\n")
			f.status[tableName(m[1], m[2])] = disabled
		} else {
			_, _ = io.WriteString(w, s+"\n")
		}
	case strings.HasPrefix(stmt, "CHECK GRANT"):
		switch {
		case !f.checkGrant:
			http.Error(w, "Code: 62. DB::Exception: Syntax error", 400)
		case f.noViews:
			_, _ = io.WriteString(w, "0\n")
		default:
			_, _ = io.WriteString(w, "1\n")
		}
	case strings.HasPrefix(stmt, "SYSTEM STOP "), strings.HasPrefix(stmt, "SYSTEM START "):
		f.seen = append(f.seen, strings.ToLower(stmt))
		name := stmt[strings.Index(stmt, "VIEW ")+5:]
		switch {
		case f.noViews:
			w.WriteHeader(403)
			_, _ = io.WriteString(w, "Code: 497. DB::Exception: u: Not enough privileges. (ACCESS_DENIED)")
		case strings.HasPrefix(stmt, "SYSTEM STOP "):
			f.status[name] = "Running, is told to stop"
		default:
			f.status[name] = "Scheduled"
		}
	case strings.Contains(stmt, "toString(uuid)"):
		f.seen = append(f.seen, "own")
		_, _ = io.WriteString(w, f.own)
	case strings.HasPrefix(stmt, "SELECT count() FROM"):
		f.seen = append(f.seen, "count")
		f.tables = append(f.tables, "count "+strings.Fields(stmt)[3])
		_, _ = io.WriteString(w, f.rows+"\n")
	case strings.Contains(stmt, "dependencies_table"):
		f.seen = append(f.seen, "deps")
		if f.deps != "" {
			_, _ = io.WriteString(w, f.deps+"\n")
		}
	case strings.HasPrefix(stmt, "TRUNCATE TABLE"):
		f.seen = append(f.seen, "truncate")
		f.tables = append(f.tables, "truncate "+strings.Fields(stmt)[2])
		if f.truncateFails {
			w.WriteHeader(403)
			_, _ = io.WriteString(w, "Code: 497. DB::Exception: Not enough privileges. (ACCESS_DENIED)")
		}
	case strings.HasPrefix(stmt, "DETACH TABLE"):
		f.seen = append(f.seen, strings.ToLower(stmt))
		name := strings.TrimPrefix(stmt, "DETACH TABLE ")
		if f.detach != nil && f.detach(name, w, r) {
			return
		}
		f.off(name)
	case strings.HasPrefix(stmt, "EXISTS TABLE"):
		n := "1\n"
		if f.gone[strings.TrimSuffix(strings.TrimPrefix(stmt, "EXISTS TABLE "), " FORMAT TabSeparated")] {
			n = "0\n"
		}
		_, _ = io.WriteString(w, n)
	case strings.HasPrefix(stmt, "ATTACH TABLE"):
		f.seen = append(f.seen, strings.ToLower(stmt))
		if f.attachFails {
			w.WriteHeader(500)
			_, _ = io.WriteString(w, "Code: 1. DB::Exception: cannot attach")
			return
		}
		name := strings.TrimPrefix(stmt, "ATTACH TABLE ")
		switch {
		case f.noCreate:
			w.WriteHeader(403)
			_, _ = io.WriteString(w, "Code: 497. DB::Exception: u: Not enough privileges. To execute this query, it's necessary to have the grant CREATE TABLE ON "+name+". (ACCESS_DENIED)")
		case !f.gone[name]:
			w.WriteHeader(500)
			_, _ = io.WriteString(w, "Code: 57. DB::Exception: Table "+name+" already exists. (TABLE_ALREADY_EXISTS)")
		case f.inUse > 0:
			f.inUse--
			w.WriteHeader(500)
			_, _ = io.WriteString(w, "Code: 57. DB::Exception: Cannot attach table, because it was detached but still used by some query. Retry later. (TABLE_ALREADY_EXISTS)")
		default:
			delete(f.gone, name)
		}
	default:
		http.Error(w, "unexpected statement: "+stmt, 400)
	}
}

// targets are rows for the tables that the views write to and that are not
// in f.views.
func (f *fakeServer) targets() (rows string) {
	if f.noTable {
		return ""
	}
	for dec := json.NewDecoder(strings.NewReader(f.views)); dec.More(); {
		var v struct{ Statement string }
		if dec.Decode(&v) != nil {
			return ""
		}
		if st, ok := readView(v.Statement); ok && st.target.Table != "" && !strings.Contains(f.views, fmt.Sprintf(`"name":%q`, st.target.Table)) {
			rows += fmt.Sprintf("{\"database\":%q,\"name\":%q,\"engine\":\"MergeTree\"}\n", st.target.Database, st.target.Table)
		}
	}
	return rows
}

// off takes a table off the fake server.
func (f *fakeServer) off(name string) {
	if f.gone == nil {
		f.gone = map[string]bool{}
	}
	f.gone[name] = true
}

// stillOff is the tables that are detached.
func (f *fakeServer) stillOff() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.gone))
}

// requests returns what the server has seen so far. The handler runs on
// the server's goroutines, so a test must not read seen directly.
func (f *fakeServer) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seen...)
}

// dropReply reads the whole INSERT body, as a server that stored every
// row would, then closes the connection without answering.
func dropReply(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	conn, _, _ := w.(http.Hijacker).Hijack()
	_ = conn.Close()
}

func (f *fakeServer) loader(t *testing.T, retries int) *nativeLoader {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	cfg := serverCfg(t, srv, config.TLS{Mode: config.TLSDisable})
	cfg.FetchRetries = retries
	l, err := newNativeLoader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	l.sleep = func(time.Duration) {}
	return l
}

func openRows() (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("row"), 1000))), nil
}

func TestLoad_ReplyDroppedOnEmptyTable_EmptiedThenRetried(t *testing.T) {
	f := &fakeServer{rows: "0", stillRunning: 2, insert: func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 1 {
			dropReply(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
	}}
	if err := f.loader(t, 5).load(context.Background(), "shop", "orders", openRows); err != nil {
		t.Fatalf("load: %v", err)
	}
	want := []string{"count", "deps", "insert", "processes", "processes", "processes", "truncate", "insert"}
	if !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
}

func TestLoad_ReplyDroppedOnNonEmptyTable_NotRetried(t *testing.T) {
	f := &fakeServer{rows: "42", insert: func(n int, w http.ResponseWriter, r *http.Request) { dropReply(w, r) }}
	err := f.loader(t, 5).load(context.Background(), "shop", "orders", openRows)
	if err == nil || !strings.Contains(err.Error(), "shop.orders") || !strings.Contains(err.Error(), "held rows before the load") {
		t.Fatalf("want an error naming the table and the reason, got %v", err)
	}
	if want := []string{"count", "deps", "insert"}; !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
}

func TestLoad_ReplyDroppedWithDependentView_NotRetried(t *testing.T) {
	f := &fakeServer{rows: "0", deps: "shop.mv_hourly", insert: func(n int, w http.ResponseWriter, r *http.Request) { dropReply(w, r) }}
	err := f.loader(t, 5).load(context.Background(), "shop", "orders", openRows)
	if err == nil || !strings.Contains(err.Error(), "shop.mv_hourly") {
		t.Fatalf("want an error naming the view, got %v", err)
	}
	if want := []string{"count", "deps", "insert"}; !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
}

func TestLoad_ServerErrorOnInsert_NotRetried(t *testing.T) {
	f := &fakeServer{rows: "0", insert: func(n int, w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = io.WriteString(w, "Code: 27. DB::Exception: Cannot parse input: unexpected EOF. (CANNOT_PARSE_INPUT_ASSERTION_FAILED)")
	}}
	err := f.loader(t, 5).load(context.Background(), "shop", "orders", openRows)
	if err == nil || !strings.Contains(err.Error(), "CANNOT_PARSE_INPUT") {
		t.Fatalf("want the server's message, got %v", err)
	}
	if want := []string{"count", "deps", "insert"}; !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
}

func TestLoad_TruncateRefused_NoSecondInsert(t *testing.T) {
	f := &fakeServer{rows: "0", truncateFails: true, insert: func(n int, w http.ResponseWriter, r *http.Request) { dropReply(w, r) }}
	err := f.loader(t, 5).load(context.Background(), "shop", "orders", openRows)
	if err == nil || !strings.Contains(err.Error(), "ACCESS_DENIED") || !strings.Contains(err.Error(), "could not be emptied") {
		t.Fatalf("want the truncate error, got %v", err)
	}
	if want := []string{"count", "deps", "insert", "processes", "truncate"}; !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
}

func TestLoad_EveryAttemptFails_SaysTheTableMayBePartial(t *testing.T) {
	f := &fakeServer{rows: "0", insert: func(n int, w http.ResponseWriter, r *http.Request) { dropReply(w, r) }}
	err := f.loader(t, 1).load(context.Background(), "shop", "orders", openRows)
	if err == nil || !strings.Contains(err.Error(), "attempt 2/2") || !strings.Contains(err.Error(), "may now hold part of this load") {
		t.Fatalf("got %v", err)
	}
	if want := []string{"count", "deps", "insert", "processes", "truncate", "insert"}; !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
}

// Bug 0013: which views are detached while an archive is loaded.

func TestNewViewInfo(t *testing.T) {
	cases := []struct {
		create string
		want   viewInfo
	}{
		{"CREATE MATERIALIZED VIEW d1.mv TO d1.hourly (`h` DateTime) AS SELECT h FROM d1.src",
			viewInfo{"d1", "mv", "d1", "hourly", "", refreshNone}},
		{"CREATE MATERIALIZED VIEW d1.mv TO `other db`.`t.x` AS SELECT 1 FROM d1.src",
			viewInfo{"d1", "mv", "other db", "t.x", "", refreshNone}},
		{"CREATE MATERIALIZED VIEW d1.mv TO hourly AS SELECT 1 FROM d1.src",
			viewInfo{"d1", "mv", "d1", "hourly", "", refreshNone}},
		{"CREATE MATERIALIZED VIEW d1.mv (`h` DateTime) ENGINE = SummingMergeTree ORDER BY h AS SELECT h FROM d1.src WHERE toDate(h) > '2026-01-01'",
			viewInfo{"d1", "mv", "d1", "mv", "", refreshNone}},
	}
	for _, c := range cases {
		if got := newViewInfo("d1", "mv", c.create); got != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", c.create, got, c.want)
		}
	}
}

func TestViewsToDetach(t *testing.T) {
	ref := func(db, t string) dumper.TableRef { return dumper.TableRef{Database: db, Table: t} }
	toHourly := viewInfo{"d1", "mv_hourly", "d1", "hourly", "", refreshNone} // src -> hourly
	toDaily := viewInfo{"d1", "mv_daily", "d1", "daily", "", refreshNone}    // hourly -> daily: a chain
	inner := viewInfo{"d1", "mv_inner", "d1", "mv_inner", "", refreshNone}   // no TO table: its own target
	elsewhere := viewInfo{"ops", "mv_copy", "d1", "hourly", "", refreshNone} // in another database, same target
	unrelated := viewInfo{"d2", "mv", "d2", "t", "", refreshNone}
	all := []viewInfo{toDaily, unrelated, inner, toHourly, elsewhere}

	cases := []struct {
		name    string
		archive []dumper.TableRef
		want    []viewInfo
	}{
		{"target's data is in the archive", []dumper.TableRef{ref("d1", "src"), ref("d1", "hourly")}, []viewInfo{toHourly, elsewhere}},
		{"target's data is not in the archive: the view must fire", []dumper.TableRef{ref("d1", "src")}, nil},
		{"view with no TO table, its own data in the archive", []dumper.TableRef{ref("d1", "src"), ref("d1", "mv_inner")}, []viewInfo{inner}},
		{"a chain of two views", []dumper.TableRef{ref("d1", "src"), ref("d1", "hourly"), ref("d1", "daily")}, []viewInfo{toDaily, toHourly, elsewhere}},
		{"same table name in another database", []dumper.TableRef{ref("d9", "hourly")}, nil},
	}
	for _, c := range cases {
		got, err := viewsToDetach(onServer(all...), newNativeLoad(&config.Config{}, c.archive))
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %+v, %v\nwant %+v", c.name, got, err, c.want)
		}
	}
}

const viewRows = `{"database":"d1","name":"mv_hourly","engine":"MaterializedView","statement":"CREATE MATERIALIZED VIEW d1.mv_hourly TO d1.hourly AS SELECT 1 FROM d1.src"}
{"database":"d1","name":"mv_other","engine":"MaterializedView","statement":"CREATE MATERIALIZED VIEW d1.mv_other TO d1.other AS SELECT 1 FROM d1.src"}
`

func TestDetachViews_DetachesThenAttaches(t *testing.T) {
	f := &fakeServer{views: viewRows}
	l := f.loader(t, 0)
	after, err := l.detachViews(context.Background(), []dumper.TableRef{{Database: "d1", Table: "src"}, {Database: "d1", Table: "hourly"}})
	if err != nil || after == nil {
		t.Fatalf("detachViews: %v (after nil: %v)", err, after == nil)
	}
	if err := after(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"views", "attach table `d1`.`mv_hourly`", "detach table `d1`.`mv_hourly`", "attach table `d1`.`mv_hourly`"}
	if !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
}

func TestDetachViews_NothingToDetach(t *testing.T) {
	f := &fakeServer{views: viewRows}
	after, err := f.loader(t, 0).detachViews(context.Background(), []dumper.TableRef{{Database: "d1", Table: "src"}})
	if err != nil || after != nil {
		t.Fatalf("want no error and nothing to undo, got %v (after nil: %v)", err, after == nil)
	}
}

func TestDetachViews_FailedAttachNamesTheViewAndTheCommand(t *testing.T) {
	f := &fakeServer{views: viewRows, attachFails: true}
	after, err := f.loader(t, 0).detachViews(context.Background(), []dumper.TableRef{{Database: "d1", Table: "hourly"}})
	if err != nil {
		t.Fatal(err)
	}
	err = after(context.Background())
	if err == nil || !strings.Contains(err.Error(), "ATTACH TABLE `d1`.`mv_hourly`;") || !strings.Contains(err.Error(), "still off") {
		t.Fatalf("want an error with the command to run, got %v", err)
	}
}

// --rebuild-mv-data: every table left out is named, with the view that
// will rebuild it.
func TestRebuiltByViews(t *testing.T) {
	entities := []*entity{
		{Database: "d1", Name: "src", Engine: "MergeTree"},
		{Database: "d1", Name: "hourly", Engine: "SummingMergeTree"},
		{Database: "d1", Name: "mv_hourly", Engine: "MaterializedView", MVTarget: "hourly"},
		{Database: "d1", Name: "mv_b", Engine: "MaterializedView", MVTarget: "hourly"},
		{Database: "d1", Name: "mv_inner", Engine: "MaterializedView"},
		{Database: "d1", Name: "v", Engine: "View"},
	}
	got := rebuiltByViews(entities)
	want := []string{
		"d1.hourly: data not dumped (--rebuild-mv-data: filled on restore by materialized view mv_b, mv_hourly)",
		"d1.mv_inner: data not dumped (--rebuild-mv-data: the materialized view rebuilds it on restore)",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	var out bytes.Buffer
	warnRebuiltByViews(&out, entities, true)
	if out.Len() != 0 {
		t.Errorf("nothing is left out of a default dump, but got: %s", out.String())
	}
}
