package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/schema"
	"github.com/littlebitlabs/dbdr/internal/tablefilter"
)

// restoreArgs holds the parsed flags for the `dbdr restore` subcommand.
type restoreArgs struct {
	Hostname string
	Port     int
	HTTPPort int
	TLS      config.TLS

	// PasswordFile is --password-file: where to read the password from.
	PasswordFile string
	Username     string
	DatabaseType config.DatabaseType

	SchemaPath string // optional path to a schema.sql or .dbschema produced by `dbdr -so`
	DataPath   string // optional path to the .zip (native) or .dbdata (portable) produced by `dbdr -do`
	Database   string // destination database name; required for a .dbdata-only restore (no --schema given)

	FetchRetries int

	// DryRun is --dry-run: check that the restore could run, change
	// nothing.
	DryRun bool

	// Append allows loading a native archive into tables that already
	// hold rows. Without it such a restore is refused (bug 0015).
	Append bool

	// Tables is --include-table / --exclude-table: which of the
	// archive's tables are loaded.
	Tables *tablefilter.Filter
}

func runRestore(args []string) error {
	outcome.command = "restore"
	rargs, err := parseRestoreArgs(args)
	if err != nil {
		return usageError(err)
	}

	d, err := dumper.New(rargs.DatabaseType)
	if err != nil {
		return err
	}

	password, err := config.ResolvePassword(rargs.PasswordFile)
	if err != nil {
		return usageError(err)
	}

	connCfg := &config.Config{
		Hostname:     rargs.Hostname,
		Port:         rargs.Port,
		HTTPPort:     rargs.HTTPPort,
		TLS:          rargs.TLS,
		Username:     rargs.Username,
		Password:     password,
		DatabaseType: rargs.DatabaseType,
		FetchRetries: rargs.FetchRetries,
		Database:     rargs.Database,
		Tables:       rargs.Tables,
	}
	rep := &report.Run{DbdrVersion: buildVersion(), Engine: string(rargs.DatabaseType), Started: time.Now().UTC()}
	connCfg.Report = rep
	outcome.rep = rep
	// A portable load counts the rows it writes. A native load hands the
	// server a stream it does not decode, so it has no count to give.
	outcome.rowsCounted = strings.HasSuffix(rargs.DataPath, ".dbdata")

	// An interrupt cancels the context rather than killing the process, so
	// that what a load changed at the destination for its own duration (a
	// detached materialized view) is put back on the way out.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	portableSchema := strings.HasSuffix(rargs.SchemaPath, ".dbschema")
	portableData := strings.HasSuffix(rargs.DataPath, ".dbdata")
	if rargs.SchemaPath != "" && rargs.DataPath != "" && portableSchema != portableData {
		return usageError(fmt.Errorf("--schema and --data must both be portable (.dbschema/.dbdata) or both same-engine (schema.sql/.zip), not a mix"))
	}

	// A same-engine schema file names its database in its own text, and
	// --database cannot change that. It used to be ignored without a
	// word, and the restore went into the database the file names -- the
	// live one, when the operator had asked for a copy beside it
	// (bug 0015). Checked before anything is connected to or changed.
	var schemaStmts []string
	if rargs.SchemaPath != "" && !portableSchema {
		schemaStmts, err = readSQLStatements(rargs.SchemaPath)
		if err != nil {
			return fmt.Errorf("read %s: %w", rargs.SchemaPath, err)
		}
		if err := checkSchemaDatabase(rargs.Database, rargs.SchemaPath, schemaStmts); err != nil {
			return err
		}
	}

	// A same-engine schema file is SQL text; dbdr applies it statement
	// by statement and cannot leave a table out of it.
	if rargs.Tables.Active() && rargs.SchemaPath != "" && !portableSchema {
		return usageError(fmt.Errorf("--include-table/--exclude-table cannot be applied to a same-engine schema file (%s is SQL text, applied whole). Restore the schema without them, or dump it with them, and use them on --data", rargs.SchemaPath))
	}

	// Every file is asked for its format version before the server is
	// connected to: a file from a newer dbdr is refused while nothing
	// has been changed yet (issue #33).
	if err := checkFormatVersions(rargs.SchemaPath, rargs.DataPath); err != nil {
		return exitcode.Wrap(exitcode.Archive, err)
	}

	fmt.Fprintf(os.Stderr, "connecting to %s at %s:%d as %q...\n", rargs.DatabaseType, rargs.Hostname, rargs.Port, rargs.Username)
	// Connect only has to prove the server is reachable with these
	// credentials. The target database may not exist yet -- creating it is
	// ApplyPortableSchema's (or a schema.sql's) job -- so connect without
	// it: each backend then falls back to a database every server has
	// ("default" / "postgres"). Every later call still gets connCfg, with
	// the real target in Database, and addresses it explicitly.
	connectCfg := *connCfg
	connectCfg.Database = ""
	if err := d.Connect(ctx, &connectCfg); err != nil {
		return exitcode.Wrap(exitcode.Connect, err)
	}
	if tp, ok := d.(dumper.TableProfiler); ok {
		if v, err := tp.ServerVersion(ctx); err == nil {
			rep.ServerVersion = v
		}
	}
	defer d.Close()

	if rargs.DryRun {
		return dryRunRestore(ctx, d, connCfg, rargs, schemaStmts, portableSchema, portableData)
	}

	var portableDB *schema.Database // set when --schema is a .dbschema; used to locate --data's per-table files below
	if rargs.SchemaPath != "" {
		if portableSchema {
			db, err := loadPortableSchemaFile(rargs.SchemaPath)
			if err != nil {
				return err
			}
			if err := filterPortableSchema(db, rargs.Tables, rargs.SchemaPath); err != nil {
				return err
			}
			portableDB = db
			if connCfg.Database == "" {
				connCfg.Database = db.Name
			}
			fmt.Fprintf(os.Stderr, "applying portable schema from %s (database %q, %d table(s)) -> %s...\n", rargs.SchemaPath, db.Name, len(db.Tables), rargs.DatabaseType)
			start := time.Now()
			if err := d.ApplyPortableSchema(ctx, connCfg, db); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "schema applied in %s\n", time.Since(start).Round(time.Millisecond))
		} else {
			if err := restoreSchema(ctx, d, rargs.SchemaPath, schemaStmts); err != nil {
				return err
			}
		}
	}

	if rargs.DataPath != "" {
		if portableData {
			if connCfg.Database == "" {
				return usageError(fmt.Errorf("--database (or -db) is required to load %s without a paired --schema", rargs.DataPath))
			}
			var tables []schema.Table
			if portableDB != nil {
				tables = portableDB.Tables
			}
			rargs.Tables.Reset()
			if err := restorePortableData(ctx, d, connCfg, rargs.DataPath, tables); err != nil {
				return err
			}
			// With a schema file the patterns were checked against it
			// before anything changed; without one, only the data can
			// say whether each pattern found its table.
			if err := rargs.Tables.UnmatchedError(rargs.DataPath); err != nil {
				return exitcode.Wrap(exitcode.Refused, err)
			}
		} else {
			if err := restoreData(ctx, d, connCfg, rargs.DataPath, rargs.Database, rargs.Append); err != nil {
				return err
			}
		}
	}

	if rargs.SchemaPath == "" && rargs.DataPath == "" {
		return usageError(fmt.Errorf("nothing to do: pass --schema and/or --data"))
	}

	// Finalize only after data was actually loaded in this invocation --
	// a schema-only restore has nothing yet for it to act on (e.g.
	// Postgres's Finalize refreshes materialized views against
	// just-restored base tables; running it before any data exists would
	// "successfully" refresh them empty and leave them looking done,
	// permanently skipping the real refresh once data does load in a
	// later --data-only invocation).
	if rargs.DataPath != "" {
		if err := d.Finalize(ctx, connCfg); err != nil {
			return fmt.Errorf("finalize: %w", err)
		}
	}

	return nil
}

