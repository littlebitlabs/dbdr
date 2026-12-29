package main

import (
	"archive/zip"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/increment"
	"github.com/littlebitlabs/dbdr/internal/largeobject"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/store"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// This file is --base and --increment (issue #35;
// docs/design/0035-incremental.md).

func newDumpID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // it never fails
	return hex.EncodeToString(b[:])
}

// minFingerprintKey is the shortest --fingerprint-key: 32 hexadecimal
// digits are 128 bits.
const minFingerprintKey = 32

func loadFingerprintKey(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("--fingerprint-key: %w", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("--fingerprint-key: %s is readable by group or others (mode %04o); make it private, e.g. chmod 600", path, info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("--fingerprint-key: %w", err)
	}
	key := strings.TrimSpace(string(data))
	if len(key) < minFingerprintKey {
		return nil, fmt.Errorf("--fingerprint-key: %s has %d characters, and a secret of at least %d is needed; make one with: openssl rand -hex 32", path, len(key), minFingerprintKey)
	}
	return []byte(key), nil
}

// startRecord gives the run its ID and, for an increment, its base.
func startRecord(cfg *config.Config, rep *report.Run) error {
	rep.DumpID = newDumpID()
	if cfg.FingerprintKeyFile != "" {
		key, err := loadFingerprintKey(cfg.FingerprintKeyFile)
		if err != nil {
			return usageError(err)
		}
		rep.UseFingerprintKey(key)
	}
	if cfg.BaseFile == "" {
		return nil
	}
	refuse := func(why string) error {
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf("--base=%s: %s; nothing was written", cfg.BaseFile, why))
	}
	if sameFile(cfg.BaseFile, manifestPathFor(cfg)) {
		return refuse("this dump would be written over it. An increment needs an --output of its own")
	}
	run, err := report.Load(cfg.BaseFile)
	if err != nil {
		return err
	}
	if cfg.Base, err = increment.NewBase(cfg.BaseFile, run, string(cfg.DatabaseType)); err != nil {
		return err
	}
	if cfg.DatabaseType == config.Postgres {
		switch {
		case rep.Encryption != nil && rep.FingerprintKeyID == "":
			return refuse("an encrypted increment of a PostgreSQL database needs the --fingerprint-key its base was made with")
		case run.FingerprintKeyID != rep.FingerprintKeyID:
			return refuse("it was made with another --fingerprint-key, or without one, so what changed cannot be told. Use that key, or take a full dump")
		}
	}
	rep.Base = &report.Base{DumpID: run.DumpID, Manifest: cfg.BaseFile}
	rep.FormatVersion = formatver.Increment
	return nil
}

func sameFile(a, b string) bool {
	if a == b {
		return true
	}
	if store.IsRemote(a) || store.IsRemote(b) {
		return false
	}
	x, err1 := filepath.Abs(a)
	y, err2 := filepath.Abs(b)
	if err1 != nil || err2 != nil {
		return false
	}
	if x == y {
		return true
	}
	i, err1 := os.Stat(x)
	j, err2 := os.Stat(y)
	return err1 == nil && err2 == nil && os.SameFile(i, j)
}

// nativeStep is one load of a table's rows, after the partitions it
// replaces have been dropped.
type nativeStep struct {
	drop []string
	file *zip.File // nil: only drop
}

// size is how many bytes a table's steps load.
func (e *nativeEntry) size() int64 {
	var n int64
	for _, s := range e.steps {
		if s.file != nil {
			n += int64(s.file.UncompressedSize64)
		}
	}
	return n
}

// nativeData is what a native archive, or a full one and its increments,
// has to load.
type nativeData struct {
	entries []nativeEntry
	columns map[string][]config.Column // by tablekey.In
	// extensionRows are the conditions of tables that an extension
	// registers, by tablekey.In.
	extensionRows map[string]string
	large         []nativeLarge // with something to load
	last          *zip.Reader
	plain         bool // no archive has escaped names: see config.Config.PlainNames
}

