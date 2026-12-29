// Command dbdr connects to a database, introspects its schema, and
// writes a dependency-ordered .sql dump (schema + optionally data).
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/store"

	_ "github.com/littlebitlabs/dbdr/internal/dumper/clickhouse"
	_ "github.com/littlebitlabs/dbdr/internal/dumper/mysql"
	_ "github.com/littlebitlabs/dbdr/internal/dumper/postgres"
)

func main() {
	formatver.Writer = buildVersion()
	args := os.Args[1:]
	started := time.Now()
	outcome.resultToStdout = resultPathFromArgs(args) == "-"
	err := run(args)
	if errors.Is(err, flag.ErrHelp) {
		os.Exit(0)
	}
	if err != nil {
		fmt.Fprintf(safe.Stderr, "dbdr: %v\n", err)
	}
	code := exitcode.Code(exitcode.Of(err))
	if path := resultPathFromArgs(args); path != "" {
		if werr := writeResult(path, buildResult(args, started, time.Now(), err)); werr != nil {
			fmt.Fprintf(safe.Stderr, "dbdr: %v\n", werr)
			if code == 0 {
				code = exitcode.Code(exitcode.Other)
			}
		}
	}
	os.Exit(code)
}

func run(args []string) (err error) {
	if len(args) > 0 && (args[0] == "--version" || args[0] == "-version" || args[0] == "-v") {
		fmt.Println(versionString())
		return nil
	}
	if len(args) > 0 && args[0] == "restore" {
		return runRestore(args[1:])
	}
	if len(args) > 0 && args[0] == "verify" {
		return runVerify(args[1:])
	}
	if len(args) > 0 && args[0] == "decrypt" {
		return runDecrypt(args[1:])
	}
	if len(args) > 0 && args[0] == "list-databases" {
		return runListDatabases(args[1:])
	}

	outcome.command, outcome.rowsCounted = "dump", true
	cfg, err := config.Parse(args)
	if err != nil {
		return usageError(err)
	}

	d, err := dumper.New(cfg.DatabaseType)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	if cfg.S3 != nil || cfg.ResumeFile != "" {
		ctx, cancel = interruptible()
	}
	defer cancel()
	s3, err := useStorage(ctx, cfg.S3)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = endFailedDump(cfg, err)
		}
	}()

	fmt.Fprintf(safe.Stderr, "connecting to %s at %s:%d as %q...\n", cfg.DatabaseType, cfg.Hostname, cfg.Port, cfg.Username)
	if err := d.Connect(ctx, cfg); err != nil {
		return exitcode.Wrap(exitcode.Connect, err)
	}
	defer d.Close()

	if cfg.AllDatabases {
		names, err := d.ListDatabases(ctx)
		if err != nil {
			return fmt.Errorf("resolve --database=all: %w", err)
		}
		if len(names) == 0 {
			return fmt.Errorf("--database=all: no databases found on the server")
		}
		cfg.Databases = names
		fmt.Fprintf(safe.Stderr, "--database=all resolved to %d database(s): %s\n", len(names), strings.Join(names, ", "))
	}

	// The record of this run, written beside its files as the manifest
	// once every file is complete (issue #21).
	rep := &report.Run{
		DbdrVersion:   buildVersion(),
		Engine:        string(cfg.DatabaseType),
		Format:        string(cfg.Format),
		FormatVersion: formatver.Current,
		Started:       time.Now().UTC(),
	}
	rep.EncryptedTo(cfg.EncryptTo)
	if err := startRecord(cfg, rep); err != nil {
		return err
	}
	if cfg.DryRun {
		return dryRunDump(ctx, d, cfg, s3)
	}
	if s3 != nil {
		setPartSize(ctx, s3, d, cfg)
	}
	switch {
	case cfg.SchemaOnly:
		rep.Only = "schema"
	case cfg.DataOnly:
		rep.Only = "data"
	}
	if tp, ok := d.(dumper.TableProfiler); ok {
		if v, err := tp.ServerVersion(ctx); err == nil {
			rep.ServerVersion = v
		}
	}
	for _, dbName := range cfg.Databases {
		rep.StartDatabase(dbName)
	}
	if rep.Base != nil {
		fmt.Fprintf(safe.Stderr, "making an increment on top of %s\n", cfg.BaseFile)
	}
	if rep.Encryption != nil {
		fmt.Fprintf(safe.Stderr, "encrypting to key %s\n", strings.Join(rep.Encryption.KeyIDs, ", "))
	}
	if cfg.ResumeFile != "" {
		if rep, err = resumeDump(ctx, cfg, d, rep); err != nil {
			return err
		}
	}
	cfg.Report = rep
	outcome.rep = rep

	if !cfg.Resume.Whole() {
		if err := dumpAll(ctx, d, cfg); err != nil {
			return err
		}
	}
	if err := cfg.Resume.AllWritten(); err != nil {
		return err
	}

	// Until here no object is under its name.
	if err := store.Commit(); err != nil {
		return err
	}
	manifestPath := manifestPathFor(cfg)
	if err := rep.Finish(manifestPath, time.Now().UTC()); err != nil {
		return err
	}
	outcome.manifest = manifestPath
	fmt.Fprintf(safe.Stderr, "manifest -> %s\n", manifestPath)
	if cfg.Resume != nil {
		cfg.Resume.Succeed()
		warnNotOneMoment(safe.Stderr, rep)
	}
	return nil
}