// createDatabaseRE matches the CREATE DATABASE statement a dbdr schema
// file starts with: the name in backticks (ClickHouse), double quotes
// (Postgres) or bare.
var createDatabaseRE = regexp.MustCompile("(?is)^CREATE\\s+DATABASE\\s+(?:IF\\s+NOT\\s+EXISTS\\s+)?(?:`((?:[^`]|``)+)`|\"((?:[^\"]|\"\")+)\"|([^\\s;]+))")

// schemaDatabase returns the database a same-engine schema file creates.
func schemaDatabase(stmts []string) (string, bool) {
	for _, stmt := range stmts {
		m := createDatabaseRE.FindStringSubmatch(stmt)
		if m == nil {
			continue
		}
		switch {
		case m[1] != "":
			return strings.ReplaceAll(m[1], "``", "`"), true
		case m[2] != "":
			return strings.ReplaceAll(m[2], `""`, `"`), true
		default:
			return m[3], true
		}
	}
	return "", false
}

// checkSchemaDatabase refuses a --database that a same-engine schema file
// cannot honour.
func checkSchemaDatabase(database, schemaPath string, stmts []string) error {
	if database == "" {
		return nil
	}
	name, ok := schemaDatabase(stmts)
	if !ok {
		return usageError(fmt.Errorf("--database=%s cannot be applied to a same-engine schema: %s has no CREATE DATABASE statement to check it against, and its statements name their database themselves", database, schemaPath))
	}
	if name != database {
		return usageError(fmt.Errorf("--database=%s cannot rename a same-engine schema; %s creates %s. Leave --database out to restore into %s", database, schemaPath, name, name))
	}
	return nil
}

