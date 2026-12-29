package clickhouse

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/littlebitlabs/dbdr/internal/resume"
)

// Bug 0025: views with a schedule of their own.

// EMPTY goes into every statement with REFRESH, into no other, and changes
// nothing else.
func TestInsertEmpty(t *testing.T) {
	refreshing := 0
	files, _ := filepath.Glob("testdata/views/*.jsonl")
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewScanner(f)
		lines.Buffer(nil, 1<<20)
		for lines.Scan() {
			var row struct {
				Create string `json:"create_table_query"`
			}
			if err := json.Unmarshal(lines.Bytes(), &row); err != nil {
				t.Fatal(err)
			}
			before, ok := readView(row.Create)
			got, changed := insertEmpty(row.Create)
			if want := ok && before.refresh != refreshNone; changed != want {
				t.Errorf("%s: changed %v, want %v", row.Create, changed, want)
			}
			if !changed {
				continue
			}
			refreshing++
			if after, ok := readView(got); !ok || !reflect.DeepEqual(after, before) {
				t.Errorf("%s is read as %+v, want %+v", got, after, before)
			}
			if strings.Replace(got, "EMPTY ", "", 1) != row.Create {
				t.Errorf("more than EMPTY was changed: %s", got)
			}
			if again, changed := insertEmpty(got); changed || again != got {
				t.Errorf("EMPTY twice: %s", again)
			}
		}
		_ = f.Close()
	}
	if refreshing == 0 {
		t.Error("the statements have no view with REFRESH")
	}
	for s, want := range map[string]string{
		"CREATE MATERIALIZED VIEW d.v REFRESH EVERY 1 DAY TO d.t (`AS` Int8) DEFINER = u SQL SECURITY DEFINER AS SELECT 1":     "(`AS` Int8) EMPTY DEFINER = u",
		"CREATE MATERIALIZED VIEW d.v REFRESH EVERY 1 DAY (`a` Int8) ENGINE = MergeTree ORDER BY a SETTINGS s = 1 AS SELECT 1": "s = 1 EMPTY AS SELECT",
		"CREATE MATERIALIZED VIEW d.v REFRESH EVERY 1 DAY APPEND TO y.DEFINER (`a` Int8) DEFINER = u AS SELECT 1":              "y.DEFINER (`a` Int8) EMPTY DEFINER = u",
		"CREATE MATERIALIZED VIEW d.AS REFRESH EVERY 1 DAY TO y.EMPTY (`a` Int8) AS SELECT 1":                                  "d.AS REFRESH EVERY 1 DAY TO y.EMPTY (`a` Int8) EMPTY AS SELECT",
	} {
		if got := (&Dumper{}).BeforeRows(s); !strings.Contains(got, want) {
			t.Errorf("%s, want %s", got, want)
		}
	}
}

func refreshServer(kind string) *fakeServer {
	f := innerServer()
	f.views = viewRow("mv", strings.Replace(innerDDL, "d1.mv ", "d1.mv REFRESH EVERY 1 HOUR "+kind, 1))
	f.status = map[string]string{"`d1`.`mv`": "Scheduled"}
	return f
}

func stateFile(t *testing.T) (*resume.Restore, func() *resume.Restore) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state")
	open := func() *resume.Restore {
		r, err := resume.OpenRestore(path, "v0", time.Now(), resume.Settings{})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	return open(), open
}

// Stopped, waited for, loaded under its own name, started.
func TestBeforeLoad_StopsARefreshableView(t *testing.T) {
	for _, kind := range []string{"", "APPEND "} {
		f := refreshServer(kind)
		d, cfg := &Dumper{}, f.cfg(t)
		var open func() *resume.Restore
		cfg.Loaded, open = stateFile(t)
		after, err := d.BeforeLoad(context.Background(), cfg, mvRefs)
		if err != nil || after == nil {
			t.Fatalf("BeforeLoad: %v", err)
		}
		if got := f.status["`d1`.`mv`"]; got != disabled {
			t.Errorf("the load begins while the view is %s", got)
		}
		if err := d.RestoreNative(context.Background(), cfg, "d1", "mv", openRows); err != nil {
			t.Fatal(err)
		}
		if got := cfg.Loaded.Stopped(); len(got) != 1 {
			t.Errorf("on record: %v", got)
		}
		if err := after(context.Background()); err != nil {
			t.Error(err)
		}
		if want := []string{"views", "system stop view `d1`.`mv`", "count", "deps", "insert", "system start view `d1`.`mv`"}; !reflect.DeepEqual(f.requests(), want) {
			t.Errorf("requests %v, want %v", f.requests(), want)
		}
		if want := []string{"count `d1`.`mv`", "insert `d1`.`mv`"}; !reflect.DeepEqual(f.tablesSeen(), want) {
			t.Errorf("tables %v, want %v", f.tablesSeen(), want)
		}
		cfg.Loaded.Fail()
		if got := open().Stopped(); len(got) != 0 {
			t.Errorf("still on record: %v", got)
		}
	}
}

