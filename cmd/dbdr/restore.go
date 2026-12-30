package main

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/dumper/clickhouse"
	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/largeobject"
	"github.com/littlebitlabs/dbdr/internal/limit"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/schema"
	"github.com/littlebitlabs/dbdr/internal/store"
	"github.com/littlebitlabs/dbdr/internal/tablefilter"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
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
	Limits       limit.Limits
	S3           *store.Options // --s3-*; nil if every file is local

	// Increments is --increment: the archives to apply on top of
	// DataPath, in order.
	Increments []string

	// ResumeFile is --resume: where the state of the restore is kept.
	ResumeFile string

	// Key is --decrypt-key: the private key the dump's files are read
	// with. nil means they are plain.
	Key *envelope.PrivateKey

	// DryRun is --dry-run: check that the restore could run, change
	// nothing.
	DryRun bool

	// Append allows loading a native archive into tables that already
	// hold rows. Without it such a restore is refused (bug 0015).
	Append bool

	// Tables is --include-table / --exclude-table: which of the
	// archive's tables are loaded.
	Tables *tablefilter.Filter

	// Section is --section: apply only that part of a sectioned schema
	// file (pre-data or post-data); "" applies all of it.
	Section string
	// NoOwner and NoPrivileges leave the schema file's owner and grant
	// statements out.
	NoOwner      bool
	NoPrivileges bool
	// FireTriggers loads rows with the destination's triggers firing.
	FireTriggers bool
	// LargeObjects is --large-objects.
	LargeObjects string
}

// lastData is the archive whose state is restored: the last increment, or
// the only one there is.
func (ra *restoreArgs) lastData() string {
	if n := len(ra.Increments); n > 0 {
		return ra.Increments[n-1]
	}
	return ra.DataPath
}

