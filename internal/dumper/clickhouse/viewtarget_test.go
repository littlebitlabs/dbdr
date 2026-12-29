package clickhouse

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/resume"
)

// Bug 0023: what a dump and a restore do with the target of a view.

const (
	hourView  = "CREATE MATERIALIZED VIEW w.mv (`h` DateTime, `v` Int64) ENGINE = SummingMergeTree ORDER BY h COMMENT 'rounded to hour' AS SELECT toStartOfHour(ts) AS h, sum(v) AS v FROM w.src GROUP BY h"
	elsewhere = "CREATE MATERIALIZED VIEW w.out TO fo.tgt (`h` DateTime, `v` Int64) AS SELECT ts AS h, v FROM w.src"
)

// entitiesOf makes the entities of database w as introspect does: tables,
// and views from "name: statement".
func entitiesOf(tables []string, views map[string]string) []*entity {
	var all []*entity
	for _, t := range tables {
		all = append(all, &entity{Database: "w", Name: t, Engine: "MergeTree"})
	}
	for name, create := range views {
		e := &entity{Database: "w", Name: name, Engine: "MaterializedView", CreateQuery: create}
		e.readTarget()
		all = append(all, e)
	}
	addStatementDependencies(all)
	return all
}

func byName(entities []*entity, name string) *entity {
	for _, e := range entities {
		if e.Name == name {
			return e
		}
	}
	return nil
}

// A view with the comment "rounded to hour", beside a table called hour.
func TestDump_CommentIsNotATarget(t *testing.T) {
	all := entitiesOf([]string{"src", "hour"}, map[string]string{"mv": hourView})
	mv := byName(all, "mv")
	if mv.MVTarget != "" || !mv.hasData() {
		t.Errorf("MVTarget %q, hasData %v; want a view with rows of its own", mv.MVTarget, mv.hasData())
	}
	want := []string{"w.mv: data not dumped (--rebuild-mv-data: the materialized view rebuilds it on restore)"}
	if got := rebuiltByViews(all); !reflect.DeepEqual(got, want) {
		t.Errorf("--rebuild-mv-data: got %q, want %q", got, want)
	}
	cfg := filterCfg(t, nil, []string{"hour"})
	cfg.Database = "w"
	if _, err := applyTableFilter(all, cfg, true); err != nil {
		t.Errorf("--exclude-table=hour: %v", err)
	}
}

func TestDump_TargetComesBeforeItsView(t *testing.T) {
	all := entitiesOf([]string{"src", "tgt"}, map[string]string{
		"a copy to disk": "CREATE MATERIALIZED VIEW w.`a copy to disk` TO w.tgt (`h` DateTime) AS SELECT ts AS h FROM w.src"})
	ordered, cyclic := topoSort(all)
	if got := names(ordered); len(cyclic) > 0 || got[len(got)-1] != "a copy to disk" {
		t.Errorf("order %v, want the view last", got)
	}
}

func TestDump_TargetInAnotherDatabase(t *testing.T) {
	all := entitiesOf([]string{"src"}, map[string]string{"out": elsewhere})
	if byName(all, "out").hasData() {
		t.Error("the rows of fo.tgt are dumped with database w")
	}
	const line = "w.out: writes to fo.tgt; its rows are not in this dump, dump database fo as well"
	rep := &report.Run{}
	var out bytes.Buffer
	leaveElsewhere(&out, all, &config.Config{Database: "w", Databases: []string{"w"}, Report: rep})
	if got := rep.Databases[0].LeftOut; !reflect.DeepEqual(got, []string{line}) || !strings.Contains(out.String(), line) {
		t.Errorf("left out %q, terminal %q", got, out.String())
	}
	// Both databases in one dump: nothing is left out.
	rep = &report.Run{}
	leaveElsewhere(&out, all, &config.Config{Databases: []string{"w", "fo"}, Report: rep})
	if len(rep.Databases) != 0 {
		t.Errorf("left out %v", rep.Databases)
	}
}