// usageError marks err as a command line that cannot be run. Asking for
// help is not an error and stays what it is.
func usageError(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	return exitcode.Wrap(exitcode.Usage, err)
}

// manifestPathFor names the manifest after --output, with the extension
// the format gives the file if --output has none. It is one manifest
// per run: a run of several databases lists the files of all of them.
// The extension a compressed SQL dump gets (.gz, .zip) and the one an
// encrypted file gets (.enc) are not part of the manifest's name.
func manifestPathFor(cfg *config.Config) string {
	base := cfg.Output
	switch {
	case cfg.Format == config.FormatNative:
		base = ensureExt(base, ".zip")
	case cfg.Format == config.FormatPortable && cfg.DataOnly:
		base = ensureExt(base, ".dbdata")
	}
	return base + report.ManifestSuffix
}

func dumpAll(ctx context.Context, d dumper.Dumper, cfg *config.Config) error {
	if cfg.Format == config.FormatPortable {
		return dumpPortable(ctx, d, cfg)
	}

	if cfg.Format == config.FormatNative {
		return dumpNative(ctx, d, cfg)
	}

	// A single database means "everything in one output file" -- the
	// loop is a no-op wrapper for this case, which keeps its exact
	// original (non-suffixed) output naming. Multiple databases always
	// split one file per database.
	if len(cfg.Databases) == 1 {
		return dumpCombined(ctx, d, cfg)
	}
	return dumpSplit(ctx, d, cfg)
}

// profileTables has the server compute a checksum of every table of
// cfg.Database that this run dumped, for the manifest
// (--manifest-checksums). It runs when the database's files are complete
// and before the next database is started: on Postgres that is still
// inside the dump's snapshot, so the profile is of exactly the rows the
// dump holds, and a row count that differs from the one the dump
// recorded means the files are not what the server sent. That is an
// error. ClickHouse has no snapshot, so there the profile is of the
// moment it is taken and the two counts are not compared.
func profileTables(ctx context.Context, d dumper.Dumper, cfg *config.Config) error {
	// A dump that can be resumed has it done after each table, while the
	// snapshot the table was read from is open for certain.
	if !cfg.ManifestChecksums || cfg.SchemaOnly || cfg.Resume != nil {
		return nil
	}
	for _, t := range cfg.Report.Tables(cfg.Database) {
		if err := profileTable(ctx, d, cfg, cfg.Database, t); err != nil {
			return err
		}
	}
	return nil
}

func profileTable(ctx context.Context, d dumper.Dumper, cfg *config.Config, database string, t report.Table) error {
	tp, ok := d.(dumper.TableProfiler)
	if !ok {
		return fmt.Errorf("--manifest-checksums is not supported for %s", cfg.DatabaseType)
	}
	rows, profiled := t.Profiled()
	var sum string
	if !profiled {
		var err error
		if rows, sum, err = tp.ProfileTable(ctx, cfg, database, t.Name, true); err != nil {
			return fmt.Errorf("--manifest-checksums: %s.%s: %w", database, t.Name, err)
		}
	}
	if cfg.DatabaseType == config.Postgres && t.RowsExact && rows != t.Rows {
		return fmt.Errorf("%s.%s: the dump holds %d rows, but the snapshot it was read from has %d. The dump is not complete; run it again",
			database, t.Name, t.Rows, rows)
	}
	if profiled {
		return nil
	}
	return cfg.Report.SetChecksum(database, t.Name, sum)
}

