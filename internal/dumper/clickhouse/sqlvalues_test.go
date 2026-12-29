package clickhouse

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
)

func TestTypeNames(t *testing.T) {
	for in, want := range map[string][]string{
		"Int32":                             {"Int32"},
		"DateTime64(3, 'UTC')":              {"DateTime64", "3"},
		"Array(Nullable(DateTime))":         {"Array", "Nullable", "DateTime"},
		"Tuple(JSON Int32, Variant String)": {"Tuple", "Int32", "String"},
		"Tuple(\n    JSON Int32,\n    `a Dynamic, (` Map(String, JSON))": {"Tuple", "Int32", "Map", "String", "JSON"},
		`Enum8('JSON' = 1, 'a\'(Dynamic)' = 2, '''Dynamic' = 3)`:         {"Enum8", "1", "2", "3"},
		"Tuple(`it``s`` JSON` Dynamic(max_types=3))":                     {"Tuple", "Dynamic", "3"},
	} {
		if got := typeNames(in); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}

func TestNotForSQL(t *testing.T) {
	for typ, want := range map[string]bool{
		"JSON": true, "Array(Variant(Int32, String))": true, "Map(String, Dynamic)": true, "Geometry": true,
		"JSON(max_dynamic_paths=8, a Int32)": true, "Object('json')": true,
		"Tuple(JSON Int32)": false, "Enum8('JSON' = 1)": false, "AggregateFunction(sum, Int64)": false, "Point": false,
	} {
		if got := notForSQL(typ) != ""; got != want {
			t.Errorf("%s: refused %v, want %v", typ, got, want)
		}
	}
}

func TestNeededSettings(t *testing.T) {
	defaults := map[string]serverSetting{
		"date_time_output_format":                      {value: "simple"},
		"output_format_values_escape_quote_with_quote": {value: "0"},
		"output_format_float_precision":                {value: "0"},
	}
	got, err := neededSettings([]string{"Int32", "String"}, defaults)
	if err != nil || len(got) != 0 {
		t.Errorf("nothing to change: got %v, %v", got, err)
	}
	got, err = neededSettings([]string{"Array(DateTime)"}, defaults)
	if err != nil || !reflect.DeepEqual(got, []setting{{"date_time_output_format", "iso"}}) {
		t.Errorf("times: got %v, %v", got, err)
	}
	// Another profile. A server that does not know a setting is not sent it.
	got, err = neededSettings([]string{"Int32"}, map[string]serverSetting{
		"output_format_values_escape_quote_with_quote": {value: "1"}, "output_format_float_precision": {value: "2"}})
	if err != nil || len(got) != 2 {
		t.Errorf("another profile: got %v, %v", got, err)
	}
	// A login with readonly = 1.
	fixed := map[string]serverSetting{"date_time_output_format": {value: "simple", fixed: true}}
	if _, err = neededSettings([]string{"Int32"}, fixed); err != nil {
		t.Errorf("no time in the table, but got %v", err)
	}
	if _, err = neededSettings([]string{"DateTime"}, fixed); err == nil || !strings.Contains(err.Error(), "date_time_output_format = 'iso'") {
		t.Errorf("got %v", err)
	}
	fixed["date_time_output_format"] = serverSetting{value: "iso", fixed: true}
	if _, err = neededSettings([]string{"DateTime"}, fixed); err != nil {
		t.Errorf("the profile has it, but got %v", err)
	}
}

// describeConn answers what planSQLRows asks.
type describeConn struct {
	driver.Conn
	cols [][2]string
}

func (c *describeConn) Query(_ context.Context, query string, _ ...any) (driver.Rows, error) {
	if strings.HasPrefix(query, "DESCRIBE") {
		return describeRows(c.cols), nil
	}
	return &stringRows{}, nil // system.settings
}

func describeRows(cols [][2]string) driver.Rows {
	r := &stringRows{cols: []string{"name", "type", "default_type"}}
	for _, c := range cols {
		r.vals = append(r.vals, []string{c[0], c[1], ""})
	}
	return r
}

type stringRows struct {
	driver.Rows
	cols []string
	vals [][]string
	next int
}

func (r *stringRows) Columns() []string { return r.cols }
func (r *stringRows) Next() bool        { r.next++; return r.next <= len(r.vals) }
func (r *stringRows) Scan(dest ...any) error {
	for i, d := range dest {
		*d.(*string) = r.vals[r.next-1][i]
	}
	return nil
}
func (r *stringRows) Err() error   { return nil }
func (r *stringRows) Close() error { return nil }

func TestPlanSQLRows(t *testing.T) {
	e := &entity{Database: "d", Name: "t"}
	c := &describeConn{cols: [][2]string{{"id", "Int32"}, {"it`s", "Tuple(b Int32, a Int32)"}, {"n.a", "Array(String)"}}}
	if err := planSQLRows(context.Background(), &Dumper{conn: c}, []*entity{e}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"id", "it`s", "n.a"}; !reflect.DeepEqual(e.sqlRows.columns, want) {
		t.Errorf("columns %q", e.sqlRows.columns)
	}
	want := "SELECT formatRow('Values', " + strings.Join(quoteIdents([]string{"id", "it`s", "n.a"}), ", ") + ") FROM `d`.`t` WHERE k > 1 ORDER BY k, l"
	if got := e.selectSQLRows("k > 1", []string{"k", "l"}); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}

	c.cols = append(c.cols, [2]string{"j", "Array(JSON)"})
	err := planSQLRows(context.Background(), &Dumper{conn: c}, []*entity{e, {Database: "d", Name: "u"}})
	if err == nil || exitcode.Of(err) != exitcode.Refused {
		t.Fatalf("got %v", err)
	}
	for _, s := range []string{"d.t", "d.u", "j (JSON)", "--format=native", "--exclude-table"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("%q is not in %v", s, err)
		}
	}
}

// Every data file sets how times are read: a server or client whose
// setting is 'basic' refuses the ones a dump holds.
func TestSetsTimeInput(t *testing.T) {
	for _, c := range []struct {
		cfg  config.Config
		want bool
	}{{config.Config{}, true}, {config.Config{DataOnly: true}, true}, {config.Config{SchemaOnly: true}, false}} {
		var b strings.Builder
		writeTimeInput(&b, &c.cfg)
		if got := strings.Contains(b.String(), "SET date_time_input_format = 'best_effort';\n"); got != c.want {
			t.Errorf("%+v: %q", c.cfg, b.String())
		}
	}
}

func TestCompleteRow(t *testing.T) {
	for in, want := range map[string]string{"(1,'a')": "(1,'a')", "(1,')\\n')\n": "(1,')\\n')", "(1,'a'": "", "1\t'a'": "", "": ""} {
		got, err := completeRow(in)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("completeRow(%q) = %q, %v", in, got, err)
		}
	}
}
