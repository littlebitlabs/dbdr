package main

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/schema"
	"github.com/littlebitlabs/dbdr/internal/store"
	"github.com/littlebitlabs/dbdr/internal/tablefilter"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// Which .dbdata files a restore loads (bug 0020). A portable dump can be
// many files, and the names alone do not say that one of them was lost,
// or that one is left from an earlier dump. So the files that are there
// are compared with the best list there is: the manifest beside them, or
// else the tables of --schema.

// locatePortableData returns the .dbdata files that belong to the dump at
// dataPath and hold the tables of db (nil without --schema). It fails if
// a file that holds a table this restore loads is missing. It also sets
// how the tables in them are named (df.resolve, bug 0021).
func (df *dumpFiles) locatePortableData(dataPath string, db *schema.Database, f *tablefilter.Filter) ([]string, error) {
	f.Reset()
	defer f.Reset()
	var tables []schema.Table
	if db != nil {
		tables = keptTables(f, db.Tables)
	}
	found, err := discoverPortableDataFiles(dataPath, tables)
	if err != nil {
		return nil, fmt.Errorf("locate portable data files for %s: %w", dataPath, err)
	}

	m, err := findPortableManifest(plainName(dataPath))
	if err != nil {
		return nil, exitcode.Wrap(exitcode.Archive, err)
	}
	if m != nil {
		if found, err = m.check(dataPath, found, db, f); err != nil {
			return nil, exitcode.Wrap(exitcode.Archive, err)
		}
		df.known = m.tables(m.db, db)
	}
	known := df.known
	if known == nil && db != nil {
		known = db.Tables
	}
	df.resolve = resolverFor(known, db)

	df.version = 0
	oldest := formatver.QualifiedNames
	for _, path := range found {
		v, err := df.checkPortableDataVersion(path)
		if err != nil {
			return nil, exitcode.Wrap(exitcode.Archive, err)
		}
		df.version, oldest = max(df.version, v), min(oldest, v)
	}
	if oldest < formatver.QualifiedNames {
		if a, b, ok := sameName(keptTables(f, known), known); ok {
			return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s names its tables without their schema, and there are both %s and %s: whose rows it has cannot be told. Nothing was changed. If only one of them was dumped, put the dump's manifest beside the files. Otherwise take a new dump: dbdr before v0.22.1 left the schema out, and if both tables were large, the rows of one are lost", dataPath, a, b))
		}
	}

	switch {
	case m != nil:
	case len(tables) > 0:
		if found, err = df.checkAgainstSchema(dataPath, found, db, tables); err != nil {
			return nil, exitcode.Wrap(exitcode.Archive, err)
		}
	case db == nil && df.version >= formatver.QualifiedNames && oldest < formatver.QualifiedNames:
		return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("the files named after %s are of two dumps: some name their tables with the schema, and some without. Nothing was changed. Move those of the other dump away, or put the manifest beside the files", dataPath))
	case db == nil && len(found) > 0:
		fmt.Fprintf(safe.Stderr, "note: no manifest and no --schema: cannot tell whether every file of this dump is here\n")
	}
	if len(found) == 0 {
		return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("no portable data file found at or named after %s. Nothing was changed", dataPath))
	}
	return found, nil
}

// keptTables are the tables --include-table and --exclude-table keep.
func keptTables(f *tablefilter.Filter, tables []schema.Table) []schema.Table {
	var kept []schema.Table
	for _, t := range tables {
		names := []string{t.Name}
		if t.Schema != "" {
			names = []string{t.Schema + "." + t.Name, t.Name}
		}
		if f.Keep(names...) {
			kept = append(kept, t)
		}
	}
	return kept
}

// sameName finds a table of a and another of b that differ in the schema
// alone. One whose schema is not known may be the same table.
func sameName(a, b []schema.Table) (x, y string, ok bool) {
	for _, t := range a {
		for _, u := range b {
			if t.Name == u.Name && t.Schema != u.Schema && t.Schema != "" && u.Schema != "" {
				return tableLabel(t), tableLabel(u), true
			}
		}
	}
	return "", "", false
}

// tableLabel names a table in a message.
func tableLabel(t schema.Table) string {
	if t.Schema == "" {
		return t.Name
	}
	return t.Schema + "." + t.Name
}

