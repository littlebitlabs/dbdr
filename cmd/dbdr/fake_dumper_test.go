package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

// fakeEngine is registered as a dumper so the command's own logic can be
// tested without a database server.
// Registered under MySQL, whose real backend is only a stub: config.Parse
// accepts only real engine names, and the test binary's init runs after
// the stub's, so this registration replaces it here and nowhere else.
const fakeEngine = config.MySQL

type fakeDumper struct {
	mu sync.Mutex

	connectDatabase string // cfg.Database seen by Connect
	applyDatabase   string // cfg.Database seen by ApplyPortableSchema
	dumpErr         error  // returned by Dump/DumpPortableSchema after writing some bytes

	connected   bool
	events      []string // restore calls, in order: "check db.t", "before", "load db.t", "after"
	guardTables []dumper.TableRef
	watched     []dumper.TableRef // given to Writing
	ended       []string          // given to EndSessions, and how many are in the state file then
	afterCtxErr error
	putBack     []string // the events before PutBack was called, or nil

	checked           []string // the same for CheckLoad
	checkedStatements []string
	viewsFire         bool
	renamedFrom       string
	portable          bool     // cfg.PortableData
	statements        []string // given to Exec
	applied           int      // statements given to Exec
}

var lastFake *fakeDumper

func init() {
	dumper.Register(fakeEngine, func() dumper.Dumper {
		lastFake = &fakeDumper{dumpErr: fakeDumpErr}
		if fakeResumes {
			return resumableFake{lastFake}
		}
		if fakeHasLarge {
			return largeFake{lastFake}
		}
		return lastFake
	})
}

var (
	fakeDumpErr error
	fakeNative  func(ctx context.Context, zipPath string, cfg *config.Config) ([]string, error)
)

func (f *fakeDumper) Connect(ctx context.Context, cfg *config.Config) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connectDatabase = cfg.Database
	f.connected = true
	return nil
}
func (f *fakeDumper) Close() error { return nil }
func (f *fakeDumper) Dump(ctx context.Context, w io.Writer, cfg *config.Config) error {
	_, _ = io.WriteString(w, "-- dbdr: partial\nCREATE TABLE t (a Int8);\n")
	return f.dumpErr
}
func (f *fakeDumper) DumpPortableSchema(ctx context.Context, w io.Writer, cfg *config.Config) error {
	_, _ = io.WriteString(w, `{"Name":"partial"`)
	return f.dumpErr
}
func (f *fakeDumper) DumpPortableData(ctx context.Context, outputBase string, cfg *config.Config) ([]string, error) {
	return nil, nil
}
func (f *fakeDumper) ApplyPortableSchema(ctx context.Context, cfg *config.Config, db *schema.Database) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applyDatabase = cfg.Database
	return nil
}
func (f *fakeDumper) LoadPortableData(ctx context.Context, cfg *config.Config, r io.Reader) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "load portable")
	return fakeLoadErr
}

// BeforeRows makes the fake a dumper.SchemaEditor.
func (f *fakeDumper) BeforeRows(statement string) string {
	return strings.Replace(statement, " AS SELECT", " EMPTY AS SELECT", 1)
}
func (f *fakeDumper) ListDatabases(ctx context.Context) ([]string, error) { return nil, nil }
func (f *fakeDumper) DumpNative(ctx context.Context, zipPath string, cfg *config.Config) ([]string, error) {
	if fakeNative != nil {
		return fakeNative(ctx, zipPath, cfg)
	}
	return nil, nil
}
func (f *fakeDumper) Exec(ctx context.Context, statement string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied++
	f.statements = append(f.statements, statement)
	return nil
}
func (f *fakeDumper) RestoreNative(ctx context.Context, cfg *config.Config, database, table string, open func() (io.ReadCloser, error)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "load "+database+"."+table)
	if fakeLoadErr != nil && table == fakeLoadFailTable {
		return fakeLoadErr
	}
	return nil
}

// HasRows makes the fake a dumper.RowChecker.
func (f *fakeDumper) HasRows(ctx context.Context, cfg *config.Config, database, table string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "check "+database+"."+table)
	if fakeUnreadable[database+"."+table] {
		return false, &dumper.NotReadable{Grant: "GRANT SELECT ON x TO u", Err: errors.New("denied")}
	}
	return fakeNonEmpty[database+"."+table], nil
}
func (f *fakeDumper) Writing(ctx context.Context, cfg *config.Config, tables []dumper.TableRef) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watched = tables
	return fakeWriting, nil
}

// PutBack and BeforeLoad make the fake a dumper.LoadGuard.
func (f *fakeDumper) PutBack(ctx context.Context, cfg *config.Config) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putBack = append([]string{}, f.events...)
	return nil
}
func (f *fakeDumper) CheckLoad(ctx context.Context, cfg *config.Config, statements []string, tables []dumper.TableRef, empty func(dumper.TableRef) bool) ([]dumper.TableRef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checked = append([]string{}, f.events...)
	f.checkedStatements, f.viewsFire = statements, cfg.ViewsFire
	f.renamedFrom, f.portable = cfg.RenamedFrom, cfg.PortableData
	var leaveOut []dumper.TableRef
	for _, t := range tables {
		if fakeElsewhere[t.Database+"."+t.Table] && empty(t) {
			leaveOut = append(leaveOut, t)
		}
	}
	return leaveOut, fakeCheckErr
}
func (f *fakeDumper) BeforeLoad(ctx context.Context, cfg *config.Config, tables []dumper.TableRef) (func(context.Context) error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "before")
	f.guardTables = tables
	return func(ctx context.Context) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.events = append(f.events, "after")
		f.afterCtxErr = ctx.Err()
		return fakeAfterErr
	}, nil
}