func runRestore(args []string) (err error) {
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
		Limits:       rargs.Limits,
		Database:     rargs.Database,
		Tables:       rargs.Tables,
		FireTriggers: rargs.FireTriggers,
		LargeObjects: rargs.LargeObjects,
		NoOwner:      rargs.NoOwner,
		NoPrivileges: rargs.NoPrivileges,
	}
	rep := &report.Run{DbdrVersion: buildVersion(), Engine: string(rargs.DatabaseType), Started: time.Now().UTC()}
	connCfg.Report = rep
	outcome.rep = rep
	// A portable load counts the rows it writes. A native load hands the
	// server a stream it does not decode, so it has no count to give.
	outcome.rowsCounted = isPortableData(rargs.DataPath)

	// An interrupt cancels the context rather than killing the process, so
	// that what a load changed at the destination for its own duration (a
	// detached materialized view) is put back on the way out.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if _, err := useStorage(ctx, rargs.S3); err != nil {
		return err
	}

	portableSchema := isPortableSchema(rargs.SchemaPath)
	portableData := isPortableData(rargs.DataPath)
	if rargs.SchemaPath != "" && rargs.DataPath != "" && portableSchema != portableData {
		return usageError(fmt.Errorf("--schema and --data must both be portable (.dbschema/.dbdata) or both same-engine (schema.sql/.zip), not a mix"))
	}

	// Encrypted files are checked whole as they are first opened, which
	// for every one of them is before the server is connected to.
	files := newDumpFiles(rargs.Key)
	files.engine = rargs.DatabaseType
	files.wantsLarge = connCfg.WantsLargeObjects()
	defer files.close()

	// A same-engine schema file names its database in its own text, and
	// --database cannot change that. It used to be ignored without a
	// word, and the restore went into the database the file names -- the
	// live one, when the operator had asked for a copy beside it
	// (bug 0015). Checked before anything is connected to or changed.
	var schemaStmts []string
	var sqlSchema *sqlFile
	if rargs.SchemaPath != "" && !portableSchema {
		sqlSchema, err = files.readSQLFile(rargs.SchemaPath, rargs.DatabaseType)
		if err != nil {
			return err // names the file
		}
		schemaStmts = sqlSchema.texts()
		if err := checkSchemaDatabase(rargs.Database, rargs.SchemaPath, schemaStmts); err != nil {
			return err
		}
		if (rargs.Section != "" || rargs.NoOwner || rargs.NoPrivileges) && !sqlSchema.hasSections() {
			return usageError(fmt.Errorf("--section, --no-owner and --no-privileges need a schema file that is in sections, and %s has none (it is a ClickHouse schema, or was written by a dbdr older than v0.15.1)", rargs.SchemaPath))
		}
	}
	// The last two also apply to large objects, if --data has some.
	if (rargs.Section != "" || (rargs.NoOwner || rargs.NoPrivileges) && (portableData || rargs.DataPath == "")) && sqlSchema == nil {
		return usageError(errNeedsSchemaFile)
	}
	if rargs.Section == sectionPostData && rargs.DataPath != "" {
		return usageError(fmt.Errorf("--section=post-data applies what comes after the rows; run it without --data, once the rows are loaded"))
	}

	// A same-engine schema file is SQL text; dbdr applies it statement
	// by statement and cannot leave a table out of it.
	if rargs.Tables.Active() && rargs.SchemaPath != "" && !portableSchema {
		return usageError(fmt.Errorf("--include-table/--exclude-table cannot be applied to a same-engine schema file (%s is SQL text, applied whole). Restore the schema without them, or dump it with them, and use them on --data", rargs.SchemaPath))
	}

	// Every file is asked for its format version before the server is
	// connected to: a file from a newer dbdr is refused while nothing
	// has been changed yet (issue #33).
	if err := files.checkFormatVersions(rargs.SchemaPath, rargs.DataPath, rargs.Tables, rargs.DatabaseType); err != nil {
		return exitcode.Wrap(exitcode.Archive, err)
	}
	connCfg.PortableTable = files.resolve
	connCfg.PortableData = portableData
	// So is a chain of increments that is not whole (issue #35).
	if rargs.DataPath != "" && !portableData {
		data, err := files.nativeData(rargs.DataPath, rargs.Increments)
		if err != nil {
			return err
		}
		connCfg.PlainNames = data.plain
		connCfg.ExtensionRows = extensionRows(data, rargs)
		if err := files.chooseLarge(d, connCfg, data, rargs); err != nil {
			return err
		}
		if (rargs.NoOwner || rargs.NoPrivileges) && sqlSchema == nil && len(files.large) == 0 {
			return usageError(errNeedsSchemaFile)
		}
	}
	noteLeftOut(rargs)

	fmt.Fprintf(safe.Stderr, "connecting to %s at %s:%d as %q...\n", rargs.DatabaseType, rargs.Hostname, rargs.Port, rargs.Username)
	// Connect only has to prove the server is reachable with these
	// credentials. The target database may not exist yet -- creating it is
	// ApplyPortableSchema's (or a schema.sql's) job -- so connect without
	// it: each backend then falls back to a database every server has
	// ("default" / "postgres"). Every later call still gets connCfg, with
	// the real target in Database, and addresses it explicitly.
	connCfg.SessionName = newSessionName()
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

	// The statements this run applies before the rows are loaded and
	// after, and the roles they name.
	var before, after []string
	var schemaRoles, ownerRoles []string
	var optional map[string]bool
	if sqlSchema != nil {
		optional = sqlSchema.optional()
		before, after = sqlSchema.plan(rargs.Section, rargs.NoOwner, rargs.NoPrivileges)
		schemaRoles = sqlSchema.rolesNeeded(rargs.Section, rargs.NoOwner, rargs.NoPrivileges)
		if !rargs.NoOwner && rargs.Section != sectionPreData {
			ownerRoles = sqlSchema.Roles[sectionOwners]
		}
	}

	// The database is created with the server's own locale, or is there.
	if lc, ok := d.(dumper.LocaleChecker); ok && sqlSchema != nil && sqlSchema.Locale != "" {
		if name, ok := schemaDatabase(schemaStmts); ok {
			note, err := lc.LocaleNote(ctx, name, sqlSchema.Locale)
			if err != nil {
				return err
			}
			if note != "" {
				fmt.Fprintln(safe.Stderr, "note: "+note)
			}
		}
	}
	if se, ok := d.(dumper.SchemaEditor); ok && rargs.DataPath != "" {
		for i, s := range before {
			before[i] = se.BeforeRows(s)
		}
	}

	largeOwners, largeGranted, err := files.largeRoles(connCfg)
	if err != nil {
		return err
	}
	if rargs.DryRun {
		roles := dumper.RolesNeeded{All: union(schemaRoles, largeOwners, largeGranted), Owners: ownerRoles, Creators: largeOwners}
		return dryRunRestore(ctx, d, connCfg, rargs, files, schemaStmts, roles, portableSchema, portableData)
	}

	// Roles belong to the server and no dump creates them. A schema
	// file that names one the destination lacks would stop part of the
	// way through, with the rows already loaded; found here, nothing
	// has been changed yet.
	if rc, ok := d.(dumper.RoleChecker); ok && len(schemaRoles) > 0 {
		lacking, err := rc.CheckRoles(ctx, dumper.RolesNeeded{All: schemaRoles, Owners: ownerRoles})
		if err != nil {
			return err
		}
		if err := rolesError(rargs.SchemaPath, lacking); err != nil {
			return err
		}
	}
	if rc, ok := d.(dumper.RoleChecker); ok && len(largeOwners)+len(largeGranted) > 0 {
		lacking, err := rc.CheckRoles(ctx, dumper.RolesNeeded{All: union(largeOwners, largeGranted), Creators: largeOwners})
		if err != nil {
			return err
		}
		if err := rolesError("a large object in "+rargs.DataPath, lacking); err != nil {
			return err
		}
	}

	if rargs.DataPath != "" {
		if err := checkLoad(ctx, d, connCfg, files, rargs, schemaStmts); err != nil {
			return err
		}
	}

	if rargs.ResumeFile != "" {
		if err := resumeRestore(ctx, d, connCfg, rargs, files); err != nil {
			return err
		}
		defer func() {
			if err != nil {
				err = endFailedRestore(connCfg.Loaded, rargs.ResumeFile, err)
			} else {
				connCfg.Loaded.Succeed()
			}
		}()
	}

	// The numbers of the large objects must be free. Here an earlier run's
	// state is known, and nothing is changed yet.
	for _, l := range files.large {
		if err := d.(dumper.LargeObjectStore).CheckLargeObjects(ctx, connCfg, l.Database, l.list.Open); err != nil {
			return err
		}
	}

	if rargs.SchemaPath != "" {
		if portableSchema {
			db, err := files.loadPortableSchema(rargs.SchemaPath)
			if err != nil {
				return err
			}
			if err := filterPortableSchema(db, rargs.Tables, rargs.SchemaPath); err != nil {
				return err
			}
			if connCfg.Database == "" {
				connCfg.Database = db.Name
			}
			fmt.Fprintf(safe.Stderr, "applying portable schema from %s (database %q, %d table(s)) -> %s...\n", rargs.SchemaPath, db.Name, len(db.Tables), rargs.DatabaseType)
			start := time.Now()
			if err := d.ApplyPortableSchema(ctx, connCfg, db); err != nil {
				return err
			}
			fmt.Fprintf(safe.Stderr, "schema applied in %s\n", time.Since(start).Round(time.Millisecond))
		} else {
			if err := restoreSchema(ctx, d, connCfg, rargs.SchemaPath, before, optional, len(after)); err != nil {
				return err
			}
		}
	}
	// What the schema file keeps for after the rows: indexes, foreign
	// keys, triggers, policies, owners, grants. If the load fails they
	// have not been applied, and the error says how to apply them.
	afterRows := func() error {
		if len(after) == 0 {
			return nil
		}
		return restoreSchemaAfter(ctx, d, connCfg, rargs.SchemaPath, after, optional)
	}
	notApplied := func(err error) error {
		if len(after) == 0 || rargs.ResumeFile != "" {
			return err
		}
		return fmt.Errorf("%w\nThe %d statement(s) of %s that come after the rows (indexes, foreign keys, triggers, policies, owners, grants) were not applied. Once the rows are loaded (--data alone), apply them with: dbdr restore --schema=%s --section=post-data",
			err, len(after), rargs.SchemaPath, rargs.SchemaPath)
	}

	if rargs.DataPath != "" {
		if portableData {
			if connCfg.Database == "" {
				return usageError(fmt.Errorf("--database (or -db) is required to load %s without a paired --schema", rargs.DataPath))
			}
			rargs.Tables.Reset()
			if err := restorePortableData(ctx, d, connCfg, files, rargs); err != nil {
				return notApplied(err)
			}
			// With a schema file the patterns were checked against it
			// before anything changed; without one, only the data can
			// say whether each pattern found its table.
			if err := rargs.Tables.UnmatchedError(rargs.DataPath); err != nil {
				return exitcode.Wrap(exitcode.Refused, err)
			}
		} else {
			if err := restoreData(ctx, d, connCfg, files, rargs); err != nil {
				return notApplied(err)
			}
			if err := restoreLarge(ctx, d, connCfg, files, rargs); err != nil {
				return notApplied(err)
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
			return notApplied(fmt.Errorf("finalize: %w", err))
		}
	}

	return afterRows()
}

var errNeedsSchemaFile = errors.New("--section, --no-owner and --no-privileges apply to a same-engine schema file; pass one with --schema (the last two also apply to large objects, if --data has some to load)")