func TestDump_UnreadableViewStops(t *testing.T) {
	all := entitiesOf([]string{"src"}, map[string]string{"mv": ""})
	for _, writesSchema := range []bool{true, false} {
		_, err := applyTableFilter(all, &config.Config{Database: "w"}, writesSchema)
		if exitcode.Of(err) != exitcode.Refused {
			t.Fatalf("got %v, want a refusal", err)
		}
		for _, want := range []string{"w.mv", "SHOW COLUMNS", "--exclude-table"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q does not mention %s", err, want)
			}
		}
		cfg := filterCfg(t, nil, []string{"mv"})
		cfg.Database = "w"
		if kept, err := applyTableFilter(all, cfg, writesSchema); err != nil || !reflect.DeepEqual(names(kept), []string{"src"}) {
			t.Errorf("--exclude-table=mv: %v, %v", names(kept), err)
		}
	}
}

func TestNativeVersion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		views  map[string]string
		mvData bool
		want   int
	}{
		{"no view", nil, true, formatver.Current},
		{"a table of its own", map[string]string{"mv": hourView}, true, formatver.OwnTableViews},
		{"--rebuild-mv-data", map[string]string{"mv": hourView}, false, formatver.Current},
		{"TO", map[string]string{"mv": "CREATE MATERIALIZED VIEW w.mv TO w.src AS SELECT 1", "out": elsewhere}, true, formatver.Current},
	} {
		if got := nativeVersion(entitiesOf([]string{"src"}, tc.views), tc.mvData); got != tc.want {
			t.Errorf("%s: version %d, want %d", tc.name, got, tc.want)
		}
	}
}

func captureStderr(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = old }()
	f()
	_ = w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

func ref(db, table string) dumper.TableRef { return dumper.TableRef{Database: db, Table: table} }

// loadOf is a load of g.src and what else is given.
func loadOf(t *testing.T, exclude []string, more ...string) nativeLoad {
	refs := []dumper.TableRef{ref("g", "src")}
	for _, m := range more {
		refs = append(refs, ref("g", m))
	}
	return newNativeLoad(filterCfg(t, nil, exclude), refs)
}

// onServer is a server with these views, each of which reads g.src unless
// its database is "off".
func onServer(views ...viewInfo) serverViews {
	on := serverViews{views: views, readers: map[dumper.TableRef][]dumper.TableRef{}, tables: map[dumper.TableRef]tableEngine{}}
	for _, v := range views {
		on.tables[v.target()] = tableEngine{"MergeTree", ""}
		if v.Database != "off" {
			on.readers[ref("g", "src")] = append(on.readers[ref("g", "src")], v.ref())
		}
	}
	return on
}

func off(t *testing.T, on serverViews, load nativeLoad) []string {
	t.Helper()
	got, err := viewsToDetach(on, load)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, v := range got {
		out = append(out, v.Database+"."+v.Name)
	}
	return out
}

func TestViewsToDetach_MisreadBefore(t *testing.T) {
	on := onServer(
		newViewInfo("g", "bt", "CREATE MATERIALIZED VIEW g.bt TO g.`a\\`b` (`h` DateTime) AS SELECT ts AS h FROM g.src"),
		newViewInfo("g", "copy to disk", "CREATE MATERIALIZED VIEW g.`copy to disk` TO g.tgt (`h` DateTime) AS SELECT ts AS h FROM g.src"),
		newViewInfo("g", "mv", strings.ReplaceAll(hourView, "w.", "g.")),
	)
	if got, want := off(t, on, loadOf(t, nil, "a`b", "tgt", "hour")), []string{"g.bt", "g.copy to disk"}; !reflect.DeepEqual(got, want) {
		t.Errorf("off: %v, want %v (the view beside the table hour stays on)", got, want)
	}
}

