package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// This file is --resume, for a dump and for a restore (issue #36;
// docs/design/0036-resume.md).

// dumpSettings is what must be the same in the run that continues.
func dumpSettings(cfg *config.Config, keyID, serverID string) resume.Settings {
	var keys []string
	for _, k := range cfg.EncryptTo {
		keys = append(keys, k.ID())
	}
	return resume.Settings{
		"--engine":             string(cfg.DatabaseType),
		"the server's address": fmt.Sprintf("%s:%d", cfg.Hostname, cfg.Port),
		"the server's ID":      serverID,
		"--database":           strings.Join(cfg.Databases, ","),
		"--format":             string(cfg.Format),
		"--output":             cfg.Output,
		"--schema-output":      cfg.SchemaOutput,
		"--compress":           string(cfg.Compression),
		"--encrypt-to":         strings.Join(keys, ","),
		"the table filter":     cfg.Tables.String(),
		"--base":               cfg.Base.ID(),
		"--fingerprint-key":    keyID,
		"--rebuild-mv-data":    strconv.FormatBool(!cfg.DumpMVData),
		"--manifest-checksums": strconv.FormatBool(cfg.ManifestChecksums),
		"--large-objects":      allOrNone(cfg),
	}
}

func allOrNone(cfg *config.Config) string {
	if cfg.WantsLargeObjects() {
		return "all"
	}
	return "none"
}

// serverID identifies the server, or is empty if it does not say.
func serverID(ctx context.Context, d dumper.Dumper) string {
	r, ok := d.(dumper.Resumer)
	if !ok {
		return ""
	}
	id, err := r.ServerID(ctx)
	if err != nil {
		return ""
	}
	return id
}

// resumeDump opens the state file and returns the record of the run: the
// one an interrupted dump left, or rep.
func resumeDump(ctx context.Context, cfg *config.Config, d dumper.Dumper, rep *report.Run) (*report.Run, error) {
	key := rep.FingerprintKey()
	st, err := resume.OpenDump(cfg.ResumeFile, rep.DbdrVersion, rep.Started, dumpSettings(cfg, rep.FingerprintKeyID, serverID(ctx, d)))
	if err != nil {
		return nil, err
	}
	cfg.Resume = st
	if err := st.NotState(manifestPathFor(cfg)); err != nil {
		return nil, err
	}
	if st.Continues() {
		runs := st.Runs()
		rep = st.Report()
		rep.EncryptedTo(cfg.EncryptTo)
		rep.UseFingerprintKey(key)
		rep.Resumed = runs[1:]
		for _, p := range st.Files() {
			rep.AddFile(p)
		}
		fmt.Fprintf(safe.Stderr, "resuming the dump begun %s: %d table(s) are finished\n",
			runs[0].Format("2006-01-02 15:04:05 MST"), st.FinishedTables())
		if cfg.DatabaseType == config.Postgres {
			for _, db := range cfg.Databases {
				if st.Begun(db) {
					rep.SetNotOneMoment(db)
				}
			}
			warnNotOneMoment(safe.Stderr, rep)
		}
	}
	rep.SealEach()
	st.SetReport(rep)
	if cfg.ManifestChecksums {
		st.AfterTable = func(ctx context.Context, database, table string) error {
			for _, t := range rep.Tables(database) {
				if t.Name == table {
					return profileTable(ctx, d, cfg, database, t)
				}
			}
			return nil
		}
	}
	return rep, nil
}

// warnNotOneMoment says which databases of a dump were read in more than
// one snapshot.
func warnNotOneMoment(w io.Writer, rep *report.Run) {
	if names := rep.NotOneMoment(); len(names) > 0 {
		fmt.Fprintf(w, "warning: database %s: the dump was interrupted and resumed, so its tables are not all of one moment. Rows of two tables may disagree, and a foreign key may refuse them when the dump is restored\n", strings.Join(names, ", "))
	}
}

// skipFinished reports whether an interrupted dump had finished database.
func skipFinished(cfg *config.Config, database string) bool {
	if !cfg.Resume.DatabaseFinished(database) {
		return false
	}
	fmt.Fprintf(safe.Stderr, "database %q: finished before the dump was interrupted\n", database)
	return true
}

func databaseDone(cfg *config.Config, database string) error {
	if cfg.Resume == nil {
		return nil
	}
	return cfg.Resume.DatabaseDone(database, cfg.Report.Paths()[len(cfg.Resume.Files()):])
}