// chooseLarge sets files.large, the large objects that this run loads, each in
// the database it goes to. If the archive has some that are not loaded, it
// says so.
func (fs *dumpFiles) chooseLarge(d dumper.Dumper, cfg *config.Config, data *nativeData, rargs *restoreArgs) error {
	fs.large = nil
	if !fs.wantsLarge {
		for _, l := range data.large {
			fmt.Fprintf(safe.Stderr, "note: %d large object(s) of database %q are in the dump and are not loaded; --large-objects=all loads them\n", l.Count, l.Database)
		}
		if len(data.entries) == 0 {
			return usageError(fmt.Errorf("%s has large objects only, and this run leaves them out: there is nothing to load", rargs.lastData()))
		}
		return nil
	}
	if len(data.large) == 0 {
		return nil
	}
	if _, ok := d.(dumper.LargeObjectStore); !ok {
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf("%s holds large objects of PostgreSQL, which %s does not have. Nothing was changed", rargs.lastData(), cfg.DatabaseType))
	}
	all := slices.Clone(data.entries)
	for _, l := range data.large {
		all = append(all, nativeEntry{Database: l.Database})
	}
	if err := retargetEntries(all, rargs.Database, rargs.lastData()); err != nil {
		return err
	}
	for _, l := range data.large {
		if rargs.Database != "" {
			l.Database = rargs.Database
		}
		fs.large = append(fs.large, l)
	}
	return nil
}

// largeRoles returns the owners of the large objects to load, and the roles
// with privileges on them, as far as this run needs them.
func (fs *dumpFiles) largeRoles(cfg *config.Config) (owners, granted []string, err error) {
	if cfg.NoOwner && cfg.NoPrivileges {
		return nil, nil, nil
	}
	for _, l := range fs.large {
		r, err := l.list.Open()
		if err != nil {
			return nil, nil, exitcode.Wrap(exitcode.Archive, err)
		}
		o, g, err := largeobject.Roles(r)
		_ = r.Close()
		if err != nil {
			return nil, nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s: %w", l.Database, err))
		}
		if !cfg.NoOwner {
			owners = append(owners, o...)
		}
		if !cfg.NoPrivileges {
			granted = append(granted, g...)
		}
	}
	return union(owners), union(granted), nil
}

// union returns the names in any of the lists, each once.
func union(lists ...[]string) []string {
	all := slices.Concat(lists...)
	slices.Sort(all)
	return slices.Compact(all)
}

// restoreLarge creates the large objects.
func restoreLarge(ctx context.Context, d dumper.Dumper, cfg *config.Config, files *dumpFiles, rargs *restoreArgs) error {
	for _, l := range files.large {
		fmt.Fprintf(safe.Stderr, "loading %d large object(s) of %s, %s...", l.Count, l.Database, human(l.Bytes))
		start := time.Now()
		if err := d.(dumper.LargeObjectStore).LoadLargeObjects(ctx, cfg, l.Database, l.list.Open, l.data.Open); err != nil {
			fmt.Fprintln(safe.Stderr)
			return fmt.Errorf("%s: %w", rargs.lastData(), err)
		}
		if err := cfg.Report.SetLargeObjects(l.Database, report.LargeObjects{Count: l.Count, Bytes: l.Bytes}, "", ""); err != nil {
			return err
		}
		fmt.Fprintf(safe.Stderr, " done in %s\n", time.Since(start).Round(time.Millisecond))
	}
	return nil
}

// noteLeftOut repeats what the dump left out, if its manifest is beside it:
// who restores it need not be who took it.
func noteLeftOut(rargs *restoreArgs) {
	if rargs.DataPath == "" {
		return
	}
	m, err := report.Load(plainName(rargs.lastData()) + report.ManifestSuffix)
	if err != nil {
		return
	}
	for _, db := range m.Databases {
		if len(db.LeftOut) == 0 {
			continue
		}
		fmt.Fprintf(safe.Stderr, "note: the manifest says that the dump of database %q was made without:\n", db.Name)
		for _, l := range db.LeftOut {
			fmt.Fprintf(safe.Stderr, "  %s\n", l)
		}
	}
}

// rolesError is the refusal of a restore whose files name roles the
// destination cannot use.
func rolesError(path string, lacking dumper.RolesLacking) error {
	why, help := lacking.Why()
	if why == "" {
		return nil
	}
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("%s names roles this restore cannot use: %s. %s; or restore with --no-owner and/or --no-privileges to leave those statements out. Nothing was changed",
		path, why, help))
}

// createDatabaseRE matches the CREATE DATABASE statement a dbdr schema
// file starts with: the name in backticks (ClickHouse), double quotes
// (Postgres) or bare.
var createDatabaseRE = regexp.MustCompile("(?is)^CREATE\\s+DATABASE\\s+(?:IF\\s+NOT\\s+EXISTS\\s+)?(?:(`(?:[^`\\\\]|\\\\.|``)+`)|\"((?:[^\"]|\"\")+)\"|([^\\s;]+))")