// dumpNative writes each database in cfg.Databases as a single Native-format
// zip archive (one <table>.native entry per table) via Dumper.DumpNative --
// one file per database, so it's always one thing to move around rather
// than a loose directory tree of per-table files.
func dumpNative(ctx context.Context, d dumper.Dumper, cfg *config.Config) error {
	overallStart := time.Now()
	totalEntries := 0

	base := ensureExt(cfg.Output, ".zip")

	if err := checkEntryNames(cfg); err != nil {
		return err
	}
	for _, dbName := range cfg.Databases {
		if skipFinished(cfg, dbName) {
			continue
		}
		cfg.Database = dbName
		zipPath := base
		if len(cfg.Databases) > 1 {
			zipPath = perDatabasePath(base, dbName)
		}
		if len(cfg.EncryptTo) > 0 {
			zipPath = ensureExt(zipPath, envelope.Ext)
		}

		// The schema first: on Postgres it opens the snapshot the data
		// is then read from, and it reads the sequence values, which
		// must not be older than the rows.
		if err := dumpSchemaBeside(ctx, d, cfg, dbName); err != nil {
			return err
		}

		fmt.Fprintf(safe.Stderr, "dumping database %q (native) -> %s...", dbName, zipPath)
		dbStart := time.Now()

		entries, err := d.DumpNative(ctx, zipPath, cfg)
		if err != nil {
			fmt.Fprintln(safe.Stderr)
			return fmt.Errorf("database %q: %w", dbName, err)
		}

		totalEntries += len(entries)
		fmt.Fprintf(safe.Stderr, " %d table(s) in %s\n", len(entries), time.Since(dbStart).Round(time.Millisecond))
		if wrote(cfg, zipPath) {
			cfg.Report.AddFile(zipPath)
		}
		if err := profileTables(ctx, d, cfg); err != nil {
			return err
		}
		if err := databaseDone(cfg, dbName); err != nil {
			return err
		}
	}

	fmt.Fprintf(safe.Stderr, "done in %s (%d table(s) total)\n", time.Since(overallStart).Round(time.Millisecond), totalEntries)
	return nil
}

// dumpSchemaBeside writes dbName's schema to --schema-output, if that
// was given: the file a data-only run would otherwise need a second run
// of dbdr for. For the native format it is a same-engine schema.sql, for
// the portable format a .dbschema. cfg.Database is already dbName.
func dumpSchemaBeside(ctx context.Context, d dumper.Dumper, cfg *config.Config, dbName string) error {
	if cfg.SchemaOutput == "" {
		return nil
	}
	path := cfg.SchemaOutput
	if len(cfg.Databases) > 1 {
		path = perDatabasePath(path, dbName)
	}

	schemaCfg := *cfg
	schemaCfg.SchemaOnly, schemaCfg.DataOnly = true, false

	wc, actualPath, err := openSchemaOutput(path, cfg)
	if err != nil {
		return fmt.Errorf("create schema file for database %q: %w", dbName, err)
	}
	bw := bufio.NewWriter(wc)

	fmt.Fprintf(safe.Stderr, "dumping database %q (schema) -> %s...", dbName, actualPath)
	start := time.Now()
	var dumpErr error
	if cfg.Format == config.FormatPortable {
		dumpErr = d.DumpPortableSchema(ctx, bw, &schemaCfg)
	} else {
		schemaCfg.Format = config.FormatSQL
		dumpErr = d.Dump(ctx, bw, &schemaCfg)
	}
	flushErr := bw.Flush()
	closeErr := wc.Close()
	discardOnFailure(actualPath, dumpErr, flushErr, closeErr)
	switch {
	case dumpErr != nil:
		fmt.Fprintln(safe.Stderr)
		return fmt.Errorf("database %q: %w", dbName, dumpErr)
	case flushErr != nil:
		return fmt.Errorf("flush schema file for database %q: %w", dbName, flushErr)
	case closeErr != nil:
		return fmt.Errorf("finalize schema file for database %q: %w", dbName, closeErr)
	}
	fmt.Fprintf(safe.Stderr, " done in %s\n", time.Since(start).Round(time.Millisecond))
	cfg.Report.AddFile(actualPath)
	return nil
}

func listDatabases(ctx context.Context, d dumper.Dumper) error {
	names, err := d.ListDatabases(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		fmt.Fprintln(safe.Stdout, safe.Line(name))
	}
	return nil
}