func restoreSchema(ctx context.Context, d dumper.Dumper, schemaPath string, stmts []string) error {
	fmt.Fprintf(os.Stderr, "applying schema from %s (%d statement(s))...\n", schemaPath, len(stmts))
	start := time.Now()
	for i, stmt := range stmts {
		if err := d.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("%s: statement %d/%d: %w", schemaPath, i+1, len(stmts), err)
		}
	}
	fmt.Fprintf(os.Stderr, "schema applied in %s\n", time.Since(start).Round(time.Millisecond))
	return nil
}

// retargetEntries points every entry of a native archive at database, the
// --database the operator gave. An archive that holds more than one
// database cannot go into one.
func retargetEntries(entries []nativeEntry, database, zipPath string) error {
	if database == "" {
		return nil
	}
	seen := map[string]bool{}
	for _, e := range entries {
		seen[e.Database] = true
	}
	if len(seen) > 1 {
		names := make([]string, 0, len(seen))
		for n := range seen {
			names = append(names, n)
		}
		sort.Strings(names)
		return usageError(fmt.Errorf("--database=%s cannot be used with %s: the archive holds %d databases (%s), which cannot be loaded into one",
			database, zipPath, len(names), strings.Join(names, ", ")))
	}
	for i := range entries {
		entries[i].Database = database
	}
	return nil
}

// checkTablesEmpty refuses a load into tables that already hold rows. A
// native load adds to what is there, so a restore run twice, or run
// against the wrong database, doubles the data and reports success. It
// looks at every table before any is loaded, so a refusal changes
// nothing at the destination.
func checkTablesEmpty(ctx context.Context, rc dumper.RowChecker, cfg *config.Config, entries []nativeEntry) error {
	var nonEmpty []string
	for _, e := range entries {
		has, err := rc.HasRows(ctx, cfg, e.Database, e.Table)
		if err != nil {
			return fmt.Errorf("check %s.%s for existing rows: %w", e.Database, e.Table, err)
		}
		if has {
			nonEmpty = append(nonEmpty, e.Database+"."+e.Table)
		}
	}
	if len(nonEmpty) == 0 {
		return nil
	}
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("%d destination table(s) already hold rows: %s. Nothing was loaded. "+
		"Loading would add the archive's rows to them; pass --append if that is what you want",
		len(nonEmpty), strings.Join(nonEmpty, ", ")))
}

// afterLoadTimeout bounds the work that puts the destination back after a
// load, which must also run when the load itself was interrupted.
const afterLoadTimeout = 2 * time.Minute

