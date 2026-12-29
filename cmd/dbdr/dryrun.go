package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/disk"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/schema"
	"github.com/littlebitlabs/dbdr/internal/store"
)

// A --dry-run connects, changes nothing, writes no file and no row, and
// says whether the run could go ahead (issue #29). Its checks go to
// stdout, one per line; any that fails makes the exit status 4.

// printChecks writes the checks of one database and returns how many
// failed. It also keeps them for the JSON result.
func printChecks(scope string, checks []dumper.Check) int {
	failed := 0
	for _, c := range checks {
		tag := "ok  "
		switch c.Status {
		case dumper.CheckFail:
			tag = "FAIL"
			failed++
		case dumper.CheckNote:
			tag = "note"
		}
		line := c.Name
		if scope != "" {
			line += " [" + scope + "]"
		}
		fmt.Fprintf(dryRunOut(), "%s %s: %s\n", tag, line, c.Detail)
		outcome.checks = append(outcome.checks, resultCheck{Scope: scope, Check: c})
	}
	return failed
}

// dryRunOut is stdout, unless the JSON result is going there.
func dryRunOut() io.Writer {
	if outcome.resultToStdout {
		return safe.Stderr
	}
	return safe.Stdout
}

func dryRunVerdict(failed int, what string) error {
	if failed > 0 {
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf("dry run: %d check(s) failed; %s", failed, what))
	}
	fmt.Fprintf(dryRunOut(), "dry run passed; %s\n", what)
	return nil
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// diskCheck compares what a dump is expected to write with the free
// space where it would write it.
//
// The estimate is the size of the tables' data on the server. With
// compression on, the output is smaller by an amount dbdr cannot know
// beforehand, so falling short of the estimate is then a note; without
// compression it is a failure. The spool file of a native or SQL dump is never
// compressed and must fit either way.
func diskCheck(cfg *config.Config, total dumper.DumpEstimate, free int64, dir string) dumper.Check {
	c := dumper.Check{Name: "disk", Status: dumper.CheckOK}
	spool := int64(0)
	if cfg.Format != config.FormatPortable {
		spool = total.SpoolBytes
	}
	est := fmt.Sprintf("about %s of table data to write to %s", human(total.DataBytes), dir)
	if spool > 0 {
		est += fmt.Sprintf(", plus a spool file of up to %s beside it while it runs", human(spool))
	}
	have := fmt.Sprintf("%s free", human(free))
	switch {
	case cfg.SchemaOnly:
		c.Detail = "a schema-only dump writes no table data; " + have + " in " + dir
	case spool > free:
		c.Status = dumper.CheckFail
		c.Detail = est + "; " + have + ", which does not hold even the spool file"
	case total.DataBytes+spool > free && cfg.Compression == config.CompressionNone:
		c.Status = dumper.CheckFail
		c.Detail = est + "; " + have
	case total.DataBytes+spool > free:
		c.Status = dumper.CheckNote
		c.Detail = est + " before --compress=" + string(cfg.Compression) + "; " + have + ". Whether it fits depends on how well the data compresses"
	default:
		c.Detail = est + "; " + have
	}
	if cfg.Format == config.FormatSQL && !cfg.SchemaOnly {
		c.Detail += ". The estimate is the data's size on the server; as SQL text it is usually larger"
	}
	return c
}

// dryRunDump runs the preflight checks of a dump.
func dryRunDump(ctx context.Context, d dumper.Dumper, cfg *config.Config, s3 *store.S3) error {
	pf, ok := d.(dumper.Preflighter)
	if !ok {
		return fmt.Errorf("--dry-run is not supported for %s", cfg.DatabaseType)
	}
	failed := printChecks("", []dumper.Check{{Name: "login", Status: dumper.CheckOK,
		Detail: fmt.Sprintf("connected to %s at %s:%d as %q", cfg.DatabaseType, cfg.Hostname, cfg.Port, cfg.Username)}})

	if len(cfg.EncryptTo) > 0 {
		var ids []string
		for _, k := range cfg.EncryptTo {
			ids = append(ids, k.ID())
		}
		failed += printChecks("", []dumper.Check{{Name: "encrypt", Status: dumper.CheckOK,
			Detail: "every file, the spool file included, would be encrypted to key " + strings.Join(ids, ", ")}})
	}

	if cfg.Base != nil {
		failed += printChecks("", []dumper.Check{{Name: "base", Status: dumper.CheckOK,
			Detail: "an increment on top of " + cfg.BaseFile + "; the sizes below are of a full dump, which is the most it can be"}})
	}

	if cfg.Format == config.FormatNative && !cfg.SchemaOnly {
		if err := checkEntryNames(cfg); err != nil {
			failed += printChecks("", []dumper.Check{{Name: "names", Status: dumper.CheckFail, Detail: err.Error()}})
		}
	}

	var total dumper.DumpEstimate
	for _, dbName := range cfg.Databases {
		cfg.Database = dbName
		checks, est, err := pf.PreflightDump(ctx, cfg)
		if err != nil {
			return fmt.Errorf("database %q: %w", dbName, err)
		}
		failed += printChecks(dbName, checks)
		total.DataBytes += est.DataBytes
		total.Tables += est.Tables
		if est.SpoolBytes > total.SpoolBytes {
			total.SpoolBytes = est.SpoolBytes
		}
	}

	if s3 != nil {
		failed += printChecks("", s3Checks(cfg, s3, total))
		return dryRunVerdict(failed, "no object was written")
	}
	dir := filepath.Dir(cfg.Output)
	free, err := disk.Free(dir)
	if err != nil {
		failed += printChecks("", []dumper.Check{{Name: "disk", Status: dumper.CheckFail,
			Detail: fmt.Sprintf("cannot read the free space of %s, where the output would go: %v", dir, err)}})
	} else {
		failed += printChecks("", []dumper.Check{diskCheck(cfg, total, free, dir)})
	}
	return dryRunVerdict(failed, "no file was written")
}