// One that somebody stopped before is not started.
func TestBeforeLoad_LeavesAStoppedViewStopped(t *testing.T) {
	f := refreshServer("")
	f.status["`d1`.`mv`"] = disabled
	stderr := captureStderr(t, func() {
		after, err := (&Dumper{}).BeforeLoad(context.Background(), f.cfg(t), mvRefs)
		if err != nil {
			t.Fatal(err)
		}
		if after != nil {
			t.Error("there is something to undo")
		}
	})
	if want := []string{"views"}; !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
	if n := strings.Count(stderr, "SYSTEM START VIEW `d1`.`mv`"); n != 1 {
		t.Errorf("the command is given %d times in %q", n, stderr)
	}
}

func TestBeforeLoad_MayNotStop(t *testing.T) {
	for _, knows := range []bool{true, false} {
		f := refreshServer("")
		f.noViews, f.checkGrant = true, knows
		_, err := (&Dumper{}).BeforeLoad(context.Background(), f.cfg(t), mvRefs)
		if exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), "GRANT SYSTEM VIEWS ON `d1`.`mv`") {
			t.Errorf("got %v, want a refusal with the grant", err)
		}
		if got := strings.Join(f.requests(), " "); strings.Contains(got, "start") || knows && strings.Contains(got, "stop") {
			t.Errorf("requests %s", got)
		}
		_, err = (&Dumper{}).CheckLoad(context.Background(), f.cfg(t), nil, mvRefs, func(dumper.TableRef) bool { return false })
		if refused := exitcode.Of(err) == exitcode.Refused; refused != knows {
			t.Errorf("CheckLoad, on a server that knows CHECK GRANT: %v: %v", knows, err)
		}
	}
}

// It ran during the load, after a restart of the server.
func TestAfterLoad_AViewThatRan(t *testing.T) {
	f := refreshServer("")
	cfg := f.cfg(t)
	var open func() *resume.Restore
	cfg.Loaded, open = stateFile(t)
	after, err := (&Dumper{}).BeforeLoad(context.Background(), cfg, mvRefs)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Loaded.Begin("d1", "mv"); err != nil {
		t.Fatal(err)
	}
	f.status["`d1`.`mv`"] = "Scheduled"
	if err := after(context.Background()); err == nil || !strings.Contains(err.Error(), "d1.mv") {
		t.Errorf("got %v, want an error that names the view", err)
	}
	cfg.Loaded.Fail()
	// Neither may a second run call it a success.
	cfg.Loaded = open()
	if _, err := (&Dumper{}).BeforeLoad(context.Background(), cfg, mvRefs); exitcode.Of(err) != exitcode.Refused {
		t.Errorf("the next run: got %v, want a refusal", err)
	}
}

// A killed run left it stopped, or was killed before it could stop it.
func TestBeforeLoad_StoppedByAKilledRun(t *testing.T) {
	for _, status := range []string{disabled, "Scheduled"} {
		f := refreshServer("")
		f.status["`d1`.`mv`"] = status
		d, cfg := &Dumper{}, f.cfg(t)
		cfg.Loaded, _ = stateFile(t)
		if err := cfg.Loaded.SetStopped([]resume.StoppedView{{Database: "d1", Table: "mv"}}); err != nil {
			t.Fatal(err)
		}
		if err := d.PutBack(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
		if len(f.requests()) != 0 {
			t.Errorf("PutBack asked for %v", f.requests())
		}
		after, err := d.BeforeLoad(context.Background(), cfg, mvRefs)
		if err != nil || f.status["`d1`.`mv`"] != disabled {
			t.Fatalf("%v; the view is %s", err, f.status["`d1`.`mv`"])
		}
		if err := after(context.Background()); err != nil || f.status["`d1`.`mv`"] != "Scheduled" {
			t.Errorf("%v; after the load the view is %s", err, f.status["`d1`.`mv`"])
		}
	}
}

func TestReplicatedDatabase(t *testing.T) {
	f := refreshServer("")
	f.replicated = "d1"
	after, err := (&Dumper{}).BeforeLoad(context.Background(), f.cfg(t), mvRefs)
	if err != nil {
		t.Fatal(err)
	}
	if err := after(context.Background()); err != nil {
		t.Error(err)
	}
	if want := []string{"views", "system stop replicated view `d1`.`mv`", "system start replicated view `d1`.`mv`"}; !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
	// Any other view cannot be taken off there.
	f = innerServer()
	f.replicated = "d1"
	_, err = (&Dumper{}).BeforeLoad(context.Background(), f.cfg(t), mvRefs)
	if exitcode.Of(err) != exitcode.Refused || !strings.Contains(err.Error(), "Replicated") {
		t.Errorf("got %v, want a refusal", err)
	}
	if want := []string{"views"}; !reflect.DeepEqual(f.requests(), want) {
		t.Errorf("requests %v, want %v", f.requests(), want)
	}
}

func TestBeforeLoad_SaysWhatIsOff(t *testing.T) {
	f := innerServer()
	f.detached = "{\"name\":\"gone\"}\n{\"name\":\".tmp.inner_id.x\"}\n"
	f.status = map[string]string{"`d1`.`r`": disabled}
	stderr := captureStderr(t, func() {
		if _, err := (&Dumper{}).BeforeLoad(context.Background(), f.cfg(t), []dumper.TableRef{ref("d1", "src")}); err != nil {
			t.Fatal(err)
		}
	})
	for _, want := range []string{"d1.gone is detached and will stay so (ATTACH TABLE `d1`.`gone`)", "d1.r does not refresh and will stay so (SYSTEM START VIEW `d1`.`r`)"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("%q lacks %q", stderr, want)
		}
	}
	if strings.Contains(stderr, ".tmp.inner") {
		t.Errorf("what a refresh worked with is listed: %q", stderr)
	}
}