// checkEntryNames refuses a native dump of a database with a "/" in its
// name. An archive names its entries <database>/<table>.native, and a
// restore would take what is before the first "/" for the database.
func checkEntryNames(cfg *config.Config) error {
	for _, name := range cfg.Databases {
		if strings.Contains(name, "/") {
			return exitcode.Wrap(exitcode.Refused, fmt.Errorf("database %q has a \"/\" in its name, which a native archive cannot hold. Nothing was written. Dump it with --format=portable, or ClickHouse also with --format=sql", name))
		}
	}
	return nil
}

// dumpPortable writes each database in cfg.Databases as its own
// engine-neutral file(s) -- a JSON schema IR (--schema-only) or binary
// rows (--data-only), never both combined, since they're different
// container formats (see internal/schema and internal/portable). No
// destination engine is named anywhere in the output; that's chosen
// later, at restore time, via whichever -dt `dbdr restore` is given.
func dumpPortable(ctx context.Context, d dumper.Dumper, cfg *config.Config) error {
	if cfg.SchemaOnly {
		return dumpPortableSchema(ctx, d, cfg)
	}
	return dumpPortableData(ctx, d, cfg)
}

// dumpPortableSchema writes each database's schema as one small JSON IR
// file -- always a single file, regardless of database size.
func dumpPortableSchema(ctx context.Context, d dumper.Dumper, cfg *config.Config) error {
	overallStart := time.Now()
	base := cfg.Output

	for _, dbName := range cfg.Databases {
		cfg.Database = dbName
		path := base
		if len(cfg.Databases) > 1 {
			path = perDatabasePath(base, dbName)
		}

		wc, actualPath, err := openOutput(path, cfg.Compression, cfg.EncryptTo)
		if err != nil {
			return fmt.Errorf("create output file for database %q: %w", dbName, err)
		}
		bw := bufio.NewWriter(wc)

		fmt.Fprintf(safe.Stderr, "dumping database %q (portable) -> %s...", dbName, actualPath)
		dbStart := time.Now()

		dumpErr := d.DumpPortableSchema(ctx, bw, cfg)
		flushErr := bw.Flush()
		closeErr := wc.Close()
		discardOnFailure(actualPath, dumpErr, flushErr, closeErr)

		if dumpErr != nil {
			fmt.Fprintln(safe.Stderr)
			return fmt.Errorf("database %q: %w", dbName, dumpErr)
		}
		if flushErr != nil {
			return fmt.Errorf("flush output file for database %q: %w", dbName, flushErr)
		}
		if closeErr != nil {
			return fmt.Errorf("finalize output file for database %q: %w", dbName, closeErr)
		}

		fmt.Fprintf(safe.Stderr, " done in %s\n", time.Since(dbStart).Round(time.Millisecond))
		cfg.Report.AddFile(actualPath)
		if err := profileTables(ctx, d, cfg); err != nil {
			return err
		}
	}

	fmt.Fprintf(safe.Stderr, "done in %s\n", time.Since(overallStart).Round(time.Millisecond))
	return nil
}

// dumpPortableData writes each database's data as one or more binary-row
// files -- the backend itself decides file count (a small table's rows
// land in one grouped file per database, a large table gets its own
// alongside it; see DumpPortableData's doc), so unlike every other dump
// path here, file creation/compression happens inside the backend, not
// via openOutput.
func dumpPortableData(ctx context.Context, d dumper.Dumper, cfg *config.Config) error {
	overallStart := time.Now()
	totalFiles := 0
	base := cfg.Output
	if len(cfg.Databases) > 1 {
		for _, dbName := range cfg.Databases {
			cfg.PortableGroups = append(cfg.PortableGroups, compress.EnsureExt(perDatabasePath(base, dbName), ".dbdata"))
		}
	}

	for _, dbName := range cfg.Databases {
		if skipFinished(cfg, dbName) {
			continue
		}
		cfg.Database = dbName
		path := base
		if len(cfg.Databases) > 1 {
			path = perDatabasePath(base, dbName)
		}

		if err := dumpSchemaBeside(ctx, d, cfg, dbName); err != nil {
			return err
		}

		fmt.Fprintf(safe.Stderr, "dumping database %q (portable) -> %s...\n", dbName, path)
		dbStart := time.Now()

		written, err := d.DumpPortableData(ctx, path, cfg)
		if err != nil {
			return fmt.Errorf("database %q: %w", dbName, err)
		}

		totalFiles += len(written)
		fmt.Fprintf(safe.Stderr, "  %d file(s) in %s\n", len(written), time.Since(dbStart).Round(time.Millisecond))
		for _, w := range written {
			cfg.Report.AddFile(w)
		}
		if err := profileTables(ctx, d, cfg); err != nil {
			return err
		}
		if err := databaseDone(cfg, dbName); err != nil {
			return err
		}
	}

	fmt.Fprintf(safe.Stderr, "done in %s (%d file(s) total)\n", time.Since(overallStart).Round(time.Millisecond), totalFiles)
	return nil
}