// schemaDatabase returns the database a same-engine schema file creates.
func schemaDatabase(stmts []string) (string, bool) {
	for _, stmt := range stmts {
		m := createDatabaseRE.FindStringSubmatch(stmt)
		if m == nil {
			continue
		}
		switch {
		case m[1] != "":
			return clickhouse.UnquoteIdent(m[1]), true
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

// restoreSchema applies the statements of a schema file that run before
// any row is loaded. later is how many statements the same run applies
// after the rows.
func restoreSchema(ctx context.Context, d dumper.Dumper, cfg *config.Config, schemaPath string, stmts []string, optional map[string]bool, later int) error {
	if later > 0 {
		fmt.Fprintf(safe.Stderr, "applying schema from %s (%d statement(s) now, %d after the rows)...\n", schemaPath, len(stmts), later)
	} else {
		fmt.Fprintf(safe.Stderr, "applying schema from %s (%d statement(s))...\n", schemaPath, len(stmts))
	}
	start := time.Now()
	if err := execStatements(ctx, d, cfg, "schema before the rows", schemaPath, stmts, optional); err != nil {
		return err
	}
	fmt.Fprintf(safe.Stderr, "schema applied in %s\n", time.Since(start).Round(time.Millisecond))
	return nil
}

// restoreSchemaAfter applies the statements that run after the rows.
func restoreSchemaAfter(ctx context.Context, d dumper.Dumper, cfg *config.Config, schemaPath string, stmts []string, optional map[string]bool) error {
	fmt.Fprintf(safe.Stderr, "applying the rest of %s (%d statement(s): indexes, foreign keys, triggers, policies, owners, grants)...\n", schemaPath, len(stmts))
	start := time.Now()
	if err := execStatements(ctx, d, cfg, "schema after the rows", schemaPath, stmts, optional); err != nil {
		return err
	}
	fmt.Fprintf(safe.Stderr, "applied in %s\n", time.Since(start).Round(time.Millisecond))
	return nil
}

// execStatements runs a phase's statements, or those of them that an
// earlier run of a restore that can be resumed has not run. One of optional
// that the server refuses is reported, and the next one is run.
func execStatements(ctx context.Context, d dumper.Dumper, cfg *config.Config, phase, schemaPath string, stmts []string, optional map[string]bool) error {
	var exists func(error) bool
	session := func(string) bool { return false }
	if r, ok := d.(dumper.Resumer); ok {
		exists, session = r.AlreadyExists, r.SetsSession
	}
	for i, stmt := range stmts {
		if err := cfg.Loaded.Step(phase, session(stmt), func() error {
			err := d.Exec(ctx, stmt)
			if t, ok := d.(dumper.ExtensionTeller); ok && optional[stmt] && t.Refused(err) {
				fmt.Fprintf(safe.Stderr, "warning: not applied, and the restore goes on: %s\n  %v\n  The object is not one that this login may change, or the server does not have or know it. Run it yourself, as a role that may, if this database needs it\n", stmt, err)
				return nil
			}
			return err
		}, exists); err != nil {
			first, _, _ := strings.Cut(stmt, "\n")
			return fmt.Errorf("%s: statement %d/%d (%s): %w", schemaPath, i+1, len(stmts), first, err)
		}
	}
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

// tableRefs names the tables of entries for the backend.
func tableRefs(entries []nativeEntry) []dumper.TableRef {
	refs := make([]dumper.TableRef, len(entries))
	for i, e := range entries {
		refs[i] = dumper.TableRef{Database: e.Database, Table: e.Table}
	}
	return refs
}

// portableRefs names the tables of a portable restore for the backend, and
// sets the database they go to. Without one there is nothing to name yet.
func portableRefs(cfg *config.Config, files *dumpFiles, rargs *restoreArgs) ([]dumper.TableRef, error) {
	var tables []schema.Table
	if rargs.SchemaPath != "" {
		db, err := files.loadPortableSchema(rargs.SchemaPath)
		if err != nil {
			return nil, err
		}
		if cfg.Database == "" {
			cfg.Database = db.Name
		} else if cfg.Database != db.Name {
			cfg.RenamedFrom = db.Name
		}
		tables = db.Tables
	} else {
		var err error
		if tables, err = files.portableTables(files.rows, rargs.DataPath); err != nil {
			return nil, err
		}
	}
	if cfg.Database == "" {
		return nil, usageError(fmt.Errorf("--database (or -db) is required to load %s without a paired --schema", rargs.DataPath))
	}
	refs := make([]dumper.TableRef, len(tables))
	for i, t := range tables {
		refs[i] = dumper.TableRef{Database: cfg.Database, Table: portableTableName(t, cfg.DatabaseType)}
	}
	return refs, nil
}

// newSessionName is what the sessions of one run are called at the server.
func newSessionName() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails
	return "dbdr-" + hex.EncodeToString(b)
}

// checkLoad has the backend refuse a load that cannot be right, before the
// schema is applied.
func checkLoad(ctx context.Context, d dumper.Dumper, cfg *config.Config, files *dumpFiles, rargs *restoreArgs, schemaStmts []string) error {
	guard, ok := d.(dumper.LoadGuard)
	if !ok {
		return nil
	}
	if cfg.PortableData {
		var err error
		if files.tables, err = portableRefs(cfg, files, rargs); err != nil {
			return err
		}
		files.leaveOut, err = guard.CheckLoad(ctx, cfg, nil, files.tables, func(dumper.TableRef) bool { return false })
		return err
	}
	data, err := files.nativeData(rargs.DataPath, rargs.Increments)
	if err != nil {
		return err
	}
	if len(data.entries) > 0 && rargs.Database != "" && data.entries[0].Database != rargs.Database {
		cfg.RenamedFrom = data.entries[0].Database
	}
	if err := retargetEntries(data.entries, rargs.Database, rargs.lastData()); err != nil {
		return err
	}
	cfg.ViewsFire = data.rebuildsMVData()
	empty := func(t dumper.TableRef) bool {
		return slices.ContainsFunc(data.entries, func(e nativeEntry) bool {
			return e.Database == t.Database && e.Table == t.Table && e.size() == 0
		})
	}
	files.leaveOut, err = guard.CheckLoad(ctx, cfg, schemaStmts, tableRefs(data.entries), empty)
	return err
}

// checkTablesEmpty refuses a load into tables that already hold rows, or
// that something else is writing to. A load adds to what is there, so a
// restore run twice, or run against the wrong database, doubles the data and
// reports success. It looks at every table before any is loaded, so a refusal
// changes nothing at the destination.
func checkTablesEmpty(ctx context.Context, rc dumper.RowChecker, cfg *config.Config, tables []dumper.TableRef) error {
	busy, err := rc.Writing(ctx, cfg, tables)
	if err != nil {
		return err
	}
	if len(busy) > 0 {
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf("something else is writing to the tables to load, such as an earlier restore that was cut off. Nothing was loaded.\n%s", strings.Join(busy, "\n")))
	}
	var nonEmpty []string
	var hints strings.Builder
	for _, t := range tables {
		has, err := rc.HasRows(ctx, cfg, t.Database, t.Table)
		if nr := (*dumper.NotReadable)(nil); errors.As(err, &nr) {
			return exitcode.Wrap(exitcode.Refused, fmt.Errorf("check %s.%s for existing rows: %w. Nothing was loaded. Let the login read it (%s), or pass --append to load without this check", t.Database, t.Table, err, nr.Grant))
		}
		if err != nil {
			return fmt.Errorf("check %s.%s for existing rows: %w", t.Database, t.Table, err)
		}
		if has {
			nonEmpty = append(nonEmpty, t.Database+"."+t.Table)
			hint, err := extensionHint(ctx, rc, cfg, t)
			if err != nil {
				return err
			}
			hints.WriteString(hint)
		}
	}
	if len(nonEmpty) == 0 {
		return nil
	}
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("%d destination table(s) already hold rows: %s. Nothing was loaded. "+
		"If you repeat a load that failed, TRUNCATE the listed tables first (in PostgreSQL TRUNCATE ONLY, if other tables inherit from one); pass --append only to add to rows that are meant to be there%s",
		len(nonEmpty), strings.Join(nonEmpty, ", "), hints.String()))
}

// untouched are the tables without those that an earlier run loaded, or was
// loading: they may hold rows.
func untouched(cfg *config.Config, tables []dumper.TableRef) []dumper.TableRef {
	return slices.DeleteFunc(slices.Clone(tables), func(t dumper.TableRef) bool {
		return cfg.Loaded.Finished(t.Database, t.Table) != nil || cfg.Loaded.InProgress(t.Database, t.Table)
	})
}

// portableLoads are the tables that this run loads: those in the data files,
// and not those of the schema file, which can have more.
func (fs *dumpFiles) portableLoads(cfg *config.Config, dataPath string) ([]dumper.TableRef, error) {
	tables, err := fs.portableTables(fs.rows, dataPath)
	if err != nil {
		return nil, err
	}
	var refs []dumper.TableRef
	for _, t := range keptTables(cfg.Tables, tables) {
		ref := dumper.TableRef{Database: cfg.Database, Table: portableTableName(t, cfg.DatabaseType)}
		if !slices.Contains(fs.leaveOut, ref) && !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	return refs, nil
}

// extensionHint says what to do about the rows of a table that an extension
// makes. Where the dump has every row of the table, the extension's own can
// go. Where it has only a user's, they must stay: no dump brings them back.
func extensionHint(ctx context.Context, rc dumper.RowChecker, cfg *config.Config, e dumper.TableRef) (string, error) {
	t, ok := rc.(dumper.ExtensionTeller)
	if !ok {
		return "", nil
	}
	ext, err := t.ExtensionOf(ctx, cfg, e.Database, e.Table)
	if err != nil || ext == "" {
		return "", err
	}
	if condition, ok := cfg.ExtensionCondition(e.Database, e.Table); ok && condition != "" {
		return fmt.Sprintf("\n%s belongs to extension %s. The rows counted are a user's (%s); the others are the extension's own and are not in the dump, so do not TRUNCATE the table", e.Table, ext, condition), nil
	}
	return fmt.Sprintf("\n%s belongs to extension %s, which may have put them there. The dump has all rows of the table: TRUNCATE it if nothing else wrote to it, and run this again", e.Table, ext), nil
}

// extensionRows are the tables of extensions that this run loads, in the
// order of the archive.
func extensionRows(data *nativeData, rargs *restoreArgs) []config.ExtensionRows {
	var out []config.ExtensionRows
	for _, e := range data.entries {
		condition, ok := data.extensionRows[tablekey.In(e.Database, e.Table)]
		if !ok || rargs.Tables.Active() && !rargs.Tables.Keep(tableNames("", e.Table, rargs.DatabaseType)...) {
			continue
		}
		t := config.ExtensionRows{Database: e.Database, Table: e.Table, Condition: condition}
		if rargs.Database != "" {
			t.Database = rargs.Database
		}
		out = append(out, t)
	}
	return out
}

// afterLoadTimeout bounds the work that puts the destination back after a
// load, which must also run when the load itself was interrupted.
const afterLoadTimeout = 2 * time.Minute

// prepareLoad has the backend prepare the destination for the load. The
// function it returns undoes that, and has to be called however the load
// ends, with its error; it returns the error of both.
func prepareLoad(ctx context.Context, guard dumper.LoadGuard, cfg *config.Config, tables []dumper.TableRef) (func(error) error, error) {
	after, err := guard.BeforeLoad(ctx, cfg, tables)
	if err != nil {
		return nil, fmt.Errorf("prepare the destination for loading: %w", err)
	}
	return func(err error) error {
		if after == nil {
			return err
		}
		// The load's own context may be cancelled by now (an interrupt).
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), afterLoadTimeout)
		defer cancel()
		aerr := after(actx)
		if err != nil && aerr != nil {
			return fmt.Errorf("%w\nalso: %v", err, aerr)
		}
		return errors.Join(err, aerr)
	}, nil
}

