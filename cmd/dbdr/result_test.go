package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/report"
)

func TestResultPathFromArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"-db=a", "--result-json=r.json"}, "r.json"},
		{[]string{"restore", "-result-json", "r.json", "-d=x.zip"}, "r.json"},
		{[]string{"verify", "m.json", "--result-json=-"}, "-"},
		{[]string{"-db=a"}, ""},
		{[]string{"-o=--result-json"}, ""},
		{[]string{"--result-json"}, ""},
	} {
		if got := resultPathFromArgs(tc.args); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.args, got, tc.want)
		}
	}
}

func resetOutcome(t *testing.T) {
	t.Helper()
	saved := outcome
	t.Cleanup(func() { outcome = saved })
	outcome.command, outcome.rep, outcome.manifest, outcome.rowsCounted = "", nil, "", false
}

// A command line that did not parse has told main nothing. The result
// still names the command, the class and the exit code, and is valid
// JSON with empty lists rather than nulls.
func TestBuildResult_UsageError(t *testing.T) {
	resetOutcome(t)
	start := time.Unix(100, 0)
	res := buildResult([]string{"restore", "--nope"}, start, start.Add(1500*time.Millisecond),
		exitcode.Wrap(exitcode.Usage, errors.New("flag provided but not defined: -nope")))

	if res.Command != "restore" || res.Outcome != "error" || res.ExitCode != 2 || res.DurationMS != 1500 {
		t.Errorf("result: %+v", res)
	}
	if res.Error == nil || res.Error.Class != "usage" || res.Error.Message != "flag provided but not defined: -nope" {
		t.Errorf("error: %+v", res.Error)
	}
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"databases", "files"} {
		if l, ok := back[k].([]any); !ok || len(l) != 0 {
			t.Errorf("%s must be an empty list, got %v", k, back[k])
		}
	}
}

func TestBuildResult_Dump(t *testing.T) {
	resetOutcome(t)
	rep := &report.Run{Engine: "postgres", ServerVersion: "17.10", Format: "native"}
	rep.StartDatabase("shop")
	rep.Begin("shop", "public.orders")
	rep.AddRows("shop", "public.orders", 42, true)
	rep.End("shop", "public.orders", 4096)
	rep.AddLeftOut("shop", "scratch (table filter)")
	outcome.command, outcome.rep, outcome.rowsCounted, outcome.manifest = "dump", rep, true, "shop.zip.manifest.json"

	res := buildResult(nil, time.Unix(1, 0), time.Unix(2, 0), nil)
	if res.Outcome != "ok" || res.ExitCode != 0 || res.Error != nil || res.Engine != "postgres" || res.Manifest == "" {
		t.Errorf("result: %+v", res)
	}
	tb := res.Databases[0].Tables[0]
	if tb.Name != "public.orders" || tb.Rows == nil || *tb.Rows != 42 || tb.RowsExact == nil || !*tb.RowsExact || tb.Bytes != 4096 {
		t.Errorf("table: %+v", tb)
	}
	if len(res.Databases[0].LeftOut) != 1 {
		t.Errorf("left out: %v", res.Databases[0].LeftOut)
	}

	// A command that does not count rows leaves them out; it does not say 0.
	outcome.rowsCounted = false
	res = buildResult(nil, time.Unix(1, 0), time.Unix(2, 0), nil)
	if res.Databases[0].Tables[0].Rows != nil {
		t.Error("rows must be absent when the command did not count them")
	}
}

func TestWriteResult_FileIsPrivate(t *testing.T) {
	resetOutcome(t)
	path := filepath.Join(t.TempDir(), "r.json")
	if err := writeResult(path, buildResult(nil, time.Unix(1, 0), time.Unix(2, 0), nil)); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("result file: %v, mode %v", err, info.Mode().Perm())
	}
}