func restoreData(ctx context.Context, d dumper.Dumper, cfg *config.Config, zipPath, database string, appendRows bool) (err error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return exitcode.Wrap(exitcode.Archive, fmt.Errorf("open %s: %w", zipPath, err))
	}
	defer zr.Close()

	entries := nativeEntriesFromZip(zr)
	if len(entries) == 0 {
		return exitcode.Wrap(exitcode.Archive, fmt.Errorf("no <database>/<table>.native entries found in %s", zipPath))
	}
	if err := retargetEntries(entries, database, zipPath); err != nil {
		return err
	}
	// The whole archive, before --include-table/--exclude-table: the
	// load guard below goes by what the archive holds, not by what this
	// run loads. A view whose target's rows are in the archive stays
	// detached while its source is loaded, also when the target itself
	// is left out of this run -- so loading one table changes that table
	// only, and the target can be loaded from the archive later without
	// doubling.
	archive := entries
	if entries, err = filterNativeEntries(entries, cfg.Tables, cfg.DatabaseType, zipPath); err != nil {
		return err
	}

	if rc, ok := d.(dumper.RowChecker); ok && !appendRows {
		if err := checkTablesEmpty(ctx, rc, cfg, entries); err != nil {
			return err
		}
	}

	if guard, ok := d.(dumper.LoadGuard); ok {
		refs := make([]dumper.TableRef, len(archive))
		for i, e := range archive {
			refs[i] = dumper.TableRef{Database: e.Database, Table: e.Table}
		}
		after, gerr := guard.BeforeLoad(ctx, cfg, refs)
		if gerr != nil {
			return fmt.Errorf("prepare the destination for loading: %w", gerr)
		}
		if after != nil {
			// Runs however the load ends. The load's own context may be
			// cancelled by then (an interrupt), so this gets its own.
			defer func() {
				actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), afterLoadTimeout)
				defer cancel()
				if aerr := after(actx); aerr != nil {
					if err != nil {
						err = fmt.Errorf("%w\nalso: %v", err, aerr)
					} else {
						err = aerr
					}
				}
			}()
		}
	}

	fmt.Fprintf(os.Stderr, "loading %d table(s) from %s...\n", len(entries), zipPath)
	start := time.Now()
	for _, e := range entries {
		fmt.Fprintf(os.Stderr, "loading %s.%s...", e.Database, e.Table)
		fStart := time.Now()
		cfg.Report.Begin(e.Database, e.Table)
		if err := d.RestoreNative(ctx, cfg, e.Database, e.Table, e.file.Open); err != nil {
			fmt.Fprintln(os.Stderr)
			return err // the backend's error already names the table
		}
		cfg.Report.End(e.Database, e.Table, int64(e.file.UncompressedSize64))
		fmt.Fprintf(os.Stderr, " done in %s\n", time.Since(fStart).Round(time.Millisecond))
	}
	fmt.Fprintf(os.Stderr, "done in %s\n", time.Since(start).Round(time.Millisecond))
	return nil
}

// tableNames is the spellings of a table's name that --include-table and
// --exclude-table are matched against. A Postgres table is known as
// "schema.table" and can also be named by "table" alone.
func tableNames(schemaName, table string, engine config.DatabaseType) []string {
	if engine == config.Postgres {
		if schemaName == "" {
			if s, t, ok := strings.Cut(table, "."); ok {
				schemaName, table = s, t
			}
		}
		if schemaName != "" {
			return []string{schemaName + "." + table, table}
		}
	}
	return []string{table}
}

// filterNativeEntries returns the archive entries --include-table and
// --exclude-table keep, and says which were left out. An include pattern
// that matches no entry is an error, before anything is loaded.
func filterNativeEntries(entries []nativeEntry, f *tablefilter.Filter, engine config.DatabaseType, zipPath string) ([]nativeEntry, error) {
	if !f.Active() {
		return entries, nil
	}
	f.Reset()
	var kept []nativeEntry
	var left []string
	for _, e := range entries {
		if f.Keep(tableNames("", e.Table, engine)...) {
			kept = append(kept, e)
		} else {
			left = append(left, e.Database+"."+e.Table)
		}
	}
	if err := f.UnmatchedError(zipPath); err != nil {
		return nil, exitcode.Wrap(exitcode.Refused, err)
	}
	if len(left) > 0 {
		fmt.Fprintf(os.Stderr, "left out by --include-table/--exclude-table (%d): %s\n", len(left), strings.Join(left, ", "))
	}
	if len(kept) == 0 {
		return nil, fmt.Errorf("--exclude-table leaves nothing of %s to load", zipPath)
	}
	return kept, nil
}