// The dry run finds a missing hidden table; one of a view that the schema
// file creates comes with the view.
func TestCheckLoad_HiddenTable(t *testing.T) {
	f := innerServer()
	f.noOwn = true
	empty := func(dumper.TableRef) bool { return false }
	if _, err := (&Dumper{}).CheckLoad(context.Background(), f.cfg(t), nil, mvRefs, empty); exitcode.Of(err) != exitcode.Refused {
		t.Errorf("got %v, want a refusal", err)
	}
	if _, err := (&Dumper{}).CheckLoad(context.Background(), f.cfg(t), []string{innerDDL}, mvRefs, empty); err != nil {
		t.Errorf("created by the schema file: %v", err)
	}
}

// --rebuild-mv-data does not apply to a view that inserts do not run.
func TestDump_RefreshableViews(t *testing.T) {
	all := entitiesOf([]string{"src", "tgt", "both", "plain"}, map[string]string{
		"own": "CREATE MATERIALIZED VIEW w.own REFRESH EVERY 1 DAY (`h` Int8) ENGINE = MergeTree ORDER BY h AS SELECT h FROM w.src",
		"to":  "CREATE MATERIALIZED VIEW w.to REFRESH EVERY 1 DAY APPEND TO w.tgt AS SELECT h FROM w.src",
		"b1":  "CREATE MATERIALIZED VIEW w.b1 REFRESH EVERY 1 DAY APPEND TO w.both AS SELECT h FROM w.src",
		"b2":  "CREATE MATERIALIZED VIEW w.b2 TO w.both AS SELECT h FROM w.src",
		"p":   "CREATE MATERIALIZED VIEW w.p TO w.plain AS SELECT h FROM w.src",
		"far": elsewhere,
	})
	targets := mvTargetSet(all)
	want := map[string]bool{"src": true, "tgt": true, "both": true, "own": true, "plain": false, "to": false, "p": false}
	for name, w := range want {
		if got := shouldDumpData(byName(all, name), false, targets); got != w {
			t.Errorf("%s: dumped %v, want %v", name, got, w)
		}
	}
	lines := strings.Join(rebuiltByViews(all), "\n")
	for _, w := range []string{
		"w.tgt: data dumped (--rebuild-mv-data does not apply: to refreshes on a schedule)",
		"w.own: data dumped (--rebuild-mv-data does not apply: own refreshes on a schedule)",
		"w.plain: data not dumped",
	} {
		if !strings.Contains(lines, w) {
			t.Errorf("%q lacks %q", lines, w)
		}
	}
	if got := nativeVersion([]*entity{byName(all, "own")}, false); got != formatver.OwnTableViews {
		t.Errorf("format version %d, want %d", got, formatver.OwnTableViews)
	}
	late := lateViews(all)
	for name, w := range map[string]bool{"b2": true, "p": false, "own": false, "to": false, "b1": false, "src": false} {
		if late[name] != w {
			t.Errorf("%s is created after the rows: %v, want %v", name, late[name], w)
		}
	}
	for _, only := range []bool{true, false} {
		var out bytes.Buffer
		if err := writeSchema(&out, byName(all, "own"), &config.Config{SchemaOnly: only}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), " EMPTY AS "); got == only {
			t.Errorf("schema only: %v, has EMPTY: %v", only, got)
		}
	}
}