func TestViewsToDetach_TargetInAnotherDatabase(t *testing.T) {
	out := viewInfo{"g", "mv", "fo", "tgt", "", refreshNone}
	own := viewInfo{"ops", "copy", "ops", "copy", "", refreshNone}
	unrelated := viewInfo{"off", "mv", "fo", "tgt", "", refreshNone}
	stays := viewInfo{"g", "fires", "g", "not_dumped", "", refreshNone}
	on := onServer(out, own, unrelated, stays)
	if got, want := off(t, on, loadOf(t, nil)), []string{"g.mv", "ops.copy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("off: %v, want %v", got, want)
	}
	// Also behind a view that stays on.
	on.readers[ref("g", "not_dumped")] = []dumper.TableRef{ref("off", "mv")}
	if got, want := off(t, on, loadOf(t, nil)), []string{"g.mv", "off.mv", "ops.copy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("off, with a chain: %v, want %v", got, want)
	}
	// Its source is not loaded.
	if got := off(t, on, loadOf(t, []string{"src"}, "other")); got != nil {
		t.Errorf("off, without the source: %v, want none", got)
	}
	load := loadOf(t, nil)
	load.viewsFire = true
	if got, want := off(t, on, load), []string{"g.mv", "off.mv", "ops.copy"}; !reflect.DeepEqual(got, want) {
		t.Errorf("off, after --rebuild-mv-data: %v, want %v", got, want)
	}
}

func TestViewsToDetach_RowsOfAnotherDatabaseAreRefused(t *testing.T) {
	on := onServer(viewInfo{"g", "mv", "fo", "tgt", "", refreshNone})
	_, err := viewsToDetach(on, loadOf(t, nil, "mv"))
	if exitcode.Of(err) != exitcode.Refused {
		t.Fatalf("got %v, want a refusal", err)
	}
	for _, want := range []string{"g.mv", "fo.tgt", "--exclude-table=mv", "INSERT INTO `fo`.`tgt` FORMAT Native"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not mention %s", err, want)
		}
	}
	if got, want := off(t, on, loadOf(t, []string{"mv"}, "mv")), []string{"g.mv"}; !reflect.DeepEqual(got, want) {
		t.Errorf("--exclude-table=mv: off %v, want %v", got, want)
	}
}

func TestViewsToDetach_Unreadable(t *testing.T) {
	hidden := onServer()
	hidden.readers[ref("g", "src")] = []dumper.TableRef{ref("ops", "mv")}
	for name, on := range map[string]serverViews{
		"in the database that is restored": onServer(newViewInfo("g", "mv", "")),
		"reads a table that is loaded":     onServer(newViewInfo("ops", "mv", "")),
		"not shown to the login":           hidden,
	} {
		_, err := viewsToDetach(on, loadOf(t, nil))
		if exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), ".mv") || !strings.Contains(err.Error(), "--exclude-table") {
			t.Errorf("%s: got %v, want a refusal", name, err)
		}
		if got := off(t, on, loadOf(t, []string{"mv"})); len(got) != 1 {
			t.Errorf("%s, --exclude-table=mv: off %v, want the view", name, got)
		}
	}
	if got := off(t, onServer(newViewInfo("off", "mv", "")), loadOf(t, nil)); got != nil {
		t.Errorf("a view that has nothing to do with the load: off %v", got)
	}
}