// filterPortableSchema removes from db the tables --include-table and
// --exclude-table leave out, and says which they were.
func filterPortableSchema(db *schema.Database, f *tablefilter.Filter, path string) error {
	if !f.Active() {
		return nil
	}
	f.Reset()
	var kept []schema.Table
	var left []string
	for _, t := range db.Tables {
		names := []string{t.Name}
		if t.Schema != "" {
			names = []string{t.Schema + "." + t.Name, t.Name}
		}
		if f.Keep(names...) {
			kept = append(kept, t)
		} else {
			left = append(left, t.Name)
		}
	}
	if err := f.UnmatchedError(path); err != nil {
		return exitcode.Wrap(exitcode.Refused, err)
	}
	if len(left) > 0 {
		fmt.Fprintf(os.Stderr, "left out by --include-table/--exclude-table (%d): %s\n", len(left), strings.Join(left, ", "))
	}
	db.Tables = kept
	return nil
}

// checkFormatVersions refuses a restore if any of its files has a format
// version this dbdr does not know. It reads only each file's stamp: the
// .dbschema's two fields, the native archive's zip comment, and the
// header of every .dbdata file the restore would load.
func checkFormatVersions(schemaPath, dataPath string) error {
	var tables []schema.Table
	if strings.HasSuffix(schemaPath, ".dbschema") {
		db, err := loadPortableSchemaFile(schemaPath)
		if err != nil {
			return err
		}
		tables = db.Tables
	}
	switch {
	case dataPath == "":
		return nil
	case strings.HasSuffix(dataPath, ".dbdata"):
		files, err := discoverPortableDataFiles(dataPath, tables)
		if err != nil {
			return fmt.Errorf("locate portable data files for %s: %w", dataPath, err)
		}
		for _, path := range files {
			if err := checkPortableDataVersion(path); err != nil {
				return err
			}
		}
		return nil
	default:
		zr, err := zip.OpenReader(dataPath)
		if err != nil {
			return fmt.Errorf("open %s: %w", dataPath, err)
		}
		defer zr.Close()
		version, writer := formatver.ParseNativeComment(zr.Comment)
		return formatver.Check(dataPath, version, writer)
	}
}

func checkPortableDataVersion(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	version, writer, err := portable.NewReader(f).Header()
	if errors.Is(err, io.EOF) {
		return fmt.Errorf("%s is empty", path)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return formatver.Check(path, version, writer)
}

// loadPortableSchemaFile reads a .dbschema file (the engine-neutral JSON IR
// produced by `dbdr -so -fmt=portable`) into memory.
func loadPortableSchemaFile(path string) (*schema.Database, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var db schema.Database
	if err := json.Unmarshal(raw, &db); err != nil {
		return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("parse %s: %w", path, err))
	}
	if err := formatver.Check(path, db.FormatVersion, db.DbdrVersion); err != nil {
		return nil, err
	}
	return &db, nil
}

// restorePortableData loads every .dbdata file belonging to dataPath
// (see discoverPortableDataFiles) via the destination backend's own
// bulk-insert API (LoadPortableData) -- not SQL text. A large table's
// data lives in its own "<base>_<table>.dbdata" alongside the grouped
// file dataPath itself names, so a single dbdr.DumpPortableData
// invocation can produce several files that all need loading here.
func restorePortableData(ctx context.Context, d dumper.Dumper, cfg *config.Config, dataPath string, tables []schema.Table) error {
	files, err := discoverPortableDataFiles(dataPath, tables)
	if err != nil {
		return fmt.Errorf("locate portable data files for %s: %w", dataPath, err)
	}
	if len(files) == 0 {
		return fmt.Errorf("no portable data file found at or named after %s", dataPath)
	}

	fmt.Fprintf(os.Stderr, "loading portable data (%d file(s)) for database %q...\n", len(files), cfg.Database)
	start := time.Now()
	for _, path := range files {
		if err := loadOnePortableDataFile(ctx, d, cfg, path); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "done in %s\n", time.Since(start).Round(time.Millisecond))
	return nil
}