// openSchemaOutput creates the schema file of a data dump. A run that
// continues writes it again: it must not be older than the rows.
func openSchemaOutput(path string, cfg *config.Config) (io.WriteCloser, string, error) {
	if cfg.Resume == nil {
		return compress.Create(path, cfg.EncryptTo...)
	}
	o, err := cfg.Resume.CreateAnew(path, cfg.EncryptTo)
	if err != nil {
		return nil, "", err
	}
	return o, o.Path(), nil
}

// endFailedDump takes back what a dump that failed has written, or, if
// it can be resumed, leaves it and says so.
func endFailedDump(cfg *config.Config, err error) error {
	if cfg.Resume != nil && cfg.Resume.Fail() {
		if exitcode.Of(err) == exitcode.Refused {
			return err
		}
		return fmt.Errorf("%w\nThe dump is incomplete; %d table(s) of it are finished and kept. Run the same command again to go on (--resume=%s)", err, cfg.Resume.FinishedTables(), cfg.ResumeFile)
	}
	rollback()
	return err
}

// fileIdentity describes a dump file well enough to notice that it was
// replaced: its size, and a hash of its first and last MiB. The end of a
// native archive has the CRC of each entry.
func fileIdentity(files *dumpFiles, path string) (string, error) {
	f, err := files.get(path)
	if err != nil {
		return "", err
	}
	const part = 1 << 20
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, min(part, f.size))); err != nil {
		return "", err
	}
	if _, err := io.Copy(h, io.NewSectionReader(f, max(0, f.size-part), min(part, f.size))); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s (%d bytes, %s)", path, f.size, hex.EncodeToString(h.Sum(nil)[:16])), nil
}