// The refusals come before the first DETACH, and CheckLoad gives them
// from the schema file alone.
func TestCheckLoad(t *testing.T) {
	refs := []dumper.TableRef{ref("w", "src"), ref("w", "out")}
	f := innerServer()
	f.views = ""
	d, cfg := &Dumper{}, f.cfg(t)
	if _, err := d.CheckLoad(context.Background(), cfg, nil, refs, nil); err != nil {
		t.Errorf("no such view anywhere: %v", err)
	}
	_, err := d.CheckLoad(context.Background(), cfg, []string{"CREATE DATABASE w", elsewhere}, refs, func(dumper.TableRef) bool { return false })
	if exitcode.Of(err) != exitcode.Refused {
		t.Errorf("the view is in the schema file: got %v, want a refusal", err)
	}
	f.views = viewRow("mv", "")
	if _, err := d.CheckLoad(context.Background(), cfg, nil, mvRefs, nil); exitcode.Of(err) != exitcode.Refused {
		t.Errorf("a view that cannot be read: got %v, want a refusal", err)
	}
	if _, err := d.BeforeLoad(context.Background(), cfg, mvRefs); exitcode.Of(err) != exitcode.Refused {
		t.Errorf("BeforeLoad: got %v, want a refusal", err)
	}
	for _, r := range f.requests() {
		if r != "views" {
			t.Errorf("the server was asked for %q", r)
		}
	}
}

// A view with a table of its own that an older dump left out: a line, and
// the view stays on.
func TestBeforeLoad_SaysWhatAnOldDumpLacks(t *testing.T) {
	f := innerServer()
	d, cfg := &Dumper{}, f.cfg(t)
	stderr := captureStderr(t, func() {
		if after, err := d.BeforeLoad(context.Background(), cfg, []dumper.TableRef{ref("d1", "src")}); err != nil || after != nil {
			t.Errorf("BeforeLoad: %v (after nil: %v)", err, after == nil)
		}
	})
	if want := "d1.mv: its rows are not in the dump; it holds what its source gives"; !strings.Contains(stderr, want) {
		t.Errorf("got %q, want %q", stderr, want)
	}
}

