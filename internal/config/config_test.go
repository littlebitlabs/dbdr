package config

import (
	"errors"
	"flag"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
)

// captureUsage runs Parse(args) (expected to fail with flag.ErrHelp) and
// returns whatever it wrote to stderr.
func captureUsage(t *testing.T, args []string) string {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	origStderr := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()

	_, parseErr := Parse(args)

	w.Close()
	out, _ := io.ReadAll(r)

	if !errors.Is(parseErr, flag.ErrHelp) {
		t.Fatalf("Parse(%v) error = %v, want flag.ErrHelp", args, parseErr)
	}
	return string(out)
}

// TestParse_NoArgsPrintsFullUsage guards against a bug where invoking
// Parse with zero args short-circuited to fs.Usage() before any flags had
// been registered via fs.StringVar/fs.BoolVar, so fs.PrintDefaults (called
// at the end of printUsage) silently printed nothing -- a bare `dbdr`
// invocation showed the handwritten usage text but was missing the
// alphabetical per-flag defaults section that `dbdr -h` still showed.
func TestParse_NoArgsPrintsFullUsage(t *testing.T) {
	noArgsOutput := captureUsage(t, nil)
	helpOutput := captureUsage(t, []string{"-h"})

	if noArgsOutput != helpOutput {
		t.Errorf("no-args usage output differs from -h usage output:\n--- no-args ---\n%s\n--- -h ---\n%s", noArgsOutput, helpOutput)
	}

	groupedIdx := strings.Index(noArgsOutput, "Connection:")
	rawListIdx := strings.Index(noArgsOutput, "All flags:")
	examplesIdx := strings.Index(noArgsOutput, "Examples:")

	if groupedIdx == -1 || rawListIdx == -1 || examplesIdx == -1 {
		t.Fatalf("usage output is missing a section (grouped options / raw flag list / examples):\n%s", noArgsOutput)
	}
	if !(groupedIdx < rawListIdx && rawListIdx < examplesIdx) {
		t.Errorf("usage sections out of order: want grouped options, then raw flag list, then examples; got indices %d, %d, %d", groupedIdx, rawListIdx, examplesIdx)
	}

	if !strings.Contains(noArgsOutput, "-fetch-batch-size") {
		t.Errorf("usage output is missing the fs.PrintDefaults() flag list:\n%s", noArgsOutput)
	}
}