// resolverFor says which table a section is of. A file from before
// formatver.QualifiedNames has the table's name alone; its schema is that
// of the table with this name in the dump, or else in --schema. Two such
// tables of the dump are refused before, unless neither is to be loaded.
func resolverFor(known []schema.Table, db *schema.Database) portable.Resolver {
	lists := [][]schema.Table{known}
	if db != nil {
		lists = append(lists, db.Tables)
	}
	return func(version int, section string) (string, string, error) {
		s, name, err := portable.ParseSectionName(version, section)
		if err != nil || version >= formatver.QualifiedNames {
			return s, name, err
		}
		for i, list := range lists {
			var is []schema.Table
			for _, t := range list {
				if t.Name == name && t.Schema != "" {
					is = append(is, t)
				}
			}
			if i > 0 && len(is) > 1 {
				return "", "", fmt.Errorf("the data has a table %s without its schema, and it can be %s or %s", name, tableLabel(is[0]), tableLabel(is[1]))
			}
			if len(is) > 0 {
				return is[0].Schema, name, nil
			}
		}
		return "", name, nil
	}
}

// checkNamesFor refuses a restore into an engine without schemas if two
// of the tables would get the same name there. db is nil without --schema.
func (df *dumpFiles) checkNamesFor(engine config.DatabaseType, dataPath string, db *schema.Database, f *tablefilter.Filter) error {
	if engine != config.ClickHouse {
		return nil
	}
	f.Reset()
	defer f.Reset()
	tables := slices.Clone(df.known)
	if db != nil {
		tables = append(tables, db.Tables...)
	}
	if df.known == nil && df.version >= formatver.QualifiedNames {
		in, err := df.portableTables(df.rows, dataPath)
		if err != nil {
			return err
		}
		tables = append(tables, in...)
	}
	tables = keptTables(f, tables)
	a, b, ok := sameName(tables, tables)
	if !ok {
		return nil
	}
	s, _, _ := strings.Cut(a, ".")
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("a ClickHouse database has no schemas, so %s and %s would be one table. Nothing was changed. Restore each schema into a database of its own, for example with --include-table='%s.*' --database=<name>", a, b, s))
}

// checkAgainstSchema is the check without a manifest: every table must
// have a file of its own or a section in the grouped file. The dump
// writes a section for an empty table too. What a file holds is read from
// the file: d_x.y.dbdata is the table x.y in one format version, and the
// table "x.y" of any schema in another. It returns the files that hold
// one of the tables, and the grouped file.
func (df *dumpFiles) checkAgainstSchema(dataPath string, found []string, db *schema.Database, tables []schema.Table) ([]string, error) {
	group := dataPath
	holds := map[string][]string{} // table -> files
	for _, path := range found {
		ts, err := df.portableTables([]string{path}, group)
		if err != nil {
			return nil, err
		}
		for _, t := range ts {
			if l := tableLabel(t); !slices.Contains(holds[l], path) {
				holds[l] = append(holds[l], path)
			}
		}
	}
	files := map[string]bool{group: true}
	var missing []string
	for _, t := range tables {
		in := holds[tableLabel(t)]
		for _, path := range in {
			files[path] = true
		}
		switch len(in) {
		case 0:
			own := compress.InsertSuffix(plainName(lastElement(dataPath)), portable.SectionName(db.FormatVersion, t))
			missing = append(missing, fmt.Sprintf("%s (no %s)", tableLabel(t), own+strings.TrimPrefix(dataPath, plainName(dataPath))))
		case 1:
		default:
			return nil, fmt.Errorf("table %s is in %s and also in %s, and there is no manifest to say which of them belongs to this dump. Nothing was changed. Move the one that does not away", tableLabel(t), in[0], in[1])
		}
	}
	if len(missing) == 0 {
		return slices.DeleteFunc(found, func(p string) bool { return !files[p] }), nil
	}
	where := "and " + group + " does not hold them"
	if !slices.Contains(found, group) {
		where = "and " + group + " is missing"
	}
	return nil, fmt.Errorf("the schema has %d table(s) with no data: %s; %s. Nothing was changed. Copy the missing files from where the dump was made. If the data was left out of the dump on purpose, restore with --schema alone, and then with --data alone", len(missing), some(missing), where)
}

