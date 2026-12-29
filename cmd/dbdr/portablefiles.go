package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/compress"
	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/schema"
	"github.com/littlebitlabs/dbdr/internal/store"
	"github.com/littlebitlabs/dbdr/internal/tablefilter"
)

// Which .dbdata files a restore loads (bug 0020). A portable dump can be
// many files, and the names alone do not say that one of them was lost,
// or that one is left from an earlier dump. So the files that are there
// are compared with the best list there is: the manifest beside them, or
// else the tables of --schema.

// locatePortableData returns the .dbdata files that belong to the dump at
// dataPath and hold the tables of db (nil without --schema). It fails if
// a file that holds a table this restore loads is missing.
func (df *dumpFiles) locatePortableData(dataPath string, db *schema.Database, f *tablefilter.Filter) ([]string, error) {
	f.Reset()
	defer f.Reset()
	var tables []schema.Table
	if db != nil {
		for _, t := range db.Tables {
			if keepsTable(f, t) {
				tables = append(tables, t)
			}
		}
	}
	found, err := discoverPortableDataFiles(dataPath, tables)
	if err != nil {
		return nil, fmt.Errorf("locate portable data files for %s: %w", dataPath, err)
	}

	m, err := findPortableManifest(plainName(dataPath))
	if err != nil {
		return nil, exitcode.Wrap(exitcode.Archive, err)
	}
	switch {
	case m != nil:
		found, err = m.check(dataPath, found, db, f)
	case len(tables) > 0:
		err = df.checkAgainstSchema(dataPath, found, tables)
	case db == nil && len(found) > 0:
		fmt.Fprintf(os.Stderr, "note: no manifest and no --schema: cannot tell whether every file of this dump is here\n")
	}
	if err != nil {
		return nil, exitcode.Wrap(exitcode.Archive, err)
	}
	if len(found) == 0 {
		return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("no portable data file found at or named after %s. Nothing was changed", dataPath))
	}
	return found, nil
}

func keepsTable(f *tablefilter.Filter, t schema.Table) bool {
	if t.Schema != "" {
		return f.Keep(t.Schema+"."+t.Name, t.Name)
	}
	return f.Keep(t.Name)
}

// checkAgainstSchema is the check without a manifest: every table must
// have a file of its own or a section in the grouped file. The dump
// writes a section for an empty table too.
func (df *dumpFiles) checkAgainstSchema(dataPath string, found []string, tables []schema.Table) error {
	group := dataPath
	grouped := map[string]bool{}
	if slices.Contains(found, group) {
		names, err := df.portableTables([]string{group}, group)
		if err != nil {
			return err
		}
		for _, n := range names {
			grouped[n] = true
		}
	}
	var missing []string
	for _, t := range tables {
		own := tableFile(dataPath, t.Name)
		inGroup := grouped[t.Name] || t.Schema != "" && grouped[t.Schema+"."+t.Name]
		switch inOwn := slices.Contains(found, own); {
		case inOwn && inGroup:
			return fmt.Errorf("table %s is in %s and also in %s, and there is no manifest to say which of them belongs to this dump. Nothing was changed. Move the one that does not away", t.Name, group, own)
		case !inOwn && !inGroup:
			missing = append(missing, fmt.Sprintf("%s (no %s)", t.Name, filepath.Base(own)))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	where := "and " + group + " does not hold them"
	if !slices.Contains(found, group) {
		where = "and " + group + " is missing"
	}
	return fmt.Errorf("the schema has %d table(s) with no data: %s; %s. Nothing was changed. Copy the missing files from where the dump was made. If the data was left out of the dump on purpose, restore with --schema alone, and then with --data alone", len(missing), some(missing), where)
}

// tableFile is the name of the file a table of its own has beside
// dataPath, encrypted if dataPath is.
func tableFile(dataPath, table string) string {
	plain := plainName(dataPath)
	return compress.InsertSuffix(plain, table) + strings.TrimPrefix(dataPath, plain)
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

// ownFile is the listed file that holds only this table of database i, or
// "". A PostgreSQL table is "schema.table" in the manifest, and its file
// is named after the table.
func (m *portableManifest) ownFile(i int, table string, listed map[string]bool) string {
	for name, more := table, true; more; _, name, more = strings.Cut(name, ".") {
		f := compress.InsertSuffix(m.group[i], name)
		if listed[f] && !slices.Contains(m.group, f) {
			return f
		}
		if m.run.Engine != string(config.Postgres) {
			break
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
		for _, t := range d.Tables {
			file := m.ownFile(i, t.Name, listed)
			if file == "" {
				file = m.group[i]
			}
			owner[file] = i
			names := tableNames("", t.Name, config.DatabaseType(m.run.Engine))
			if i != m.db || !inSchema(db, names) || !f.Keep(names...) {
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
			fmt.Fprintf(os.Stderr, "not loaded: %s is not part of this dump (%s does not list it)\n", p, m.path)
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

// inSchema reports whether the schema has the table, known by names. With
// no schema every table counts.
func inSchema(db *schema.Database, names []string) bool {
	if db == nil {
		return true
	}
	return slices.ContainsFunc(db.Tables, func(t schema.Table) bool {
		return slices.Contains(names, t.Name) || t.Schema != "" && slices.Contains(names, t.Schema+"."+t.Name)
	})
}