func loadOnePortableDataFile(ctx context.Context, d dumper.Dumper, cfg *config.Config, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	fmt.Fprintf(os.Stderr, "  %s...\n", path)
	if err := d.LoadPortableData(ctx, cfg, f); err != nil {
		return fmt.Errorf("load %s: %w", path, err)
	}
	return nil
}

// discoverPortableDataFiles finds every .dbdata file DumpPortableData
// may have written for one database dump: the grouped file at dataPath
// itself (small tables' rows all in one file, per DumpPortableData's
// doc) plus, for any table that was too large to fit in that group, its
// own "<base>_<table>.dbdata" alongside it. When tables (the parsed
// --schema's table list) is available, each expected per-table path is
// checked directly; otherwise (a --data-only restore with no --schema)
// the same directory is globbed by naming convention instead.
func discoverPortableDataFiles(dataPath string, tables []schema.Table) ([]string, error) {
	base := strings.TrimSuffix(dataPath, filepath.Ext(dataPath)) + ".dbdata"

	var files []string
	if _, err := os.Stat(base); err == nil {
		files = append(files, base)
	}

	if len(tables) > 0 {
		for _, t := range tables {
			p := compress.InsertSuffix(base, t.Name)
			if _, err := os.Stat(p); err == nil {
				files = append(files, p)
			}
		}
		return files, nil
	}

	matches, err := filepath.Glob(strings.TrimSuffix(base, ".dbdata") + "_*.dbdata")
	if err != nil {
		return nil, err
	}
	for _, m := range matches {
		if m != base {
			files = append(files, m)
		}
	}
	return files, nil
}

type nativeEntry struct {
	Database string
	Table    string
	file     *zip.File
}

// nativeEntriesFromZip finds every <database>/<table>.native entry in a
// zip archive produced by `dbdr -do -fmt=native` (DumpNative writes
// each dumpable table as one such entry, DEFLATE-compressed or stored
// raw depending on --compress; zip.File.Open transparently decompresses
// either way).
func nativeEntriesFromZip(zr *zip.ReadCloser) []nativeEntry {
	var entries []nativeEntry
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		database, rest, ok := strings.Cut(f.Name, "/")
		if !ok {
			continue
		}
		table, ok := strings.CutSuffix(rest, ".native")
		if !ok {
			continue
		}
		entries = append(entries, nativeEntry{Database: database, Table: table, file: f})
	}
	return entries
}

// readSQLStatements reads a schema.sql produced by dbdr and splits it
// into individual statements. dbdr always terminates a statement with
// ";\n" and never emits multi-statement lines, so a straightforward split
// on that boundary (after dropping full-line comments) is reliable for the
// files this command is meant to consume -- it isn't a general SQL parser.
func readSQLStatements(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		kept = append(kept, line)
	}
	content := strings.Join(kept, "\n")

	var stmts []string
	for _, part := range strings.Split(content, ";\n") {
		part = strings.TrimSpace(part)
		if part != "" {
			stmts = append(stmts, part)
		}
	}
	return stmts, nil
}

