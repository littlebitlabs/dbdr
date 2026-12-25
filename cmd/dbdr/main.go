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

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/formatver"

	_ "github.com/littlebitlabs/dbdr/internal/dumper/clickhouse"
	_ "github.com/littlebitlabs/dbdr/internal/dumper/mysql"
	_ "github.com/littlebitlabs/dbdr/internal/dumper/postgres"
)

func main() {
	formatver.Writer = buildVersion()
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "dbdr: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 && (args[0] == "--version" || args[0] == "-version" || args[0] == "-v") {
		fmt.Println(versionString())
		return nil
	}
	if len(args) > 0 && args[0] == "restore" {
		return runRestore(args[1:])
	}
	if len(args) > 0 && args[0] == "list-databases" {
		return runListDatabases(args[1:])
	}

	cfg, err := config.Parse(args)
	if err != nil {
		return err
	}

	d, err := dumper.New(cfg.DatabaseType)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fmt.Fprintf(os.Stderr, "connecting to %s at %s:%d as %q...\n", cfg.DatabaseType, cfg.Hostname, cfg.Port, cfg.Username)
	if err := d.Connect(ctx, cfg); err != nil {
		return err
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
		fmt.Fprintf(os.Stderr, "--database=all resolved to %d database(s): %s\n", len(names), strings.Join(names, ", "))
	}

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

// dumpNative writes each database in cfg.Databases as a single Native-format
// zip archive (one <table>.native entry per table) via Dumper.DumpNative --
// one file per database, so it's always one thing to move around rather
// than a loose directory tree of per-table files.
func dumpNative(ctx context.Context, d dumper.Dumper, cfg *config.Config) error {
	overallStart := time.Now()
	totalEntries := 0

	base := ensureExt(cfg.Output, ".zip")

	for _, dbName := range cfg.Databases {
		cfg.Database = dbName
		zipPath := base
		if len(cfg.Databases) > 1 {
			zipPath = perDatabasePath(base, dbName)
		}

		// The schema first: on Postgres it opens the snapshot the data
		// is then read from, and it reads the sequence values, which
		// must not be older than the rows.
		if err := dumpSchemaBeside(ctx, d, cfg, dbName); err != nil {
			return err
		}

		fmt.Fprintf(os.Stderr, "dumping database %q (native) -> %s...", dbName, zipPath)
		dbStart := time.Now()

		entries, err := d.DumpNative(ctx, zipPath, cfg)
		if err != nil {
			fmt.Fprintln(os.Stderr)
			return fmt.Errorf("database %q: %w", dbName, err)
		}

		totalEntries += len(entries)
		fmt.Fprintf(os.Stderr, " %d table(s) in %s\n", len(entries), time.Since(dbStart).Round(time.Millisecond))
	}

	fmt.Fprintf(os.Stderr, "done in %s (%d table(s) total)\n", time.Since(overallStart).Round(time.Millisecond), totalEntries)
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

	wc, actualPath, err := openOutput(path, config.CompressionNone)
	if err != nil {
		return fmt.Errorf("create schema file for database %q: %w", dbName, err)
	}
	bw := bufio.NewWriter(wc)

	fmt.Fprintf(os.Stderr, "dumping database %q (schema) -> %s...", dbName, actualPath)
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
		fmt.Fprintln(os.Stderr)
		return fmt.Errorf("database %q: %w", dbName, dumpErr)
	case flushErr != nil:
		return fmt.Errorf("flush schema file for database %q: %w", dbName, flushErr)
	case closeErr != nil:
		return fmt.Errorf("finalize schema file for database %q: %w", dbName, closeErr)
	}
	fmt.Fprintf(os.Stderr, " done in %s\n", time.Since(start).Round(time.Millisecond))
	return nil
}