// resumeRestore opens the state file of a restore and sets up what is
// done around each table.
func resumeRestore(ctx context.Context, d dumper.Dumper, cfg *config.Config, rargs *restoreArgs, files *dumpFiles) error {
	if _, ok := d.(dumper.Resumer); !ok {
		return usageError(fmt.Errorf("--resume is not supported for %s", cfg.DatabaseType))
	}
	s := resume.Settings{
		"--engine":             string(cfg.DatabaseType),
		"the server's address": fmt.Sprintf("%s:%d", cfg.Hostname, cfg.Port),
		"the server's ID":      serverID(ctx, d),
		"--database":           rargs.Database,
		"the table filter":     cfg.Tables.String(),
		"--section":            rargs.Section,
		"--no-owner":           strconv.FormatBool(rargs.NoOwner),
		"--no-privileges":      strconv.FormatBool(rargs.NoPrivileges),
		"--fire-triggers":      strconv.FormatBool(rargs.FireTriggers),
		"--large-objects":      allOrNone(cfg),
	}
	var err error
	if rargs.SchemaPath != "" {
		if s["--schema"], err = fileIdentity(files, rargs.SchemaPath); err != nil {
			return err
		}
	}
	if rargs.DataPath != "" {
		paths := []string{rargs.DataPath}
		if isPortableData(rargs.DataPath) {
			paths = slices.Sorted(slices.Values(files.rows))
		}
		var ids []string
		for _, p := range paths {
			id, err := fileIdentity(files, p)
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		s["--data"] = strings.Join(ids, ", ")
	}
	var incs []string
	for _, p := range rargs.Increments {
		id, err := fileIdentity(files, p)
		if err != nil {
			return err
		}
		incs = append(incs, id)
	}
	s["--increment"] = strings.Join(incs, ", ")

	r, err := resume.OpenRestore(rargs.ResumeFile, buildVersion(), time.Now().UTC(), s)
	if err != nil {
		return err
	}
	if r.Continues() {
		fmt.Fprintf(safe.Stderr, "resuming the restore: %d table(s) are loaded\n", r.FinishedTables())
	}
	if se, ok := d.(dumper.SessionEnder); ok {
		// First the sessions of the runs that ended, then the name of this one's.
		if r.Continues() {
			for _, name := range r.Sessions() {
				if err := se.EndSessions(ctx, name); err != nil {
					return err
				}
			}
		}
		if err := r.AddSession(cfg.SessionName); err != nil {
			return err
		}
	}
	r.Expect = expectedRows(rargs)
	cfg.Loaded = r
	cfg.BeforeTable = func(ctx context.Context, table string) (bool, error) {
		return beginTable(ctx, d, cfg, cfg.Database, table)
	}
	cfg.AfterTable = func(ctx context.Context, table string, rows int64) error {
		return endTable(ctx, d, cfg, cfg.Database, table, rows)
	}
	return nil
}

// expectedRows is the row counts of the manifest beside the data, where
// they are of the very rows in the dump.
func expectedRows(rargs *restoreArgs) map[string]int64 {
	if rargs.DataPath == "" {
		return nil
	}
	m, err := report.Load(plainName(rargs.lastData()) + report.ManifestSuffix)
	if err != nil {
		return nil
	}
	want := map[string]int64{}
	for _, db := range m.Databases {
		name := db.Name
		if rargs.Database != "" && len(m.Databases) == 1 {
			name = rargs.Database
		}
		for _, t := range db.Tables {
			if t.RowsExact && m.Engine == string(rargs.DatabaseType) {
				want[tablekey.In(name, m.Key(t.Name))] = t.Rows
			}
		}
	}
	return want
}

func endFailedRestore(r *resume.Restore, path string, err error) error {
	if r.Fail() {
		return fmt.Errorf("%w\nThe restore is incomplete; %d table(s) are loaded. Run the same command again to go on (--resume=%s)", err, r.FinishedTables(), path)
	}
	return err
}

func countRows(ctx context.Context, d dumper.Dumper, cfg *config.Config, database, table string) (int64, error) {
	tp, ok := d.(dumper.TableProfiler)
	if !ok {
		return 0, errors.New("the engine cannot count rows")
	}
	n, _, err := tp.ProfileTable(ctx, cfg, database, table, false)
	if err != nil {
		return 0, fmt.Errorf("count the rows of %s.%s: %w", database, table, err)
	}
	return n, nil
}

// beginTable makes a table ready to be loaded by a restore that can be
// resumed. It reports true if the table is loaded already. It never
// empties a table but the one an interrupted run had begun to load,
// which was empty before that.
func beginTable(ctx context.Context, d dumper.Dumper, cfg *config.Config, database, table string) (skip bool, err error) {
	r := cfg.Loaded
	if r == nil {
		return false, nil
	}
	name := database + "." + table
	if r.InProgress(database, table) {
		fmt.Fprintf(safe.Stderr, "%s: emptied, to be loaded again\n", name)
		if err := d.(dumper.Resumer).EmptyTable(ctx, cfg, database, table); err != nil {
			return false, err
		}
	}
	rows, err := countRows(ctx, d, cfg, database, table)
	if err != nil {
		return false, err
	}
	if t := r.Finished(database, table); t != nil {
		// Merges, and a TTL, may remove rows of a ClickHouse table.
		same := rows == t.Rows || cfg.DatabaseType == config.ClickHouse && rows < t.Rows && rows > 0
		if !same {
			return false, exitcode.Wrap(exitcode.Refused, fmt.Errorf("%s had %d rows when its load was finished, and has %d now: something else changed it. Empty the database, delete the --resume file and restore from the beginning", name, t.Rows, rows))
		}
		return true, nil
	}
	if rows > 0 {
		return false, exitcode.Wrap(exitcode.Refused, fmt.Errorf("%s holds %d rows that this restore did not load; nothing was added to it", name, rows))
	}
	return false, r.Begin(database, table)
}

// endTable counts a table's rows after its load and records the table as
// finished. sent is how many rows the load sent, or -1.
func endTable(ctx context.Context, d dumper.Dumper, cfg *config.Config, database, table string, sent int64) error {
	r := cfg.Loaded
	if r == nil {
		return nil
	}
	rows, err := countRows(ctx, d, cfg, database, table)
	if err != nil {
		return err
	}
	if want, ok := r.Expect[tablekey.In(database, table)]; ok && sent < 0 {
		sent = want
	}
	// With triggers firing, and on ClickHouse, a table may rightly keep
	// fewer rows than it was sent.
	if exact := cfg.DatabaseType == config.Postgres && !cfg.FireTriggers; sent >= 0 && (rows > sent || exact && rows != sent) {
		return fmt.Errorf("%s.%s has %d rows after its load, and the dump holds %d", database, table, rows, sent)
	}
	r.Done(database, table, rows)
	return nil
}