func parseRestoreArgs(args []string) (*restoreArgs, error) {
	fs := flag.NewFlagSet("dbdr restore", flag.ContinueOnError)
	fs.Usage = func() { printRestoreUsage(fs) }

	var hostname, hostname2 string
	fs.StringVar(&hostname, "hostname", "localhost", "IP address or hostname of the database server")
	fs.StringVar(&hostname2, "hn", "", "Alias for --hostname")

	var port, port2 int
	fs.IntVar(&port, "port-number", 0, "Port to connect on (default depends on --engine and --tls: clickhouse 9440 with TLS, 9000 without; postgres 5432; mysql 3306)")
	fs.IntVar(&port2, "pn", 0, "Alias for --port-number")

	var httpPort int
	fs.IntVar(&httpPort, "http-port", 0, "HTTP(S) port, used to load --data (default 8443 with TLS, 8123 with --tls=disable)")

	_ = fs.String("result-json", "", "Write one JSON result of the run to this file (\"-\" for stdout)")
	var dryRun bool
	fs.BoolVar(&dryRun, "dry-run", false, "Connect and check that the restore could run, then exit without changing anything")
	resolveTLS := config.RegisterTLSFlags(fs)
	passwordFile := config.RegisterPasswordFileFlag(fs)

	var username, username2 string
	fs.StringVar(&username, "username", "", "Username to connect with (required)")
	fs.StringVar(&username2, "un", "", "Alias for --username")

	var engine, engine2 string
	fs.StringVar(&engine, "engine", string(config.ClickHouse), "clickhouse | postgres | mysql")
	fs.StringVar(&engine2, "e", "", "Alias for --engine")

	var schemaPath, schemaPath2 string
	fs.StringVar(&schemaPath, "schema", "", "Path to a schema.sql produced by dbdr -only=schema, applied first")
	fs.StringVar(&schemaPath2, "s", "", "Alias for --schema")

	var dataPath, dataPath2 string
	fs.StringVar(&dataPath, "data", "", "Path to the .zip (native) or .dbdata (portable) produced by dbdr -only=data")
	fs.StringVar(&dataPath2, "d", "", "Alias for --data")

	var database, database2 string
	fs.StringVar(&database, "database", "", "Destination database name; required for a .dbdata-only restore (no --schema)")
	fs.StringVar(&database2, "db", "", "Alias for --database")

	var fetchRetries int
	fs.IntVar(&fetchRetries, "fetch-retries", 5, "Retry attempts per table/statement on a transient network error")

	tableFilter := config.RegisterTableFilterFlags(fs)

	var appendRows bool
	fs.BoolVar(&appendRows, "append", false, "Load a native --data archive into tables that already hold rows (refused without this)")

	if len(args) == 0 {
		fs.Usage()
		return nil, flag.ErrHelp
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	ra := &restoreArgs{
		Hostname:     firstNonEmptyString(hostname2, hostname),
		Username:     firstNonEmptyString(username2, username),
		DatabaseType: config.DatabaseType(strings.ToLower(firstNonEmptyString(engine2, engine))),
		SchemaPath:   firstNonEmptyString(schemaPath2, schemaPath),
		DataPath:     firstNonEmptyString(dataPath2, dataPath),
		Database:     firstNonEmptyString(database2, database),
		FetchRetries: fetchRetries,
		Append:       appendRows,
		DryRun:       dryRun,
	}
	tables, terr := tableFilter()
	if terr != nil {
		return nil, terr
	}
	ra.Tables = tables
	ra.Port = port
	if port2 != 0 {
		ra.Port = port2
	}
	var err error
	ra.PasswordFile = *passwordFile
	if ra.TLS, err = resolveTLS(); err != nil {
		return nil, err
	}
	if ra.Port == 0 {
		ra.Port = config.DefaultPort(ra.DatabaseType, ra.TLS.Enabled())
	}
	ra.HTTPPort = httpPort
	if ra.HTTPPort == 0 {
		ra.HTTPPort = config.DefaultHTTPPort(ra.TLS.Enabled())
	}

	if ra.Username == "" {
		return nil, fmt.Errorf("--username (or -un) is required")
	}
	if ra.SchemaPath == "" && ra.DataPath == "" {
		return nil, fmt.Errorf("pass --schema and/or --data")
	}
	if ra.DataPath != "" && !strings.HasSuffix(ra.DataPath, ".zip") && !strings.HasSuffix(ra.DataPath, ".dbdata") {
		return nil, fmt.Errorf("--data must be a .zip (dbdr -only=data -fmt=native) or .dbdata (dbdr -only=data -fmt=portable) file, got %q", ra.DataPath)
	}

	return ra, nil
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func printRestoreUsage(fs *flag.FlagSet) {
	fmt.Fprintf(os.Stderr, `dbdr restore - load a schema and/or data dump back into a database.
Accepts either a same-engine dump (schema.sql + .zip, from -fmt=native) or
an engine-neutral portable dump (.dbschema + .dbdata, from -fmt=portable) --
--engine/-e chooses the destination for a portable restore, and doesn't
need to match whatever engine the dump was taken from.

A portable dump's --data may be more than one file: DumpPortableData groups
small tables into one file at the given path and splits any table over
--fetch-batch-size into its own "<base>_<table>.dbdata" alongside it. Point
--data at the base path (or the grouped file itself) and every matching
per-table file is discovered and loaded automatically -- nothing else to
pass.

Password: never a flag, never visible in `+"`ps`"+` or shell history. Checked in
order -- the file named by --password-file (one line, readable by its owner
only), the DBDR_PASSWORD environment variable, an interactive prompt with
echo off (if stdin is a terminal), or a line read from stdin (if piped).
--password-file and DBDR_PASSWORD together are refused.

Usage:
  dbdr restore -un=<username> [--schema=<path>] [--data=<path>]

Flags:
  --hostname, -hn          Host/IP of the database server (default "localhost")
  --port-number, -pn       Port to connect on (default depends on --engine and --tls:
                           ClickHouse 9440 with TLS, 9000 without; Postgres 5432)
  --http-port              HTTP(S) port, used to load --data (default 8443 with TLS,
                           8123 with --tls=disable)
  --tls                    verify-full (encrypt and verify the server certificate;
                           default) | require (encrypt, don't verify) | disable (plain
                           text: the password and all data are readable on the network)
  --tls-ca                 PEM file of CAs to trust (default: the system trust store)
  --tls-server-name        Name to verify the certificate against, if not --hostname
  --engine, -e             clickhouse | postgres | mysql (default "clickhouse")
                           For a portable restore, this is the destination -- it can
                           differ from whichever engine produced the dump.
  --username, -un          Username to connect with (required)
  --schema, -s             Path to a schema.sql ("dbdr --only=schema") or .dbschema
                           ("dbdr --only=schema -fmt=portable"), applied first
  --data, -d               Path to the .zip ("dbdr --only=data -fmt=native", one
                           <database>/<table>.native entry per table) or .dbdata
                           ("dbdr --only=data -fmt=portable"; see above for how a
                           large table's own file is found alongside it)
  --database, -db          Destination database name. Required for a .dbdata --data
                           given without a --schema. With a native .zip, every table
                           is loaded into this database instead of the one the dump
                           was taken from (the archive must hold one database, and
                           the tables must exist there). A same-engine schema.sql
                           names its own database: --database must match it or be
                           left out
  --include-table          Load only the tables whose name matches this shell pattern;
                           repeatable, or comma-separated. On Postgres a pattern is
                           matched against "schema.table" and "table". A pattern that
                           matches nothing in the archive is an error. For --data, and
                           for a portable .dbschema; not for a same-engine schema.sql
  --exclude-table          Leave out the tables whose name matches; same patterns.
                           What is left out is listed
  --dry-run                Connect, change nothing, and report whether the restore
                           could run: the login, the grants it needs, the source
                           and destination versions, the size to load against the
                           server's free disk (ClickHouse), and whether the tables
                           to load are empty. Exit status 4 if any check fails
  --result-json            Write one JSON result of the run to this file ("-" for
                           stdout): outcome, exit code, error class and message,
                           tables, files. Exit codes are listed in dbdr --help
  --append                 Load a native .zip into tables that already hold rows.
                           Without it the restore stops before loading anything if
                           any destination table is not empty. With it, a table that
                           held rows is never retried after a network error
  --fetch-retries          Retry attempts per table on a network error (default 5).
                           A native load is retried only when the table was empty
                           before it, and is emptied again first

At least one of --schema/--data is required; both may be given together. When
both are given, they must both be same-engine (schema.sql/.zip) or both
portable (.dbschema/.dbdata) -- not a mix.

Examples:
  # Full restore: structure, then data (same engine as the dump)
  dbdr restore -un=default --schema=schema.sql --data=native_dump.zip

  # Schema only
  dbdr restore -un=default --schema=schema.sql

  # Data only, onto a database that already has the schema
  dbdr restore -un=default --data=native_dump.zip

  # Portable restore onto a different engine than it was dumped from
  # (loads talk.dbdata plus any talk_<table>.dbdata split out alongside it)
  dbdr restore -e=postgres -un=postgres \
    --schema=talk.dbschema --data=talk.dbdata

  # A copy beside the live database: the schema must already exist in shop_test
  dbdr restore -un=default -db=shop_test --data=native_dump.zip

  # Portable data-only restore (--database required, no --schema given)
  dbdr restore -e=postgres -un=postgres -db=analytics --data=talk.dbdata
`)
}