// nativeData opens a full archive and its increments, and refuses them if
// they are not a chain.
func (fs *dumpFiles) nativeData(path string, increments []string) (*nativeData, error) {
	var chain []increment.Archive
	var zips []*zip.Reader
	var files []map[string]*zip.File     // by tablekey.In
	var larges []map[string]*nativeLarge // by database
	plain := true
	for _, p := range append([]string{path}, increments...) {
		zr, err := fs.openZip(p)
		if err != nil {
			return nil, exitcode.Wrap(exitcode.Archive, err)
		}
		version, writer := formatver.ParseNativeComment(zr.Comment)
		if err := formatver.Check(p, version, writer); err != nil {
			return nil, exitcode.Wrap(exitcode.Archive, err)
		}
		plain = plain && version < formatver.EscapedNames
		a := increment.Archive{Path: p}
		a.DumpID, a.BaseID = formatver.NativeIDs(zr.Comment)
		byName := map[string]*zip.File{}
		big := map[string]*nativeLarge{}
		for _, f := range zr.File {
			db, rest, ok := entryDatabase(f.Name, version)
			if !ok || rest == "" {
				continue
			}
			if !slices.Contains(a.Databases, db) {
				a.Databases = append(a.Databases, db)
			}
			if rest == largeobject.ListEntry || rest == largeobject.DataEntry {
				if err := addLarge(big, db, rest, f); err != nil {
					return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s: %w", p, err))
				}
			}
			if rest == increment.Entry && a.BaseID != "" {
				r, err := f.Open()
				if err == nil {
					a.Tables, err = increment.Read(r)
					_ = r.Close()
					for i := range a.Tables {
						a.Tables[i].Name = fs.archiveKey(a.Tables[i].Name, version)
					}
				}
				if err != nil {
					return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s: %w", p, err))
				}
			}
		}
		for _, db := range slices.Sorted(maps.Keys(big)) {
			if a.Large, err = big[db].check(a.BaseID != ""); err != nil {
				return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s: %w", p, err))
			}
			if a.Large == increment.LargeGone {
				delete(big, db)
			}
		}
		for _, e := range fs.nativeEntriesFromZip(zr) {
			byName[tablekey.In(e.Database, e.Table)] = e.steps[0].file
			if a.BaseID == "" {
				a.Tables = append(a.Tables, increment.Table{Name: e.Table, Whole: true})
			}
		}
		chain, zips, files, larges = append(chain, a), append(zips, zr), append(files, byName), append(larges, big)
	}
	if err := increment.CheckChain(chain); err != nil {
		return nil, err
	}

	d := &nativeData{last: zips[len(zips)-1], plain: plain}
	if len(chain) == 1 {
		d.entries = fs.nativeEntriesFromZip(d.last)
		var err error
		if d.columns, d.extensionRows, err = fs.nativeColumnsFromZip(d.last); err != nil {
			return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s: %w", path, err))
		}
		for _, db := range slices.Sorted(maps.Keys(larges[0])) {
			d.large = append(d.large, *larges[0][db])
		}
		if len(d.entries) == 0 && len(d.large) == 0 {
			return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("no <database>/<table>.native entries found in %s", path))
		}
		return d, nil
	}

	loads, err := increment.Plan(chain)
	if err != nil {
		return nil, err
	}
	var columns []map[string][]config.Column
	var conditions []map[string]string
	for i, zr := range zips {
		c, x, err := fs.nativeColumnsFromZip(zr)
		if err != nil {
			return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s: %w", chain[i].Path, err))
		}
		columns, conditions = append(columns, c), append(conditions, x)
	}
	db := chain[0].Databases[0]
	d.columns, d.extensionRows = map[string][]config.Column{}, map[string]string{}
	for _, l := range loads {
		e := nativeEntry{Database: db, Table: l.Table}
		name := tablekey.In(db, l.Table)
		for _, s := range l.Steps {
			step := nativeStep{drop: s.Drop}
			if s.Rows {
				if step.file = files[s.Archive][name]; step.file == nil {
					return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s says that it holds rows of %s, and does not", chain[s.Archive].Path, l.Table))
				}
				if c, ok := columns[s.Archive][name]; ok {
					d.columns[name] = c
				}
				if x, ok := conditions[s.Archive][name]; ok {
					d.extensionRows[name] = x
				}
			}
			e.steps = append(e.steps, step)
		}
		d.entries = append(d.entries, e)
	}
	at, err := increment.PlanLarge(chain)
	if err != nil && fs.wantsLarge {
		return nil, err
	}
	if err == nil && at >= 0 {
		d.large = append(d.large, *larges[at][db])
	}
	if len(d.entries) == 0 && len(d.large) == 0 {
		return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s says that the database had no tables, and there are no large objects to load; there is nothing to do", chain[len(chain)-1].Path))
	}
	return d, nil
}

// nativeLarge is the two entries of a database's large objects.
type nativeLarge struct {
	Database   string
	list, data *zip.File
	largeobject.Header
}

func addLarge(big map[string]*nativeLarge, db, name string, f *zip.File) error {
	l := big[db]
	if l == nil {
		l = &nativeLarge{Database: db}
		big[db] = l
	}
	at := &l.list
	if name == largeobject.DataEntry {
		at = &l.data
	}
	if *at != nil {
		return fmt.Errorf("it has two entries %s", f.Name)
	}
	*at = f
	return nil
}

// check reads the first line of the list, and says what it means.
func (l *nativeLarge) check(isIncrement bool) (increment.Large, error) {
	if l.list == nil {
		return 0, fmt.Errorf("it has the content of large objects of %s and no list of them", l.Database)
	}
	r, err := l.list.Open()
	if err != nil {
		return 0, err
	}
	defer r.Close()
	list, err := largeobject.OpenList(r)
	if err != nil {
		return 0, err
	}
	l.Header = list.Header
	switch {
	case l.Held == largeobject.HeldNone && !isIncrement:
		return 0, fmt.Errorf("%s says that nothing changed, and this is no increment", l.list.Name)
	case l.Held == largeobject.HeldNone:
		return increment.LargeUnchanged, nil
	case l.Count == 0:
		return increment.LargeGone, nil
	case l.data == nil:
		return 0, fmt.Errorf("it has a list of large objects of %s and not their content", l.Database)
	}
	return increment.LargeHeld, nil
}

// rebuildsMVData reports whether the dump that is restored was made with
// --rebuild-mv-data.
func (d *nativeData) rebuildsMVData() bool { return formatver.NativeRebuildsMVData(d.last.Comment) }

// moment is when the last archive was finished, for a person.
func (d *nativeData) moment() string {
	for _, f := range d.last.File {
		if strings.HasSuffix(f.Name, "/"+increment.Entry) {
			return f.Modified.Local().Format("2006-01-02 15:04:05 MST")
		}
	}
	return "an unknown time"
}