func restoreData(ctx context.Context, d dumper.Dumper, cfg *config.Config, files *dumpFiles, rargs *restoreArgs) (err error) {
	zipPath := rargs.lastData()
	data, err := files.nativeData(rargs.DataPath, rargs.Increments)
	if err != nil {
		return err
	}
	entries, archiveColumns := data.entries, data.columns
	// Keyed by the database each entry is loaded into, which
	// --database may have changed.
	cfg.DumpColumns = map[string][]config.Column{}
	archiveDB := make([]string, len(entries))
	for i, e := range entries {
		archiveDB[i] = e.Database
	}
	if err := retargetEntries(entries, rargs.Database, zipPath); err != nil {
		return err
	}
	for i, e := range entries {
		if cols, ok := archiveColumns[tablekey.In(archiveDB[i], e.Table)]; ok {
			cfg.DumpColumns[tablekey.In(e.Database, e.Table)] = cols
		}
	}
	// The whole archive, before --include-table/--exclude-table: the
	// load guard below goes by what the archive holds, not by what this
	// run loads. A view whose target's rows are in the archive stays
	// detached while its source is loaded, also when the target itself
	// is left out of this run -- so loading one table changes that table
	// only, and the target can be loaded from the archive later without
	// doubling.
	archive := entries
	if entries, err = filterNativeEntries(entries, cfg.Tables, cfg.DatabaseType, zipPath, len(files.large) > 0); err != nil {
		return err
	}

	left := func(e nativeEntry) bool {
		return slices.Contains(files.leaveOut, dumper.TableRef{Database: e.Database, Table: e.Table})
	}
	archive, entries = slices.DeleteFunc(slices.Clone(archive), left), slices.DeleteFunc(entries, left)
	if len(archive) == 0 && len(files.large) > 0 {
		return nil // a database without a table
	}

	guard, guarded := d.(dumper.LoadGuard)
	if guarded {
		if err := guard.PutBack(ctx, cfg); err != nil {
			return err
		}
	}
	if rc, ok := d.(dumper.RowChecker); ok && !rargs.Append {
		if err := checkTablesEmpty(ctx, rc, cfg, untouched(cfg, tableRefs(entries))); err != nil {
			return err
		}
	}

	if guarded {
		after, gerr := prepareLoad(ctx, guard, cfg, tableRefs(archive))
		if gerr != nil {
			return gerr
		}
		defer func() { err = after(err) }()
	}

	var replaced []dumper.TableRef
	for _, e := range entries {
		if slices.ContainsFunc(e.steps, func(s nativeStep) bool { return len(s.drop) > 0 }) {
			replaced = append(replaced, dumper.TableRef{Database: e.Database, Table: e.Table})
		}
	}
	if pd, ok := d.(dumper.PartitionDropper); ok && len(replaced) > 0 {
		if err := pd.MayDropPartitions(ctx, cfg, replaced); err != nil {
			return err
		}
	}

	if n := len(rargs.Increments); n > 0 {
		fmt.Fprintf(safe.Stderr, "loading %d table(s) from %s and %d increment(s), the last one written at %s...\n", len(entries), rargs.DataPath, n, data.moment())
	} else {
		fmt.Fprintf(safe.Stderr, "loading %d table(s) from %s...\n", len(entries), zipPath)
	}
	start := time.Now()
	for _, e := range entries {
		if skip, err := beginTable(ctx, d, cfg, e.Database, e.Table); err != nil {
			return err
		} else if skip {
			continue
		}
		fmt.Fprintf(safe.Stderr, "loading %s.%s...", e.Database, e.Table)
		fStart := time.Now()
		cfg.Report.Begin(e.Database, e.Table)
		for _, s := range e.steps {
			err := dropReplaced(ctx, d, cfg, e, s.drop)
			if err == nil && s.file != nil {
				err = d.RestoreNative(ctx, cfg, e.Database, e.Table, s.file.Open)
			}
			if err != nil {
				fmt.Fprintln(safe.Stderr)
				return err // the backend's error already names the table
			}
		}
		cfg.Report.End(e.Database, e.Table, e.size())
		if err := endTable(ctx, d, cfg, e.Database, e.Table, -1); err != nil {
			fmt.Fprintln(safe.Stderr)
			return err
		}
		fmt.Fprintf(safe.Stderr, " done in %s\n", time.Since(fStart).Round(time.Millisecond))
	}
	fmt.Fprintf(safe.Stderr, "done in %s\n", time.Since(start).Round(time.Millisecond))
	return nil
}