// s3Checks proves that the output could be uploaded, and says what little
// disk that takes.
func s3Checks(cfg *config.Config, s3 *store.S3, total dumper.DumpEstimate) []dumper.Check {
	c := dumper.Check{Name: "storage", Status: dumper.CheckOK,
		Detail: fmt.Sprintf("an upload to %s was started and aborted; about %s of table data to write", cfg.Output, human(total.DataBytes))}
	if err := s3.CheckWrite(cfg.Output); err != nil {
		c.Status, c.Detail = dumper.CheckFail, err.Error()
	}
	checks := []dumper.Check{c}
	if cfg.Format != config.FormatNative {
		return checks
	}
	dir := os.TempDir()
	d := dumper.Check{Name: "disk", Status: dumper.CheckOK}
	free, err := disk.Free(dir)
	limit := compress.SpoolLimit(free)
	switch {
	case err != nil:
		d.Status, d.Detail = dumper.CheckFail, fmt.Sprintf("cannot read the free space of %s, where the spool file goes: %v", dir, err)
	case free < limit:
		d.Status, d.Detail = dumper.CheckFail, fmt.Sprintf("%s free in %s, too little for the spool file", human(free), dir)
	case total.SpoolBytes > limit:
		d.Status = dumper.CheckNote
		d.Detail = fmt.Sprintf("the spool file in %s holds up to %s, and one range of about %s is larger: it is uploaded as it arrives, and a lost connection during it would fail the dump", dir, human(limit), human(total.SpoolBytes))
	default:
		d.Detail = fmt.Sprintf("the spool file in %s holds up to %s; %s free", dir, human(limit), human(free))
	}
	return append(checks, d)
}

// restorePlans works out, from the files alone, what a restore would do
// to each database.
func restorePlans(rargs *restoreArgs, files *dumpFiles, schemaStmts []string, portableSchema, portableData bool) ([]dumper.RestorePlan, error) {
	byDB := map[string]*dumper.RestorePlan{}
	var order []string
	plan := func(db string) *dumper.RestorePlan {
		if p, ok := byDB[db]; ok {
			return p
		}
		byDB[db] = &dumper.RestorePlan{Database: db, AppliesSchema: rargs.SchemaPath != "", Append: rargs.Append}
		order = append(order, db)
		return byDB[db]
	}

	var portableDB *schema.Database
	switch {
	case rargs.SchemaPath != "" && portableSchema:
		db, err := files.loadPortableSchema(rargs.SchemaPath)
		if err != nil {
			return nil, err
		}
		if err := filterPortableSchema(db, rargs.Tables, rargs.SchemaPath); err != nil {
			return nil, err
		}
		portableDB = db
	case rargs.SchemaPath != "":
		name := rargs.Database
		if n, ok := schemaDatabase(schemaStmts); ok {
			name = n
		}
		if name != "" {
			plan(name)
		}
	}

	switch {
	case rargs.DataPath == "":
		if portableDB != nil {
			plan(firstNonEmptyString(rargs.Database, portableDB.Name))
		}
	case portableData:
		name := rargs.Database
		var tables []schema.Table
		if portableDB != nil {
			name, tables = firstNonEmptyString(rargs.Database, portableDB.Name), portableDB.Tables
		}
		if name == "" {
			return nil, usageError(fmt.Errorf("--database (or -db) is required to load %s without a paired --schema", rargs.DataPath))
		}
		p := plan(name)
		p.Columns = map[string][]schema.Column{}
		add := func(tables []schema.Table) {
			for _, t := range tables {
				name := portableTableName(t, rargs.DatabaseType)
				p.Tables = append(p.Tables, name)
				p.Columns[name] = t.Columns
			}
		}
		add(tables)
		if portableDB == nil {
			// No schema file says which tables the data is for; the
			// data files name them.
			in, err := files.portableTables(files.rows, rargs.DataPath)
			if err != nil {
				return nil, err
			}
			add(keptTables(rargs.Tables, in))
		}
		for _, path := range files.rows {
			if f, err := files.get(path); err == nil {
				p.DataBytes += f.size
			}
		}
	default:
		data, err := files.nativeData(rargs.DataPath, rargs.Increments)
		if err != nil {
			return nil, err
		}
		entries := data.entries
		if err := retargetEntries(entries, rargs.Database, rargs.DataPath); err != nil {
			return nil, err
		}
		if entries, err = filterNativeEntries(entries, rargs.Tables, rargs.DatabaseType, rargs.DataPath); err != nil {
			return nil, err
		}
		for _, e := range entries {
			if slices.Contains(files.leaveOut, dumper.TableRef{Database: e.Database, Table: e.Table}) {
				continue
			}
			p := plan(e.Database)
			p.Tables = append(p.Tables, e.Table)
			p.DataBytes += e.size()
			for _, s := range e.steps {
				p.DropsPartitions = p.DropsPartitions || len(s.drop) > 0
			}
		}
	}

	// The server the dump came from, if its manifest is beside it.
	srcEngine, srcVersion := "", ""
	if rargs.DataPath != "" {
		if m, err := report.Load(plainName(rargs.lastData()) + report.ManifestSuffix); err == nil {
			srcEngine, srcVersion = m.Engine, m.ServerVersion
		}
	}
	plans := make([]dumper.RestorePlan, 0, len(order))
	for _, db := range order {
		p := byDB[db]
		p.SourceEngine, p.SourceVersion = srcEngine, srcVersion
		sort.Strings(p.Tables)
		plans = append(plans, *p)
	}
	if len(plans) == 0 {
		return nil, usageError(fmt.Errorf("--dry-run: cannot tell which database %s is for; name it with --database", rargs.SchemaPath))
	}
	return plans, nil
}