func listDatabases(ctx context.Context, d dumper.Dumper) error {
	names, err := d.ListDatabases(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		fmt.Println(name)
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

		wc, actualPath, err := openOutput(path, cfg.Compression)
		if err != nil {
			return fmt.Errorf("create output file for database %q: %w", dbName, err)
		}
		bw := bufio.NewWriter(wc)

		fmt.Fprintf(os.Stderr, "dumping database %q (portable) -> %s...", dbName, actualPath)
		dbStart := time.Now()

		dumpErr := d.DumpPortableSchema(ctx, bw, cfg)
		flushErr := bw.Flush()
		closeErr := wc.Close()
		discardOnFailure(actualPath, dumpErr, flushErr, closeErr)

		if dumpErr != nil {
			fmt.Fprintln(os.Stderr)
			return fmt.Errorf("database %q: %w", dbName, dumpErr)
		}
		if flushErr != nil {
			return fmt.Errorf("flush output file for database %q: %w", dbName, flushErr)
		}
		if closeErr != nil {
			return fmt.Errorf("finalize output file for database %q: %w", dbName, closeErr)
		}

		fmt.Fprintf(os.Stderr, " done in %s\n", time.Since(dbStart).Round(time.Millisecond))
	}

	fmt.Fprintf(os.Stderr, "done in %s\n", time.Since(overallStart).Round(time.Millisecond))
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

	for _, dbName := range cfg.Databases {
		cfg.Database = dbName
		path := base
		if len(cfg.Databases) > 1 {
			path = perDatabasePath(base, dbName)
		}

		if err := dumpSchemaBeside(ctx, d, cfg, dbName); err != nil {
			return err
		}

		fmt.Fprintf(os.Stderr, "dumping database %q (portable) -> %s...\n", dbName, path)
		dbStart := time.Now()

		written, err := d.DumpPortableData(ctx, path, cfg)
		if err != nil {
			return fmt.Errorf("database %q: %w", dbName, err)
		}

		totalFiles += len(written)
		fmt.Fprintf(os.Stderr, "  %d file(s) in %s\n", len(written), time.Since(dbStart).Round(time.Millisecond))
	}

	fmt.Fprintf(os.Stderr, "done in %s (%d file(s) total)\n", time.Since(overallStart).Round(time.Millisecond), totalFiles)
	return nil
}

// dumpCombined writes cfg.Databases' single database into one output file.
// Multiple databases always go through dumpSplit instead -- see run().
func dumpCombined(ctx context.Context, d dumper.Dumper, cfg *config.Config) error {
	wc, actualPath, err := openOutput(cfg.Output, cfg.Compression)
	if err != nil {
		return fmt.Errorf("create output file: %w", err)
	}
	bw := bufio.NewWriter(wc)

	fmt.Fprintf(os.Stderr, "dumping database %q -> %s...", cfg.Databases[0], actualPath)
	dbStart := time.Now()
	cfg.Database = cfg.Databases[0]
	dumpErr := d.Dump(ctx, bw, cfg)
	if dumpErr != nil {
		fmt.Fprintln(os.Stderr)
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

	fmt.Fprintf(os.Stderr, " done in %s\n", time.Since(dbStart).Round(time.Millisecond))
	return nil
}

// dumpSplit writes each database in cfg.Databases to its own output file.
func dumpSplit(ctx context.Context, d dumper.Dumper, cfg *config.Config) error {
	overallStart := time.Now()

	for _, dbName := range cfg.Databases {
		cfg.Database = dbName
		path := perDatabasePath(cfg.Output, dbName)

		wc, actualPath, err := openOutput(path, cfg.Compression)
		if err != nil {
			return fmt.Errorf("create output file for database %q: %w", dbName, err)
		}
		bw := bufio.NewWriter(wc)

		fmt.Fprintf(os.Stderr, "dumping database %q -> %s...", dbName, actualPath)
		dbStart := time.Now()
		dumpErr := d.Dump(ctx, bw, cfg)
		flushErr := bw.Flush()
		closeErr := wc.Close()
		discardOnFailure(actualPath, dumpErr, flushErr, closeErr)

		if dumpErr != nil {
			fmt.Fprintln(os.Stderr)
			return fmt.Errorf("database %q: %w", dbName, dumpErr)
		}
		if flushErr != nil {
			fmt.Fprintln(os.Stderr)
			return fmt.Errorf("flush output file for database %q: %w", dbName, flushErr)
		}
		if closeErr != nil {
			fmt.Fprintln(os.Stderr)
			return fmt.Errorf("finalize output file for database %q: %w", dbName, closeErr)
		}

		fmt.Fprintf(os.Stderr, " done in %s\n", time.Since(dbStart).Round(time.Millisecond))
	}

	fmt.Fprintf(os.Stderr, "done in %s\n", time.Since(overallStart).Round(time.Millisecond))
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
			if rmErr := os.Remove(path); rmErr != nil && !os.IsNotExist(rmErr) {
				fmt.Fprintf(os.Stderr, "warning: could not remove incomplete output %s: %v\n", path, rmErr)
			}
			return
		}
	}
}