// dropReplaced drops the partitions an increment replaces from a table
// this restore is loading.
func dropReplaced(ctx context.Context, d dumper.Dumper, cfg *config.Config, e nativeEntry, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	pd, ok := d.(dumper.PartitionDropper)
	if !ok {
		return exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s.%s: the increment holds partitions, which %s cannot replace", e.Database, e.Table, cfg.DatabaseType))
	}
	return pd.DropPartitions(ctx, cfg, e.Database, e.Table, ids)
}

// tableNames is the spellings of a table's name that --include-table and
// --exclude-table are matched against. A Postgres table is known as
// "schema.table" and can also be named by "table" alone. Without a
// schemaName, table is its key.
func tableNames(schemaName, table string, engine config.DatabaseType) []string {
	if engine == config.Postgres {
		if schemaName == "" {
			if strings.Contains(table, ".") {
				schemaName, table = tablekey.SplitPostgres(table)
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
// that matches no entry is an error, before anything is loaded. large says
// that there are large objects to load as well.
func filterNativeEntries(entries []nativeEntry, f *tablefilter.Filter, engine config.DatabaseType, zipPath string, large bool) ([]nativeEntry, error) {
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
		fmt.Fprintf(safe.Stderr, "left out by --include-table/--exclude-table (%d): %s\n", len(left), strings.Join(left, ", "))
	}
	if len(kept) == 0 && !large {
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
		fmt.Fprintf(safe.Stderr, "left out by --include-table/--exclude-table (%d): %s\n", len(left), strings.Join(left, ", "))
	}
	db.Tables = kept
	return nil
}

// checkFormatVersions refuses a restore if any of its files has a format
// version this dbdr does not know. It reads only each file's stamp: the
// .dbschema's two fields, the native archive's zip comment, and the
// header of every .dbdata file the restore would load. Those files are
// located here, once, for everything that follows, and the names of their
// tables are checked against what the engine can hold.
func (fs *dumpFiles) checkFormatVersions(schemaPath, dataPath string, f *tablefilter.Filter, engine config.DatabaseType) error {
	var db *schema.Database
	if isPortableSchema(schemaPath) {
		var err error
		if db, err = fs.loadPortableSchema(schemaPath); err != nil {
			return err
		}
	}
	switch {
	case dataPath == "":
		return fs.checkNamesFor(engine, "", db, f)
	case isPortableData(dataPath):
		var err error
		if fs.rows, err = fs.locatePortableData(dataPath, db, f); err != nil {
			return err
		}
		return fs.checkNamesFor(engine, dataPath, db, f)
	default:
		zr, err := fs.openZip(dataPath)
		if err != nil {
			return err
		}
		version, writer := formatver.ParseNativeComment(zr.Comment)
		return formatver.Check(dataPath, version, writer)
	}
}

// openZip opens a native archive.
func (fs *dumpFiles) openZip(path string) (*zip.Reader, error) {
	d, err := fs.get(path)
	if err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(d, d.size)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return zr, nil
}

func (fs *dumpFiles) checkPortableDataVersion(path string) (int, error) {
	d, err := fs.get(path)
	if err != nil {
		return 0, err
	}
	version, writer, err := portable.NewReader(d.reader()).Header()
	if errors.Is(err, io.EOF) {
		return 0, fmt.Errorf("%s is empty", path)
	}
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	return version, formatver.Check(path, version, writer)
}

// loadPortableSchema reads a .dbschema file (the engine-neutral JSON IR
// produced by `dbdr -so -fmt=portable`) into memory.
func (fs *dumpFiles) loadPortableSchema(path string) (*schema.Database, error) {
	raw, err := fs.readAll(path)
	if err != nil {
		return nil, err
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

// restorePortableData loads every .dbdata file of the dump (see
// locatePortableData) via the destination backend's own
// bulk-insert API (LoadPortableData) -- not SQL text. A large table's
// data lives in its own "<base>_<table>.dbdata" alongside the grouped
// file --data itself names, so a single dbdr.DumpPortableData
// invocation can produce several files that all need loading here.
func restorePortableData(ctx context.Context, d dumper.Dumper, cfg *config.Config, fs *dumpFiles, rargs *restoreArgs) (err error) {
	guard, guarded := d.(dumper.LoadGuard)
	if guarded {
		if err := guard.PutBack(ctx, cfg); err != nil {
			return err
		}
	}
	if rc, ok := d.(dumper.RowChecker); ok && !rargs.Append {
		tables, err := fs.portableLoads(cfg, rargs.DataPath)
		if err != nil {
			return err
		}
		if err := checkTablesEmpty(ctx, rc, cfg, untouched(cfg, tables)); err != nil {
			return err
		}
	}
	if guarded {
		left := func(t dumper.TableRef) bool { return slices.Contains(fs.leaveOut, t) }
		after, perr := prepareLoad(ctx, guard, cfg, slices.DeleteFunc(slices.Clone(fs.tables), left))
		if perr != nil {
			return perr
		}
		defer func() { err = after(err) }()
		if before := cfg.BeforeTable; len(fs.leaveOut) > 0 {
			defer func() { cfg.BeforeTable = before }()
			cfg.BeforeTable = func(ctx context.Context, table string) (bool, error) {
				if left(dumper.TableRef{Database: cfg.Database, Table: table}) {
					return true, nil
				}
				if before == nil {
					return false, nil
				}
				return before(ctx, table)
			}
		}
	}
	fmt.Fprintf(safe.Stderr, "loading portable data (%d file(s)) for database %q...\n", len(fs.rows), cfg.Database)
	start := time.Now()
	for _, path := range fs.rows {
		if err := loadOnePortableDataFile(ctx, d, cfg, fs, path); err != nil {
			return err
		}
	}
	fmt.Fprintf(safe.Stderr, "done in %s\n", time.Since(start).Round(time.Millisecond))
	return nil
}

func loadOnePortableDataFile(ctx context.Context, d dumper.Dumper, cfg *config.Config, fs *dumpFiles, path string) error {
	f, err := fs.get(path)
	if err != nil {
		return err
	}

	fmt.Fprintf(safe.Stderr, "  %s...\n", path)
	if err := d.LoadPortableData(ctx, cfg, f.reader()); err != nil {
		return fmt.Errorf("load %s: %w", path, err)
	}
	return nil
}

// discoverPortableDataFiles finds, by name alone, every .dbdata file
// DumpPortableData may have written for one database dump: the grouped
// file at dataPath itself (small tables' rows all in one file, per DumpPortableData's
// doc) plus, for any table that was too large to fit in that group, its
// own "<base>_<table>.dbdata" alongside it. When tables (the parsed
// --schema's table list) is available, each expected per-table path is
// checked directly; otherwise (a --data-only restore with no --schema)
// the same directory is globbed by naming convention instead.
//
// If dataPath is an encrypted file's name (.enc), so are the others: a
// plain file beside them is not taken for one of the dump's.
func discoverPortableDataFiles(dataPath string, tables []schema.Table) ([]string, error) {
	enc := ""
	if name := plainName(dataPath); name != dataPath {
		dataPath, enc = name, envelope.Ext
	}
	base := strings.TrimSuffix(dataPath, filepath.Ext(dataPath)) + ".dbdata"

	var files []string
	if ok, err := store.Exists(base + enc); err != nil {
		return nil, err
	} else if ok {
		files = append(files, base+enc)
	}

	there := func(p string) bool { ok, _ := store.Exists(p); return ok }
	var matches []string
	if len(tables) == 0 || store.IsRemote(base) {
		var err error
		if matches, err = store.List(strings.TrimSuffix(base, ".dbdata")+"_", ".dbdata"+enc); err != nil {
			return nil, err
		}
		// One listing of a bucket, not a request for every table.
		there = func(p string) bool { return slices.Contains(matches, p) }
	}
	if len(tables) > 0 {
		for _, t := range tables {
			for _, p := range tableFiles(base+enc, t) {
				if there(p) && !slices.Contains(files, p) {
					files = append(files, p)
				}
			}
		}
		return files, nil
	}
	for _, m := range matches {
		if m != base+enc {
			files = append(files, m)
		}
	}
	return files, nil
}

type nativeEntry struct {
	Database string
	Table    string // its key (package tablekey)
	steps    []nativeStep
}

// entryDatabase takes the database off the name of an archive's entry.
// Up to formatver.OwnTableViews the name is as it is.
func entryDatabase(entry string, version int) (database, rest string, ok bool) {
	if version >= formatver.EscapedNames {
		return tablekey.SplitDatabase(entry)
	}
	return strings.Cut(entry, "/")
}

// archiveKey is the key of a table that an archive of this version names
// so.
func (fs *dumpFiles) archiveKey(name string, version int) string {
	if fs.engine != config.Postgres || version >= formatver.EscapedNames {
		return name
	}
	return tablekey.FromPlain(name)
}

// nativeColumnsFromZip reads the column lists that a native archive records
// (one <database>/columns.json per database), keyed by tablekey.In, and the
// conditions of the tables that an extension registers. An archive without
// any is from a dbdr that recorded none, or from ClickHouse.
func (fs *dumpFiles) nativeColumnsFromZip(zr *zip.Reader) (columns map[string][]config.Column, extensionRows map[string]string, err error) {
	version, _ := formatver.ParseNativeComment(zr.Comment)
	columns, extensionRows = map[string][]config.Column{}, map[string]string{}
	for _, f := range zr.File {
		database, rest, ok := entryDatabase(f.Name, version)
		if !ok || rest != config.NativeColumnsEntry {
			continue
		}
		r, err := f.Open()
		if err != nil {
			return nil, nil, fmt.Errorf("open %s: %w", f.Name, err)
		}
		var cf config.NativeColumnsFile
		err = json.NewDecoder(io.LimitReader(r, 64<<20)).Decode(&cf)
		r.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", f.Name, err)
		}
		if cf.Version != 1 {
			return nil, nil, fmt.Errorf("%s has version %d, and this dbdr reads version 1; use a newer dbdr", f.Name, cf.Version)
		}
		for table, cols := range cf.Tables {
			columns[tablekey.In(database, fs.archiveKey(table, version))] = cols
		}
		for table, condition := range cf.ExtensionRows {
			extensionRows[tablekey.In(database, fs.archiveKey(table, version))] = condition
		}
	}
	return columns, extensionRows, nil
}

// nativeEntriesFromZip finds every <database>/<table>.native entry in a
// zip archive produced by `dbdr -do -fmt=native` (DumpNative writes
// each dumpable table as one such entry, DEFLATE-compressed or stored
// raw depending on --compress; zip.File.Open transparently decompresses
// either way).
func (fs *dumpFiles) nativeEntriesFromZip(zr *zip.Reader) []nativeEntry {
	version, _ := formatver.ParseNativeComment(zr.Comment)
	var entries []nativeEntry
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		database, rest, ok := entryDatabase(f.Name, version)
		if !ok {
			continue
		}
		table, ok := strings.CutSuffix(rest, ".native")
		if !ok {
			continue
		}
		entries = append(entries, nativeEntry{Database: database, Table: fs.archiveKey(table, version), steps: []nativeStep{{file: f}}})
	}
	return entries
}

// readSQLFile reads a same-engine schema file and cuts it into
// statements (see splitSQL).
func (fs *dumpFiles) readSQLFile(path string, engine config.DatabaseType) (*sqlFile, error) {
	raw, err := fs.readAll(path)
	if err != nil {
		return nil, err
	}
	dialect := clickhouseDialect
	if engine == config.Postgres {
		dialect = postgresDialect
	}
	return splitSQL(string(raw), dialect), nil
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
	var increments []string
	fs.Func("increment", "An increment (a dump made with --base) to apply on top of --data; repeat it for each one, in order", func(s string) error {
		increments = append(increments, s)
		return nil
	})
	var resumeFile string
	fs.StringVar(&resumeFile, "resume", "", "Keep the state of the restore in this file, and go on from it if it is there")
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

	limits := limit.RegisterFlags(fs)
	storage := store.RegisterFlags(fs, false)
	tableFilter := config.RegisterTableFilterFlags(fs)
	largeObjects := config.RegisterLargeObjectsFlag(fs)
	loadKey := config.RegisterDecryptKeyFlag(fs)

	var appendRows bool
	fs.BoolVar(&appendRows, "append", false, "Load a native or portable --data into tables that already hold rows (refused without this)")

	var section string
	fs.StringVar(&section, "section", "", "postgres: apply only this part of --schema: pre-data (what rows need) or post-data (indexes, foreign keys, triggers, policies, owners, grants)")
	var noOwner, noPrivileges, noACL, fireTriggers bool
	fs.BoolVar(&noOwner, "no-owner", false, "postgres: leave out the schema file's ALTER ... OWNER TO statements; the login that restores owns everything")
	fs.BoolVar(&noPrivileges, "no-privileges", false, "postgres: leave out the schema file's GRANT and REVOKE statements")
	fs.BoolVar(&noACL, "no-acl", false, "Alias for --no-privileges")
	fs.BoolVar(&fireTriggers, "fire-triggers", false, "postgres: load rows with the destination tables' triggers firing (by default they are switched off for the load)")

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
		ResumeFile:   resumeFile,
		Increments:   increments,
		Section:      section,
		NoOwner:      noOwner,
		NoPrivileges: noPrivileges || noACL,
		FireTriggers: fireTriggers,
	}
	if section != "" && section != sectionPreData && section != sectionPostData {
		return nil, fmt.Errorf("--section must be %s or %s, got %q", sectionPreData, sectionPostData, section)
	}
	if ra.DatabaseType != config.Postgres && (section != "" || noOwner || ra.NoPrivileges || fireTriggers) {
		return nil, fmt.Errorf("--section, --no-owner, --no-privileges and --fire-triggers are for --engine=postgres")
	}
	var lerr error
	if ra.Limits, lerr = limits(); lerr != nil {
		return nil, lerr
	}
	if lerr = config.CheckLimits(ra.DatabaseType, ra.Limits); lerr != nil {
		return nil, lerr
	}
	tables, terr := tableFilter()
	if terr != nil {
		return nil, terr
	}
	ra.Tables = tables
	if ra.LargeObjects, lerr = largeObjects(); lerr != nil {
		return nil, lerr
	}
	if ra.LargeObjects != "" && (ra.DatabaseType != config.Postgres || ra.DataPath == "" || isPortableData(ra.DataPath)) {
		return nil, fmt.Errorf("--large-objects is for --engine=postgres and a native archive as --data")
	}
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

	if ra.Key, err = loadKey(); err != nil {
		return nil, err
	}

	if ra.ResumeFile != "" {
		switch {
		case ra.Append:
			return nil, fmt.Errorf("--resume and --append do not go together: a table that held rows before cannot be loaded a second time")
		case ra.DryRun:
			return nil, fmt.Errorf("--resume and --dry-run do not go together: a dry run changes nothing that could be continued")
		case store.IsRemote(ra.ResumeFile):
			return nil, fmt.Errorf("--resume names a local file")
		}
	}

	if ra.Username == "" {
		return nil, fmt.Errorf("--username (or -un) is required")
	}
	if ra.SchemaPath == "" && ra.DataPath == "" {
		return nil, fmt.Errorf("pass --schema and/or --data")
	}
	if ra.DataPath != "" && !strings.HasSuffix(plainName(ra.DataPath), ".zip") && !isPortableData(ra.DataPath) {
		return nil, fmt.Errorf("--data must be a .zip (dbdr -only=data -fmt=native) or .dbdata (dbdr -only=data -fmt=portable) file, or one of these encrypted (.enc), got %q", ra.DataPath)
	}
	if len(ra.Increments) > 0 {
		if ra.DataPath == "" || isPortableData(ra.DataPath) {
			return nil, fmt.Errorf("--increment needs the full dump the chain begins with, a .zip, as --data")
		}
		if ra.Append {
			return nil, fmt.Errorf("--increment and --append do not go together: an increment replaces partitions, and rows that were there before would go with them")
		}
		for _, p := range ra.Increments {
			if !strings.HasSuffix(plainName(p), ".zip") {
				return nil, fmt.Errorf("--increment must be a .zip that a dump with --base wrote, or one encrypted (.enc), got %q", p)
			}
		}
	}
	if ra.S3, err = storage(append([]string{ra.SchemaPath, ra.DataPath}, ra.Increments...)...); err != nil {
		return nil, err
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
	fmt.Fprintf(safe.Stderr, `dbdr restore - load a schema and/or data dump back into a database.
Accepts either a same-engine dump (schema.sql + .zip, from -fmt=native) or
an engine-neutral portable dump (.dbschema + .dbdata, from -fmt=portable) --
--engine/-e chooses the destination for a portable restore, and doesn't
need to match whatever engine the dump was taken from.

A portable dump's --data may be more than one file: DumpPortableData groups
small tables into one file at the given path and splits any table over
--fetch-batch-size into its own "<base>_<table>.dbdata" alongside it. Point
--data at the base path (or the grouped file itself) and the per-table files
beside it are found and loaded -- nothing else to pass. If one is missing,
the restore stops before it connects, with exit status 6. It goes by the
dump's manifest (keep it beside the files), or else by the tables of --schema;
with neither it cannot tell, and says so.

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
  --tls-cert, --tls-key    PEM files of a certificate and its private key, to show a server
                           that asks its clients for one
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
  --large-objects          Postgres: load all or none of the large objects in --data.
                           By default all, or none with --include-table. Each gets its
                           own number back. If one is taken in the database, nothing
                           is loaded, also with --append
  --decrypt-key            Private key, a PEM file readable by its owner only, for a
                           dump made with --encrypt-to (files named .enc). Every
                           file is checked from start to end before the server is
                           connected to: a wrong key, or a file that was altered
                           or cut short, ends the restore there with exit status
                           6. Nothing plain is written to disk. With this flag a
                           plain file is refused
  --dry-run                Connect, change nothing, and report whether the restore
                           could run: the login, the grants it needs, the source
                           and destination versions, the size to load against the
                           server's free disk (ClickHouse), and whether the tables
                           to load are empty. Exit status 4 if any check fails
  --increment              An increment (a dump made with --base) to apply on top of
                           the full dump in --data. Repeat it for each one, in the
                           order they were made; a chain that lacks one is refused.
                           --schema is then the last increment's
  --resume                 Keep the state of the restore in this local file. If the
                           restore is interrupted, run the same command again: it
                           skips what was applied and the tables that were loaded,
                           empties the one it was loading, and goes on. The file is
                           deleted at the end. Every table must be empty at first
  --result-json            Write one JSON result of the run to this file ("-" for
                           stdout): outcome, exit code, error class and message,
                           tables, files. Exit codes are listed in dbdr --help
  --append                 Add to rows that are meant to be in the tables. Without
                           it a restore of data, native or portable, stops before
                           loading anything if a table it loads holds rows or
                           something else is writing to one. To repeat a load that
                           failed, TRUNCATE the tables instead. With --append, a
                           table that held rows is never retried after a network
                           error
  --section                Postgres: apply only this part of a schema.sql. pre-data is
                           what rows need (types, functions, tables); post-data is
                           the rest (indexes, foreign keys, triggers, policies,
                           owners, grants), for after the rows are loaded. Without
                           it a restore applies the first, loads --data, and applies
                           the second
  --no-owner               Postgres: leave out the ALTER ... OWNER TO statements; the
                           login that restores owns everything, large objects too
  --no-privileges, --no-acl
                           Postgres: leave out the GRANT and REVOKE statements,
                           and the privileges on large objects
  --fire-triggers          Postgres: load rows with the destination tables' triggers
                           firing. By default they are switched off for the load,
                           which takes the table's owner or a superuser
  --fetch-retries          Retry attempts per table on a network error (default 5).
                           A native load is retried only when the table was empty
                           before it, and is emptied again first
  --s3-endpoint, --s3-region, --s3-path-style, --s3-allow-http
                           --schema and --data may be s3://<bucket>/<key>; see
                           dbdr --help. Nothing is copied to disk
  --max-threads            Threads the server may use for one query; on Postgres, that
                           many processes counting parallel workers
  --max-memory             ClickHouse: memory one query may use, e.g. 500MiB; the
                           server fails a query that needs more
  --max-rate               Bytes per second to exchange with the server, e.g. 20MB,
                           over all connections together (at least 256KiB)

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

  # An encrypted dump
  dbdr restore -un=default --decrypt-key=backup.key \
    --schema=schema.sql.enc --data=native_dump.zip.enc

  # From a bucket
  dbdr restore -un=default --s3-region=eu-west-1 \
    --schema=s3://backups/shop/schema.sql --data=s3://backups/shop/data.zip

  # Portable data-only restore (--database required, no --schema given)
  dbdr restore -e=postgres -un=postgres -db=analytics --data=talk.dbdata
`)
}
