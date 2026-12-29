package clickhouse

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/dumper"
)

// Bug 0023: the table a materialized view writes to is read from its
// statement.

// serverView is a line of testdata/views: a statement as a server returned
// it, and the target that ClickHouse 26.10 gave for the view, none if it
// has a table of its own.
type serverView struct {
	Name           string `json:"name"`
	Create         string `json:"create_table_query"`
	TargetDatabase string `json:"target_database"`
	TargetTable    string `json:"target_table"`
}

func viewsFrom(t *testing.T, file string) []serverView {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []serverView
	for s := bufio.NewScanner(f); s.Scan(); {
		var v serverView
		if err := json.Unmarshal(s.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func TestReadView_WhatServersReturn(t *testing.T) {
	want := map[string]int{"26.10.jsonl": 52, "26.10-uuid.jsonl": 46, "24.8.jsonl": 39, "22.8.jsonl": 37}
	for file, n := range want {
		views := viewsFrom(t, filepath.Join("testdata/views", file))
		if len(views) != n {
			t.Errorf("%s has %d views, want %d", file, len(views), n)
		}
		readsAsServer(t, views)
	}
}

// The integration case ch-mv-target gives the views of the server that it
// runs on.
func TestReadView_ThisServer(t *testing.T) {
	file := os.Getenv("DBDR_TEST_VIEWS")
	if file == "" {
		t.Skip("DBDR_TEST_VIEWS is not set")
	}
	readsAsServer(t, viewsFrom(t, file))
}

func readsAsServer(t *testing.T, views []serverView) {
	t.Helper()
	for _, sv := range views {
		v, ok := readView(sv.Create)
		if !ok {
			t.Errorf("cannot read %s", sv.Create)
			continue
		}
		if got, want := v.view, (dumper.TableRef{Database: "z", Table: sv.Name}); got != want {
			t.Errorf("view %q, want %q", got, want)
		}
		if got, want := v.target, (dumper.TableRef{Database: sv.TargetDatabase, Table: sv.TargetTable}); got != want {
			t.Errorf("target %q, want %q: %s", got, want, sv.Create)
		}
	}
}

func TestReadView(t *testing.T) {
	ref := func(db, t string) dumper.TableRef { return dumper.TableRef{Database: db, Table: t} }
	const cols, own = " (`h` DateTime)", " ENGINE = MergeTree ORDER BY h AS SELECT h FROM d.src"
	for rest, want := range map[string]dumper.TableRef{
		cols + own: {},
		own:        {},
		" TO INNER UUID 'a32f0453-81a3-4980-bbb9-ab4ab9b2559a'" + cols + own: {},
		" TO t AS SELECT 1":                        ref("d", "t"),
		" TO inner AS SELECT 1":                    ref("d", "inner"),
		" TO INNER.UUID AS SELECT 1":               ref("INNER", "UUID"),
		" TO `o p`.`t.x`" + cols + " AS SELECT 1":  ref("o p", "t.x"),
		" TO o.`a\\n\\\\\\`b``c`" + " AS SELECT 1": ref("o", "a\n\\`b`c"),
		" TO o.t (`h` DateTime COMMENT 'it\\'s (to', `ENGINE = x)` Int8) COMMENT 'AS' AS SELECT 1": ref("o", "t"),
		" TO o.t AS(SELECT 1) COMMENT 'x'":                                                                   ref("o", "t"),
		" TO o.t DEFINER = `a TO b` SQL SECURITY DEFINER AS SELECT 1":                                        ref("o", "t"),
		" TO o.t DEFINER = CURRENT_USER SQL SECURITY INVOKER AS SELECT 1":                                    ref("o", "t"),
		" TO o.t SQL SECURITY NONE AS SELECT 1":                                                              ref("o", "t"),
		cols + " (h)" + own:                                                                                  {},
		" TO o.t (`a` UInt8, `b` UInt8) (a, b) AS SELECT 1":                                                  ref("o", "t"),
		" REFRESH DEPENDS ON d.x TO o.t AS SELECT 1":                                                         ref("o", "t"),
		" REFRESH EVERY 1 HOUR APPEND INCREMENTAL TO o.t" + cols + " AS SELECT 1":                            ref("o", "t"),
		" TO o.t" + cols + " NEW 'ENGINE = x' (ENGINE = 1) `ENGINE` = 2 COMMENT 'x' AS SELECT 1":             ref("o", "t"),
		" REFRESH EVERY 1 DAY OFFSET 2 HOUR DEPENDS ON d.TO, TO SETTINGS a = 1, b = 'TO' TO o.t AS SELECT 1": ref("o", "t"),
	} {
		v, ok := readView("CREATE MATERIALIZED VIEW d.`TO x`" + rest)
		if !ok || v.view != ref("d", "TO x") || v.target != want {
			t.Errorf("%s:\n got %+v, %v\nwant %+v", rest, v, ok, want)
		}
	}
}

func TestReadView_CannotBeRead(t *testing.T) {
	const cols, own = " (`h` DateTime)", " ENGINE = MergeTree ORDER BY h AS SELECT h FROM d.src"
	for _, s := range []string{
		"",
		"CREATE TABLE d.mv" + cols + own,
		"CREATE MATERIALIZED VIEW ",
		"CREATE MATERIALIZED VIEW d.mv",
		"CREATE MATERIALIZED VIEW d.mv" + cols,
		"CREATE MATERIALIZED VIEW d.mv" + cols + " AS SELECT h FROM d.src",
		"CREATE MATERIALIZED VIEW d.mv AS SELECT h, 'ENGINE = x' FROM d.src TO DISK",
		"CREATE MATERIALIZED VIEW d.mv TO d.t" + cols + own,
		"CREATE MATERIALIZED VIEW d.mv TO d.t" + own,
		"CREATE MATERIALIZED VIEW d.mv TO d.t NEW 1" + own,
		"CREATE MATERIALIZED VIEW d.mv REFRESH TO d.t AS SELECT 1",
		"CREATE MATERIALIZED VIEW d.mv TO d.t",
		"CREATE MATERIALIZED VIEW d.mv TO AS SELECT 1",
		"CREATE MATERIALIZED VIEW d.mv TO INNER UUID AS SELECT 1",
		"CREATE MATERIALIZED VIEW d.mv TO INNER d.t AS SELECT 1",
		"CREATE MATERIALIZED VIEW d.mv" + cols + " TO d.t AS SELECT 1",
		"CREATE MATERIALIZED VIEW d.mv NEWCLAUSE x TO d.t AS SELECT 1",
		"CREATE MATERIALIZED VIEW d.mv REFRESH INCREMENTAL TO d.t AS SELECT 1",
		"CREATE MATERIALIZED VIEW d.mv (`h` DateTime COMMENT 'open" + own,
		"CREATE MATERIALIZED VIEW d.`mv TO d.t AS SELECT 1",
	} {
		if v, ok := readView(s); ok {
			t.Errorf("%q: got %+v, want that it cannot be read", s, v)
		}
	}
}

func TestReadView_Refresh(t *testing.T) {
	const cols = " (`h` UInt32 COMMENT 'refresh every (append) day') ENGINE = MergeTree ORDER BY h AS SELECT h FROM d1.src"
	const id = " UUID 'a32f0453-81a3-4980-bbb9-ab4ab9b2559a'"
	for create, want := range map[string]refreshKind{
		"d1.mv" + cols:                      refreshNone,
		"d1.mv REFRESH EVERY 1 HOUR" + cols: refreshReplaces,
		"d1.append REFRESH AFTER 1 DAY RANDOMIZE FOR 10 MINUTE" + cols:                               refreshReplaces,
		"d1.mv REFRESH EVERY 1 YEAR 2 MONTH TO d1.append (`h` UInt32) AS SELECT 1":                   refreshReplaces,
		"d1.`REFRESH EVERY 1 HOUR APPEND`" + cols:                                                    refreshNone,
		"d1.`m (v` REFRESH EVERY 1 HOUR APPEND" + cols:                                               refreshAppends,
		"d1.mv REFRESH AFTER 1 HOUR DEPENDS ON d1.`a(b` SETTINGS refresh_retries = -1 APPEND" + cols: refreshAppends,
		"d1.mv REFRESH DEPENDS ON d1.x" + cols:                                                       refreshReplaces,
		"d1.mv REFRESH DEPENDS ON d1.x APPEND" + cols:                                                refreshAppends,
		"d1.mv REFRESH EVERY 1 HOUR APPEND INCREMENTAL" + cols:                                       refreshAppends,
		"d1.mv" + id + " REFRESH EVERY 1 HOUR APPEND" + cols:                                         refreshAppends,
		"d1.mv" + id + " REFRESH EVERY 1 HOUR APPEND TO INNER" + id + cols:                           refreshAppends,
	} {
		v, ok := readView("CREATE MATERIALIZED VIEW " + create)
		if !ok || v.refresh != want {
			t.Errorf("%s: got %d, %v, want %d", create, v.refresh, ok, want)
		}
	}
}

// What the message shows of a statement that cannot be read.
func TestReadView_SaysWhereItStopped(t *testing.T) {
	for s, want := range map[string]string{
		"": "",
		"CREATE MATERIALIZED VIEW d.mv NEWCLAUSE x TO d.t AS SELECT 1":       "CREATE MATERIALIZED VIEW d.mv NEWCLAUSE",
		"CREATE MATERIALIZED VIEW d.mv (`h` Int8) \n = x AS SELECT 'secret'": "CREATE MATERIALIZED VIEW d.mv (`h` Int8) =",
	} {
		if v, ok := readView(s); ok || v.stopped != want {
			t.Errorf("%q: got %q, %v, want %q", s, v.stopped, ok, want)
		}
	}
}