func TestParse_CommaSeparatedDatabases(t *testing.T) {
	cfg, err := Parse([]string{"-db=a, b ,c", "-un=default"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := []string{"a", "b", "c"}
	if !reflect.DeepEqual(cfg.Databases, want) {
		t.Errorf("Databases = %v, want %v (whitespace around commas should be trimmed)", cfg.Databases, want)
	}
	if cfg.Database != "a" {
		t.Errorf("Database = %q, want %q (first entry, used as the initial connect target)", cfg.Database, "a")
	}
}

func TestParse_SingleDatabaseBackwardCompatible(t *testing.T) {
	cfg, err := Parse([]string{"-db=analytics", "-un=default"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !reflect.DeepEqual(cfg.Databases, []string{"analytics"}) {
		t.Errorf("Databases = %v, want [analytics]", cfg.Databases)
	}
	if cfg.Database != "analytics" {
		t.Errorf("Database = %q, want analytics", cfg.Database)
	}
}

func TestParse_DatabaseRequired(t *testing.T) {
	_, err := Parse([]string{"-un=default"})
	if err == nil {
		t.Fatal("expected an error when -db is missing")
	}
}

// TestParse_PortAliasApplies guards against a regression where -pn (the
// alias) was silently dropped in favor of only reading --port-number
// (the long form), leaving cfg.Port at its per-engine default regardless
// of what -pn was set to -- caught via live testing (a Postgres restore
// connecting to the default port 5432 instead of the one actually
// passed via -pn), not by any existing test.
func TestParse_PortAliasApplies(t *testing.T) {
	cfg, err := Parse([]string{"-db=analytics", "-un=default", "-pn=5547"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Port != 5547 {
		t.Errorf("Port = %d, want 5547 (from -pn)", cfg.Port)
	}
}

func TestParse_PortLongFormApplies(t *testing.T) {
	cfg, err := Parse([]string{"-db=analytics", "-un=default", "-port-number=5547"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Port != 5547 {
		t.Errorf("Port = %d, want 5547 (from --port-number)", cfg.Port)
	}
}

func TestParse_SplitInsertSizeUnsetMeansSingleRowInserts(t *testing.T) {
	cfg, err := Parse([]string{"-db=analytics", "-un=default"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.SplitInsert {
		t.Error("expected SplitInsert to be false when -sis is not passed")
	}
}

func TestParse_SplitInsertSizeEnablesBatching(t *testing.T) {
	cfg, err := Parse([]string{"-db=analytics", "-un=default", "-split-insert-size=200"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !cfg.SplitInsert {
		t.Error("expected SplitInsert to be true when -sis is passed")
	}
	if cfg.SplitInsertSize != 200 {
		t.Errorf("SplitInsertSize = %d, want 200", cfg.SplitInsertSize)
	}
}

func TestParse_InvalidOnlyValue(t *testing.T) {
	_, err := Parse([]string{"-db=analytics", "-un=default", "-only=bogus"})
	if err == nil {
		t.Fatal("expected an error for an invalid --only value")
	}
}

func TestParse_DataOnlyAlone(t *testing.T) {
	cfg, err := Parse([]string{"-db=analytics", "-un=default", "-only=data"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !cfg.DataOnly {
		t.Error("expected DataOnly to be true")
	}
	if cfg.SchemaOnly {
		t.Error("expected SchemaOnly to remain false")
	}
}

func TestParse_SchemaOnlyAlone(t *testing.T) {
	cfg, err := Parse([]string{"-db=analytics", "-un=default", "-only=schema"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !cfg.SchemaOnly {
		t.Error("expected SchemaOnly to be true")
	}
	if cfg.DataOnly {
		t.Error("expected DataOnly to remain false")
	}
}

func TestParse_OnlyUnsetMeansBoth(t *testing.T) {
	cfg, err := Parse([]string{"-db=analytics", "-un=default"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.SchemaOnly || cfg.DataOnly {
		t.Errorf("expected both SchemaOnly and DataOnly to be false when --only is unset, got SchemaOnly=%v DataOnly=%v", cfg.SchemaOnly, cfg.DataOnly)
	}
}

func TestParse_FormatNativeRequiresDataOnly(t *testing.T) {
	_, err := Parse([]string{"-db=analytics", "-un=default", "-fmt=native"})
	if err == nil {
		t.Fatal("expected an error when --format=native is set without --only=data")
	}
}

func TestParse_FormatNativeWithDataOnly(t *testing.T) {
	cfg, err := Parse([]string{"-db=analytics", "-un=default", "-only=data", "-fmt=native"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Format != FormatNative {
		t.Errorf("Format = %q, want %q", cfg.Format, FormatNative)
	}
	if cfg.HTTPPort != 8443 {
		t.Errorf("HTTPPort = %d, want default 8443 (HTTPS; TLS is on by default)", cfg.HTTPPort)
	}
	if !strings.HasPrefix(cfg.Output, "dbdr_native_") {
		t.Errorf("expected default native output to be a directory named dbdr_native_..., got %q", cfg.Output)
	}
}

func TestParse_FormatDefaultsToSQL(t *testing.T) {
	cfg, err := Parse([]string{"-db=analytics", "-un=default"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Format != FormatSQL {
		t.Errorf("Format = %q, want %q", cfg.Format, FormatSQL)
	}
}

func TestParse_InvalidFormat(t *testing.T) {
	_, err := Parse([]string{"-db=analytics", "-un=default", "-only=data", "-fmt=parquet"})
	if err == nil {
		t.Fatal("expected an error for an unsupported --format value")
	}
}

func TestParse_CustomHTTPPort(t *testing.T) {
	cfg, err := Parse([]string{"-db=analytics", "-un=default", "-only=data", "-fmt=native", "-http-port=8124"})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.HTTPPort != 8124 {
		t.Errorf("HTTPPort = %d, want 8124", cfg.HTTPPort)
	}
}

func TestParse_DatabaseAll(t *testing.T) {
	cases := []string{"all", "ALL", "All", " all "}
	for _, raw := range cases {
		t.Run(raw, func(t *testing.T) {
			cfg, err := Parse([]string{"-db=" + raw, "-un=default"})
			if err != nil {
				t.Fatalf("Parse(-db=%q): %v", raw, err)
			}
			if !cfg.AllDatabases {
				t.Errorf("expected AllDatabases to be true for -db=%q", raw)
			}
			if len(cfg.Databases) != 0 {
				t.Errorf("expected Databases to be empty (resolved later), got %v", cfg.Databases)
			}
			if cfg.Output == "" {
				t.Error("expected a non-empty default output path")
			}
		})
	}
}

func TestParse_DatabaseAllCombinedWithOthersIsAnError(t *testing.T) {
	_, err := Parse([]string{"-db=all,analytics", "-un=default"})
	if err == nil {
		t.Fatal("expected an error when -db=all is combined with other database names")
	}
}

func TestParse_DefaultOutputNaming(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wantSuffix string
	}{
		{"single database", []string{"-db=analytics", "-un=default"}, ""},
		{"multi database (always split)", []string{"-db=a,b", "-un=default"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse(tc.args)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if cfg.Output == "" {
				t.Error("expected a non-empty default output path")
			}
		})
	}
}

func TestSplitDatabases(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"a", []string{"a"}},
		{"a,b,c", []string{"a", "b", "c"}},
		{" a , b ,, c ", []string{"a", "b", "c"}},
	}
	for _, tc := range cases {
		got := splitDatabases(tc.in)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("splitDatabases(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// Bug 0004 (and 0006): DefaultPort is the one source of per-engine
// defaults; TestDefaultPortFollowsTLS in tls_test.go covers it.

// Bug 0013: a dump holds materialized-view data unless asked to leave it
// to be rebuilt.
func TestParse_MaterializedViewDataIsDumpedByDefault(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want bool
	}{
		{"default", nil, true},
		{"--rebuild-mv-data", []string{"--rebuild-mv-data"}, false},
		{"--dump-mv-data (older scripts)", []string{"--dump-mv-data"}, true},
		{"--dump-mv-data=false (older scripts)", []string{"--dump-mv-data=false"}, false},
		{"--rebuild-mv-data with --dump-mv-data=false", []string{"--rebuild-mv-data", "--dump-mv-data=false"}, false},
	}
	for _, c := range cases {
		cfg, err := Parse(append([]string{"-db=a", "-un=default"}, c.args...))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if cfg.DumpMVData != c.want {
			t.Errorf("%s: DumpMVData = %v, want %v", c.name, cfg.DumpMVData, c.want)
		}
	}

	if _, err := Parse([]string{"-db=a", "-un=default", "--rebuild-mv-data", "--dump-mv-data"}); err == nil {
		t.Error("--rebuild-mv-data with --dump-mv-data must be refused")
	}
}

// Issue #22: --schema-output names the schema file a data-only native or
// portable run also writes.
func TestParse_SchemaOutput(t *testing.T) {
	t.Setenv(passwordEnvVar, "x")
	for _, args := range [][]string{
		{"-db=a", "-un=u", "--only=data", "-fmt=native", "--schema-output=s.sql"},
		{"-db=a", "-un=u", "--only=data", "-fmt=portable", "--schema-output=s.dbschema"},
	} {
		cfg, err := Parse(args)
		if err != nil || cfg.SchemaOutput == "" {
			t.Errorf("%v: got %v, %v", args, cfg, err)
		}
	}
	for _, args := range [][]string{
		{"-db=a", "-un=u", "--schema-output=s.sql"},
		{"-db=a", "-un=u", "--only=schema", "--schema-output=s.sql"},
		{"-db=a", "-un=u", "--only=data", "--schema-output=s.sql"},
		{"-db=a", "-un=u", "--only=schema", "-fmt=portable", "--schema-output=s.dbschema"},
	} {
		if _, err := Parse(args); err == nil || !strings.Contains(err.Error(), "--schema-output goes with") {
			t.Errorf("%v: got %v, want a refusal", args, err)
		}
	}
}

func TestParse_TableFilter(t *testing.T) {
	t.Setenv(passwordEnvVar, "x")
	cfg, err := Parse([]string{"-db=a", "-un=u", "--include-table=orders", "--include-table=a*,b", "--exclude-table=scratch"})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Tables.Keep("a1") || cfg.Tables.Keep("scratch") || cfg.Tables.Keep("zzz") {
		t.Error("the patterns of every --include-table and --exclude-table must apply")
	}
	if _, err := Parse([]string{"-db=a", "-un=u", "--include-table=[x"}); err == nil {
		t.Error("a malformed pattern must be refused")
	}
}

// Bug 0033: which runs have the large objects of a PostgreSQL database.
func TestLargeObjectsFlag(t *testing.T) {
	t.Setenv("DBDR_PASSWORD", "x")
	native := []string{"-e=postgres", "-un=u", "-db=a", "--only=data", "-fmt=native"}
	for _, c := range []struct {
		args []string
		want bool
	}{
		{nil, true}, {[]string{"--exclude-table=t"}, true}, {[]string{"--include-table=t"}, false},
		{[]string{"--include-table=t", "--large-objects=all"}, true}, {[]string{"--large-objects=NONE"}, false},
	} {
		cfg, err := Parse(append(append([]string{}, native...), c.args...))
		if err != nil {
			t.Errorf("%v: %v", c.args, err)
		} else if got := cfg.WantsLargeObjects(); got != c.want {
			t.Errorf("%v: %v", c.args, got)
		}
	}
	for _, args := range [][]string{
		append(append([]string{}, native...), "--large-objects=some"),
		{"-e=postgres", "-un=u", "-db=a", "--only=schema", "--large-objects=all"},
		{"-e=postgres", "-un=u", "-db=a", "--only=data", "-fmt=portable", "--large-objects=all"},
		{"-un=u", "-db=a", "--only=data", "-fmt=native", "--large-objects=none"},
	} {
		if _, err := Parse(args); err == nil {
			t.Errorf("%v: accepted", args)
		}
	}
}