// dumpCombined writes cfg.Databases' single database into one output file.
// Multiple databases always go through dumpSplit instead -- see run().
func dumpCombined(ctx context.Context, d dumper.Dumper, cfg *config.Config) error {
	wc, actualPath, err := openOutput(cfg.Output, cfg.Compression, cfg.EncryptTo)
	if err != nil {
		return fmt.Errorf("create output file: %w", err)
	}
	bw := bufio.NewWriter(wc)

	fmt.Fprintf(safe.Stderr, "dumping database %q -> %s...", cfg.Databases[0], actualPath)
	dbStart := time.Now()
	cfg.Database = cfg.Databases[0]
	dumpErr := d.Dump(ctx, bw, cfg)
	if dumpErr != nil {
		fmt.Fprintln(safe.Stderr)
	}

	flushErr := bw.Flush()
	closeErr := wc.Close()
	discardOnFailure(actualPath, dumpErr, flushErr, closeErr)

	if dumpErr != nil {
		return dumpErr
	}
	if flushErr != nil {
		return fmt.Errorf("flush output file: %w", flushErr)
	}
	if closeErr != nil {
		return fmt.Errorf("finalize output file: %w", closeErr)
	}

	fmt.Fprintf(safe.Stderr, " done in %s\n", time.Since(dbStart).Round(time.Millisecond))
	cfg.Report.AddFile(actualPath)
	return profileTables(ctx, d, cfg)
}

// dumpSplit writes each database in cfg.Databases to its own output file.
func dumpSplit(ctx context.Context, d dumper.Dumper, cfg *config.Config) error {
	overallStart := time.Now()

	for _, dbName := range cfg.Databases {
		cfg.Database = dbName
		path := perDatabasePath(cfg.Output, dbName)

		wc, actualPath, err := openOutput(path, cfg.Compression, cfg.EncryptTo)
		if err != nil {
			return fmt.Errorf("create output file for database %q: %w", dbName, err)
		}
		bw := bufio.NewWriter(wc)

		fmt.Fprintf(safe.Stderr, "dumping database %q -> %s...", dbName, actualPath)
		dbStart := time.Now()
		dumpErr := d.Dump(ctx, bw, cfg)
		flushErr := bw.Flush()
		closeErr := wc.Close()
		discardOnFailure(actualPath, dumpErr, flushErr, closeErr)

		if dumpErr != nil {
			fmt.Fprintln(safe.Stderr)
			return fmt.Errorf("database %q: %w", dbName, dumpErr)
		}
		if flushErr != nil {
			fmt.Fprintln(safe.Stderr)
			return fmt.Errorf("flush output file for database %q: %w", dbName, flushErr)
		}
		if closeErr != nil {
			fmt.Fprintln(safe.Stderr)
			return fmt.Errorf("finalize output file for database %q: %w", dbName, closeErr)
		}

		fmt.Fprintf(safe.Stderr, " done in %s\n", time.Since(dbStart).Round(time.Millisecond))
		cfg.Report.AddFile(actualPath)
		if err := profileTables(ctx, d, cfg); err != nil {
			return err
		}
	}

	fmt.Fprintf(safe.Stderr, "done in %s\n", time.Since(overallStart).Round(time.Millisecond))
	return nil
}

// discardOnFailure removes the output file at path if any step of writing
// it failed. A truncated dump that still ends cleanly -- a gzip stream
// with a valid trailer, a SQL file whose last statement is complete --
// looks finished, and would restore part of a database without warning
// (bug 0001). The progress lines on stderr still show how far it got.
func discardOnFailure(path string, errs ...error) {
	for _, err := range errs {
		if err != nil {
			if rmErr := store.Remove(path); rmErr != nil {
				fmt.Fprintf(safe.Stderr, "warning: could not remove incomplete output %s: %v\n", path, rmErr)
			}
			return
		}
	}
}