// tableFiles are the names a file with only the rows of t can have beside
// dataPath, encrypted if dataPath is: that of the first format version,
// and that with the schema.
func tableFiles(dataPath string, t schema.Table) []string {
	plain := plainName(dataPath)
	enc := strings.TrimPrefix(dataPath, plain)
	var files []string
	for _, v := range []int{formatver.Current, formatver.QualifiedNames} {
		if p := compress.InsertSuffix(plain, portable.SectionName(v, t)) + enc; !slices.Contains(files, p) {
			files = append(files, p)
		}
	}
	return files
}

// some joins names, and leaves out the end of a long list.
func some(names []string) string {
	if len(names) > 10 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:10], ", "), len(names)-10)
	}
	return strings.Join(names, ", ")
}

// portableManifest is the manifest of the dump a .dbdata file is from,
// and which of its databases the file is of.
type portableManifest struct {
	path string
	run  *report.Run
	db   int
	// group is the plain name of each database's grouped file.
	group []string
}

// findPortableManifest looks for the manifest that describes the files at
// base (a plain name). A run of several databases names its manifest
// after --output, and each database's files <output>_<database>: so a
// manifest is looked for under base itself and under what is left of it
// before each "_". The newest that fits is the one that wrote the files
// last. nil means there is none.
func findPortableManifest(base string) (*portableManifest, error) {
	outputs := []string{base}
	stem := strings.TrimSuffix(base, ".dbdata")
	for i := len(stem) - 1; i > 0 && stem[i] != '/' && stem[i] != filepath.Separator; i-- {
		if stem[i] == '_' {
			outputs = append(outputs, stem[:i]+".dbdata")
		}
	}
	var best *portableManifest
	var several, unreadable error
	for _, output := range outputs {
		path := output + report.ManifestSuffix
		run, err := report.Load(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			if unreadable == nil {
				unreadable = fmt.Errorf("cannot tell which files belong to this dump: %w. Nothing was changed. Moving %s away restores without this check", err, path)
			}
			if output == base {
				return nil, unreadable
			}
			continue
		}
		if run.Format != string(config.FormatPortable) {
			continue
		}
		m := &portableManifest{path: path, run: run, db: -1}
		var names []string
		for i, d := range run.Databases {
			file := output
			if len(run.Databases) > 1 {
				file = perDatabasePath(output, d.Name)
			}
			if file == base {
				m.db = i
			}
			m.group = append(m.group, lastElement(file))
			names = append(names, lastElement(file))
		}
		if m.db < 0 {
			if output == base && len(names) > 1 {
				several = fmt.Errorf("%s is of a dump of %d databases, each with files of its own. Nothing was changed. Give --data one of: %s", path, len(names), some(names))
			}
			continue
		}
		if best == nil || run.Finished.After(best.run.Finished) {
			best = m
		}
	}
	if best != nil {
		return best, nil
	}
	return nil, errors.Join(several, unreadable)
}

// lastElement is the file name of a path, local or s3://.
func lastElement(path string) string {
	return path[strings.LastIndexAny(path, "/"+string(filepath.Separator))+1:]
}

// tables are those of database i. The manifest has a PostgreSQL table as
// "schema.table"; db, if given, says where to cut a name with more dots.
func (m *portableManifest) tables(i int, db *schema.Database) []schema.Table {
	var out []schema.Table
	for _, t := range m.run.Databases[i].Tables {
		ref := schema.Table{Name: t.Name}
		if m.run.Engine == string(config.Postgres) {
			if m.run.EscapedNames {
				ref.Schema, ref.Name = tablekey.SplitPostgres(t.Name)
				out = append(out, ref)
				continue
			}
			if at := strings.Index(t.Name[min(1, len(t.Name)):], "."); at >= 0 {
				ref = schema.Table{Schema: t.Name[:at+1], Name: t.Name[at+2:]}
			}
			if db != nil {
				for _, have := range db.Tables {
					if tableLabel(have) == t.Name {
						ref = schema.Table{Schema: have.Schema, Name: have.Name}
					}
				}
			}
		}
		out = append(out, ref)
	}
	return out
}