// portableTables reads which tables are in portable data files. The
// grouped file (dataPath itself) holds many small tables and is read
// through; a file of its own holds one large table, named at its start,
// and is not read past that.
func (fs *dumpFiles) portableTables(paths []string, dataPath string) ([]schema.Table, error) {
	var tables []schema.Table
	for _, path := range paths {
		f, err := fs.get(path)
		if err != nil {
			return nil, err
		}
		pr := portable.NewReader(f.reader())
		for {
			t, ok, err := pr.NextNamed(fs.resolve)
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", path, err)
			}
			if !ok {
				break
			}
			tables = append(tables, t)
			if path != dataPath {
				break
			}
			if err := pr.SkipTable(t.Columns); err != nil {
				return nil, fmt.Errorf("read %s: %w", path, err)
			}
		}
	}
	return tables, nil
}

// portableTableName spells a portable table as the destination names it.
func portableTableName(t schema.Table, engine config.DatabaseType) string {
	if engine != config.Postgres {
		return t.Name
	}
	if t.Schema == "" {
		return "public." + t.Name
	}
	return t.Schema + "." + t.Name
}

// dryRunRestore runs the preflight checks of a restore. The files have
// already been opened and their format versions checked.
func dryRunRestore(ctx context.Context, d dumper.Dumper, cfg *config.Config, rargs *restoreArgs, files *dumpFiles, schemaStmts, roles, ownerRoles []string, portableSchema, portableData bool) error {
	pf, ok := d.(dumper.Preflighter)
	if !ok {
		return fmt.Errorf("--dry-run is not supported for %s", cfg.DatabaseType)
	}
	failed := printChecks("", []dumper.Check{{Name: "login", Status: dumper.CheckOK,
		Detail: fmt.Sprintf("connected to %s at %s:%d as %q", cfg.DatabaseType, cfg.Hostname, cfg.Port, cfg.Username)}})

	// They were checked as they were opened, before this point.
	if n := files.encrypted(); n > 0 {
		failed += printChecks("", []dumper.Check{{Name: "decrypt", Status: dumper.CheckOK,
			Detail: fmt.Sprintf("%d encrypted file(s) open with key %s, and every chunk is authentic", n, rargs.Key.ID())}})
	}

	if _, ok := d.(dumper.LoadGuard); ok && rargs.DataPath != "" && !portableData {
		c := dumper.Check{Name: "views", Status: dumper.CheckOK, Detail: "no materialized view of the server or of the schema file is in the way of the load"}
		if err := checkLoad(ctx, d, cfg, files, rargs, schemaStmts); err != nil {
			c.Status, c.Detail = dumper.CheckFail, err.Error()
		}
		failed += printChecks("", []dumper.Check{c})
	}

	plans, err := restorePlans(rargs, files, schemaStmts, portableSchema, portableData)
	if err != nil {
		return err
	}
	for _, p := range plans {
		p.Roles, p.OwnerRoles = roles, ownerRoles
		checks, err := pf.PreflightRestore(ctx, cfg, p)
		if err != nil {
			return fmt.Errorf("database %q: %w", p.Database, err)
		}
		if strings.TrimSpace(p.Database) == "" {
			continue
		}
		failed += printChecks(p.Database, checks)
	}
	return dryRunVerdict(failed, "nothing was created and no row was loaded")
}