func TestBeforeLoad_ReadsWhoReadsATable(t *testing.T) {
	f := innerServer()
	f.views = `{"database":"d1","name":"src","engine":"MergeTree","statement":"","dependencies_database":["d1","d1"],"dependencies_table":["out","window"]}
{"database":"d1","name":"window","engine":"WindowView","statement":"","dependencies_database":[],"dependencies_table":[]}
` + viewRow("out", "CREATE MATERIALIZED VIEW d1.out TO fo.tgt (`h` DateTime) AS SELECT ts AS h FROM d1.src")
	d, cfg := &Dumper{}, f.cfg(t)
	stderr := captureStderr(t, func() {
		after, err := d.BeforeLoad(context.Background(), cfg, []dumper.TableRef{ref("d1", "src")})
		if err != nil || after == nil {
			t.Fatalf("BeforeLoad: %v (after nil: %v)", err, after == nil)
		}
		if err := after(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if want := []string{"views", "attach table `d1`.`out`", "detach table `d1`.`out`", "attach table `d1`.`out`"}; !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
	if !strings.Contains(stderr, "detached materialized view d1.out for the load: it writes to database fo") {
		t.Errorf("got %q", stderr)
	}
}

// A statement that the server hides needs a grant; one with a clause that
// dbdr does not know needs a newer dbdr.
func TestUnreadable_TheMessageSaysWhy(t *testing.T) {
	const newer = "CREATE MATERIALIZED VIEW d1.mv NEWCLAUSE x TO d1.t AS SELECT 'secret'"
	check := func(t *testing.T, err error, want, not string) {
		t.Helper()
		if exitcode.Of(err) != exitcode.Refused {
			t.Fatalf("got %v, want a refusal", err)
		}
		for _, w := range strings.Split(want, "|") {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%q does not mention %q", err, w)
			}
		}
		for _, n := range strings.Split(not, "|") {
			if strings.Contains(err.Error(), n) {
				t.Errorf("%q mentions %q", err, n)
			}
		}
	}
	for create, want := range map[string][2]string{
		"":    {"d1.mv|SHOW COLUMNS|--exclude-table", "newer dbdr"},
		newer: {"d1.mv|CREATE MATERIALIZED VIEW d1.mv NEWCLAUSE|newer dbdr|--exclude-table", "SHOW COLUMNS|secret"},
	} {
		e := &entity{Database: "d1", Name: "mv", Engine: "MaterializedView", CreateQuery: create}
		e.readTarget()
		_, err := applyTableFilter([]*entity{e}, &config.Config{Database: "d1"}, true)
		check(t, err, want[0], want[1])
	}
	for create, want := range map[string][2]string{
		"":    {"d1.mv|SHOW, DROP VIEW and CREATE TABLE|--exclude-table", "newer dbdr"},
		newer: {"d1.mv|CREATE MATERIALIZED VIEW d1.mv NEWCLAUSE|newer dbdr|--exclude-table", "secret"},
	} {
		f := innerServer()
		f.views = viewRow("mv", create)
		_, err := (&Dumper{}).BeforeLoad(context.Background(), f.cfg(t), mvRefs)
		check(t, err, want[0], want[1])
	}
}

// A view of the schema file that cannot be read is refused before the file
// is applied. One in a file made by hand may have IF NOT EXISTS.
func TestCheckLoad_UnreadableInTheSchemaFile(t *testing.T) {
	f := innerServer()
	f.views = ""
	refs := []dumper.TableRef{ref("w", "src")}
	d, cfg := &Dumper{}, f.cfg(t)
	for _, s := range []string{"CREATE MATERIALIZED VIEW w.mv NEWCLAUSE x TO w.t AS SELECT 1", "CREATE MATERIALIZED VIEW `w"} {
		if _, err := d.CheckLoad(context.Background(), cfg, []string{s}, refs, nil); exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), "CREATE MATERIALIZED VIEW") {
			t.Errorf("%s: got %v, want a refusal", s, err)
		}
	}
	for _, s := range []string{"CREATE VIEW w.v AS SELECT 1", "CREATE MATERIALIZED VIEW IF NOT EXISTS w.mv TO w.t AS SELECT 1"} {
		if _, err := d.CheckLoad(context.Background(), cfg, []string{s}, refs, nil); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
}

func TestCheckLoad_AnEmptyEntryIsNotRefused(t *testing.T) {
	f := innerServer()
	f.views = ""
	refs := []dumper.TableRef{ref("w", "out"), ref("w", "src")}
	left, err := (&Dumper{}).CheckLoad(context.Background(), f.cfg(t), []string{elsewhere}, refs,
		func(r dumper.TableRef) bool { return r == ref("w", "out") })
	if err != nil || !reflect.DeepEqual(left, []dumper.TableRef{ref("w", "out")}) {
		t.Errorf("left out %v, %v; want w.out", left, err)
	}
}

// A view that reads the hidden table of another one: the rows of the first
// are inserted there, by the load or by the first view.
func TestBeforeLoad_ReadersOfAHiddenTable(t *testing.T) {
	for name, uuid := range map[string]string{".inner_id." + innerUUID: innerUUID, ".inner.mv": nilUUID} {
		f := innerServer()
		f.own = ownRow(uuid, innerDDL)
		f.views = fmt.Sprintf("{\"database\":\"d1\",\"name\":\"mv\",\"uuid\":%q,\"engine\":\"MaterializedView\",\"statement\":%q}\n", uuid, innerDDL) +
			fmt.Sprintf("{\"database\":\"d1\",\"name\":%q,\"engine\":\"MergeTree\",\"statement\":\"\",\"dependencies_database\":[\"d1\"],\"dependencies_table\":[\"mv2\"]}\n", name) +
			viewRow("mv2", "CREATE MATERIALIZED VIEW d1.mv2 TO fo.t (`h` DateTime) AS SELECT h FROM d1.`"+name+"`")
		_, err := (&Dumper{}).BeforeLoad(context.Background(), f.cfg(t), []dumper.TableRef{ref("d1", "mv")})
		if want := []string{"`d1`.`mv2`", "`d1`.`mv`"}; err != nil || !reflect.DeepEqual(f.stillOff(), want) {
			t.Errorf("%s: off during the load: %v, %v; want %v", name, f.stillOff(), err, want)
		}
	}
}

const twoTargets = "CREATE MATERIALIZED VIEW d1.b TO d1.src AS SELECT 1 FROM d1.x"

func twoViews() *fakeServer {
	f := innerServer()
	f.views = viewRow("a", strings.ReplaceAll(twoTargets, "d1.b", "d1.a")) + viewRow("b", twoTargets)
	return f
}

// The server took the view off and its answer was lost, or dbdr was
// interrupted before it came: the view is attached again.
func TestDetach_LostReply(t *testing.T) {
	for _, how := range []string{"no answer", "a proxy's timeout", "an interrupt"} {
		f := twoViews()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.stillRunning, f.inUse = 1, 1
		f.detach = func(name string, w http.ResponseWriter, r *http.Request) bool {
			if name != "`d1`.`b`" {
				return false
			}
			f.off(name)
			switch how {
			case "an interrupt":
				cancel()
				<-r.Context().Done()
			case "a proxy's timeout":
				http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
			default:
				dropReply(w, r)
			}
			return true
		}
		cfg := f.cfg(t)
		var err error
		if cfg.Loaded, err = resume.OpenRestore(filepath.Join(t.TempDir(), "state"), "v0", time.Now(), resume.Settings{}); err != nil {
			t.Fatal(err)
		}
		if _, err := (&Dumper{}).BeforeLoad(ctx, cfg, mvRefs); err == nil {
			t.Fatal("no error")
		}
		if got := f.stillOff(); len(got) != 0 {
			t.Errorf("%s: still off: %v, requests %v", how, got, f.requests())
		}
		if got := cfg.Loaded.Detached(); len(got) != 0 {
			t.Errorf("%s: the state file still has %v", how, got)
		}
		cfg.Loaded.Fail()
	}
}

// The server says "already exists" also of a view that is off and that a
// query still uses. That one is not back.
func TestPutBack_WaitsForAViewInUse(t *testing.T) {
	f := innerServer()
	f.off("`d1`.`mv`")
	f.inUse = 1
	cfg := f.cfg(t)
	var err error
	if cfg.Loaded, err = resume.OpenRestore(filepath.Join(t.TempDir(), "state"), "v0", time.Now(), resume.Settings{}); err != nil {
		t.Fatal(err)
	}
	defer cfg.Loaded.Fail()
	if err := cfg.Loaded.SetDetached([]string{"`d1`.`mv`"}); err != nil {
		t.Fatal(err)
	}
	if err := (&Dumper{}).PutBack(context.Background(), cfg); err != nil || len(f.stillOff()) != 0 {
		t.Errorf("still off: %v, %v", f.stillOff(), err)
	}
}

// A login that may not take a view off, or not put it back, is refused and
// every view is on.
func TestDetach_WithoutTheGrant(t *testing.T) {
	f := twoViews()
	f.detach = func(name string, w http.ResponseWriter, r *http.Request) bool {
		if name == "`d1`.`b`" {
			w.WriteHeader(403)
			_, _ = io.WriteString(w, "Code: 497. DB::Exception: u: Not enough privileges. To execute this query, it's necessary to have the grant DROP VIEW ON d1.b. (ACCESS_DENIED)")
			return true
		}
		return false
	}
	_, err := (&Dumper{}).BeforeLoad(context.Background(), f.cfg(t), mvRefs)
	if exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), "DROP VIEW ON d1.b") || len(f.stillOff()) != 0 {
		t.Errorf("no DROP VIEW: got %v (exit %v), still off %v", err, exitcode.Of(err), f.stillOff())
	}

	f = twoViews()
	f.noCreate = true
	_, err = (&Dumper{}).BeforeLoad(context.Background(), f.cfg(t), mvRefs)
	if exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), "CREATE TABLE ON `d1`.`a`") || len(f.stillOff()) != 0 {
		t.Errorf("no CREATE TABLE: got %v (exit %v), still off %v", err, exitcode.Of(err), f.stillOff())
	}
}