// ownFile is the listed file that holds only the table name of database
// i, or "".
func (m *portableManifest) ownFile(i, version int, name string, listed map[string]bool) string {
	refs := []schema.Table{{Name: name}}
	if m.run.Engine == string(config.Postgres) {
		refs = nil
		if m.run.EscapedNames {
			s, n := tablekey.SplitPostgres(name)
			refs, name = []schema.Table{{Schema: s, Name: n}}, ""
		}
		for at, c := range name {
			if c == '.' {
				refs = append(refs, schema.Table{Schema: name[:at], Name: name[at+1:]})
			}
		}
	}
	for _, t := range refs {
		f := compress.InsertSuffix(m.group[i], portable.SectionName(version, t))
		if listed[f] && !slices.Contains(m.group, f) {
			return f
		}
	}
	return ""
}

// check compares the files found by name with the manifest. It returns
// those the manifest lists for this database, and fails if one that holds
// a table to be loaded is not there.
func (m *portableManifest) check(dataPath string, found []string, db *schema.Database, f *tablefilter.Filter) ([]string, error) {
	base := plainName(dataPath)
	enc := strings.TrimPrefix(dataPath, base)
	dir := strings.TrimSuffix(base, lastElement(base))

	listed := map[string]bool{}
	for _, file := range m.run.Files {
		// Names are compared without what encryption and compression add:
		// the files may have been decrypted since.
		name := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(lastElement(file.Path), envelope.Ext), ".gz"), ".zip")
		if strings.HasSuffix(name, ".dbdata") {
			listed[name] = true
		}
	}

	owner := map[string]int{} // the database a listed file is of
	for i, g := range m.group {
		owner[g] = i
	}
	needed := map[string][]string{} // file -> the tables it holds that are to be loaded
	var order []string
	for i, d := range m.run.Databases {
		// As the dump chose it, for each database.
		version := min(m.run.FormatVersion, portable.VersionFor(m.tables(i, db)))
		for _, t := range d.Tables {
			file := m.ownFile(i, version, t.Name, listed)
			if file == "" && m.run.FormatVersion >= formatver.WideValues {
				// Its values, which the manifest does not tell, may have
				// needed that version, and with it the schema in the name.
				file = m.ownFile(i, formatver.WideValues, t.Name, listed)
			}
			if file == "" {
				file = m.group[i]
			}
			owner[file] = i
			names := tableNames("", m.run.Key(t.Name), config.DatabaseType(m.run.Engine))
			if i != m.db || !inSchema(db, t.Name, names) || !f.Keep(names...) {
				continue
			}
			if needed[file] == nil {
				order = append(order, file)
			}
			needed[file] = append(needed[file], fmt.Sprintf("%s, %d rows", t.Name, t.Rows))
		}
	}
	for name := range listed {
		if _, ok := owner[name]; !ok {
			return nil, fmt.Errorf("%s lists %s, which is not a name a file of %s has: the files were renamed, or the manifest is of another dump. Nothing was changed. Give the files the names in the manifest, or move it away to restore without this check", m.path, name, lastElement(base))
		}
	}

	var files, missing []string
	for _, p := range found {
		name := plainName(lastElement(p))
		i, ok := owner[name]
		switch {
		case ok && i == m.db && listed[name]:
			files = append(files, p)
		case ok && listed[name]:
			// Of another database of the same dump.
		default:
			fmt.Fprintf(safe.Stderr, "not loaded: %s is not part of this dump (%s does not list it)\n", p, m.path)
		}
	}
	for _, name := range order {
		p := dir + name + enc
		// By name: the search may spell the directory in another way than
		// --data does, and the file would be loaded twice (bug 0024).
		if slices.ContainsFunc(files, func(have string) bool { return plainName(lastElement(have)) == name }) {
			continue
		}
		if ok, err := store.Exists(p); err != nil {
			return nil, err
		} else if ok && listed[name] {
			files = append(files, p)
			continue
		}
		missing = append(missing, fmt.Sprintf("%s (%s)", p, some(needed[name])))
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%d file(s) of this dump are missing: %s. %s lists them. Nothing was changed. Copy them from where the dump was made, or leave their tables out with --exclude-table", len(missing), strings.Join(missing, "; "), m.path)
	}
	return files, nil
}

// inSchema reports whether the schema has the manifest's table name; bare
// are the names it may have in a schema file without schemas. With no
// schema file every table counts.
func inSchema(db *schema.Database, name string, bare []string) bool {
	return db == nil || slices.ContainsFunc(db.Tables, func(t schema.Table) bool {
		return tableLabel(t) == name || slices.Contains(bare, tableLabel(t)) || t.Schema == "" && slices.Contains(bare, t.Name)
	})
}