var (
	fakeNonEmpty      map[string]bool // "db.table" -> already holds rows
	fakeUnreadable    map[string]bool // HasRows: may not be read
	fakeWriting       []string        // returned by Writing
	fakeLoadErr       error           // returned by RestoreNative for fakeLoadFailTable
	fakeLoadFailTable string
	fakeCheckErr      error           // returned by CheckLoad
	fakeElsewhere     map[string]bool // CheckLoad: not to be loaded if empty
	fakeAfterErr      error           // returned by the function BeforeLoad hands back
)

// largeFake is the fake with large objects.
type largeFake struct{ *fakeDumper }

var (
	fakeHasLarge  bool
	fakeTaken     error    // returned by CheckLargeObjects
	fakeNotMember []string // returned by CheckRoles
)

// resumableFake is the fake with what --resume needs of a backend.
type resumableFake struct{ *fakeDumper }

var (
	fakeResumes   bool
	fakeStateFile string // that EndSessions looks into
)

func (f resumableFake) EmptyTable(ctx context.Context, cfg *config.Config, database, table string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "empty "+database+"."+table)
	return nil
}
func (f resumableFake) EndSessions(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := os.ReadFile(fakeStateFile)
	var s struct{ Sessions []string }
	_ = json.Unmarshal(raw, &s)
	f.ended = append(f.ended, fmt.Sprintf("%s of %d", name, len(s.Sessions)))
	return nil
}
func (f resumableFake) AlreadyExists(err error) bool                 { return false }
func (f resumableFake) SetsSession(statement string) bool            { return false }
func (f resumableFake) ServerID(ctx context.Context) (string, error) { return "server", nil }
func (f resumableFake) ServerVersion(ctx context.Context) (string, error) {
	return "1", nil
}
func (f resumableFake) ProfileTable(ctx context.Context, cfg *config.Config, database, table string, checksum bool) (int64, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, "count "+database+"."+table)
	return 0, "", nil
}

func (f *fakeDumper) Finalize(ctx context.Context, cfg *config.Config) error { return nil }

// Bug 0001: a failed SQL dump must not leave a complete-looking file.
func TestFailedSQLDumpRemovesOutput(t *testing.T) {
	t.Setenv("DBDR_PASSWORD", "x")
	fakeDumpErr = errors.New("server went away")
	defer func() { fakeDumpErr = nil }()

	for _, tc := range []struct {
		name string
		args func(out string) []string
	}{
		{"single database", func(out string) []string { return []string{"-e=mysql", "-un=u", "-db=a", "-o=" + out} }},
		{"several databases", func(out string) []string { return []string{"-e=mysql", "-un=u", "-db=a,b", "-o=" + out} }},
		{"gzip", func(out string) []string {
			return []string{"-e=mysql", "-un=u", "-db=a", "--compress=gzip", "-o=" + out}
		}},
		{"portable schema", func(out string) []string {
			return []string{"-e=mysql", "-un=u", "-db=a", "--only=schema", "-fmt=portable", "-o=" + out}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			out := filepath.Join(dir, "dump.sql")
			if err := run(tc.args(out)); err == nil {
				t.Fatal("run() succeeded, want the dump error")
			}
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				t.Errorf("failed dump left %s behind", e.Name())
			}
		})
	}
}

// Bug 0008: a finished dump is readable by its owner only.
func TestFinishedDumpIsOwnerOnly(t *testing.T) {
	t.Setenv("DBDR_PASSWORD", "x")
	fakeDumpErr = nil
	out := filepath.Join(t.TempDir(), "dump.sql")
	if err := run([]string{"-e=mysql", "-un=u", "-db=a", "-o=" + out}); err != nil {
		t.Fatalf("run: %v", err)
	}
	fi, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	if m := fi.Mode().Perm(); m != 0o600 {
		t.Errorf("mode = %o, want 600", m)
	}
}

// Bug 0003: restore must connect without the target database, which may
// not exist yet, and still apply the schema to the -db name.
func TestRestoreConnectsWithoutTargetDatabase(t *testing.T) {
	t.Setenv("DBDR_PASSWORD", "x")
	dir := t.TempDir()
	schemaPath := filepath.Join(dir, "shop.dbschema")
	blob, _ := json.Marshal(schema.Database{Name: "shop"})
	if err := os.WriteFile(schemaPath, blob, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runRestore([]string{"-e=mysql", "-un=u", "-db=brand_new", "-s=" + schemaPath}); err != nil {
		t.Fatalf("runRestore: %v", err)
	}
	if lastFake.connectDatabase != "" {
		t.Errorf("Connect got Database %q, want \"\" (the target may not exist yet)", lastFake.connectDatabase)
	}
	if lastFake.applyDatabase != "brand_new" {
		t.Errorf("ApplyPortableSchema got Database %q, want %q", lastFake.applyDatabase, "brand_new")
	}
}
