// Package increment is what a dump made with --base knows of the dump
// before it, and what a restore makes of a full dump and its increments
// (issue #35; docs/design/0035-incremental.md).
package increment

import (
	"fmt"
	"io"
	"slices"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/jsonentry"
	"github.com/littlebitlabs/dbdr/internal/report"
)

// Entry is the name, inside a database's folder of an increment's
// archive, of the entry that holds its Layer.
const Entry = "increment.json"

// Layer says what an increment's archive holds of a database: every
// table the database had is listed.
type Layer struct {
	Version int     `json:"version"`
	Tables  []Table `json:"tables"`
}

// Table is one table of a Layer. A table that is not Whole and has
// nothing Replaced or Gone is as it was in the dump before.
type Table struct {
	Name string `json:"name"`
	// Whole: all of the table's rows are in this archive.
	Whole bool `json:"whole,omitempty"`
	// Replaced are the partitions whose rows are in this archive, and
	// Gone those that are no longer there.
	Replaced []string `json:"replaced,omitempty"`
	Gone     []string `json:"gone,omitempty"`
}

// Unchanged reports whether the archive has nothing of the table.
func (t *Table) Unchanged() bool { return !t.Whole && len(t.Replaced) == 0 && len(t.Gone) == 0 }

// Write writes the layer's JSON.
func Write(w io.Writer, tables []Table) error {
	return jsonentry.Encode(w, Entry, Layer{Version: 1, Tables: tables}, "Too many partitions changed for an increment: take a full dump")
}

// Read reads it back.
func Read(r io.Reader) ([]Table, error) {
	var l Layer
	if err := jsonentry.Decode(r, Entry, &l); err != nil {
		return nil, err
	}
	if l.Version != 1 {
		return nil, fmt.Errorf("%s has version %d, which this dbdr does not know", Entry, l.Version)
	}
	return l.Tables, nil
}

// Base is the dump an increment is made on top of. A nil *Base is a full
// dump's.
type Base struct{ run *report.Run }

// NewBase checks that run can be the base of a dump of engine.
func NewBase(path string, run *report.Run, engine string) (*Base, error) {
	refuse := func(format string, args ...any) (*Base, error) {
		return nil, exitcode.Wrap(exitcode.Refused, fmt.Errorf("--base=%s: %s; nothing was written", path, fmt.Sprintf(format, args...)))
	}
	switch {
	case run.Engine != engine:
		return refuse("it is a dump of %s, and this is one of %s", run.Engine, engine)
	case run.Format != "native":
		return refuse("it is in the format %s, and an increment needs a base made with --format=native", run.Format)
	case run.DumpID == "":
		return refuse("it was made by dbdr %s, which did not record what an increment needs. Take a full dump first", run.DbdrVersion)
	}
	if engine == "postgres" {
		tables, known := 0, 0
		for _, d := range run.Databases {
			for _, t := range d.Tables {
				tables++
				if t.Fingerprint != "" {
					known++
				}
			}
			if d.LargeObjects != nil && d.LargeObjects.Count > 0 {
				tables++
				if d.LargeObjects.Fingerprint != "" {
					known++
				}
			}
		}
		if tables > 0 && known == 0 {
			return refuse("it does not say what its tables held. For PostgreSQL, take the full dump with --manifest-checksums, and with --encrypt-to also with --fingerprint-key")
		}
	}
	return &Base{run: run}, nil
}

// ID is the base's dump ID.
func (b *Base) ID() string {
	if b == nil {
		return ""
	}
	return b.run.DumpID
}

// Has reports whether the base holds tables or large objects of database. If
// not, the database is dumped as in a full dump.
func (b *Base) Has(database string) bool {
	return b != nil && (len(b.tables(database)) > 0 || b.LargeObjects(database) != nil)
}

// LargeObjects returns what the base recorded of the large objects of
// database, or nil if it has none.
func (b *Base) LargeObjects(database string) *report.LargeObjects {
	if b == nil {
		return nil
	}
	for _, d := range b.run.Databases {
		if d.Name == database && d.LargeObjects != nil && d.LargeObjects.Count > 0 {
			return d.LargeObjects
		}
	}
	return nil
}

// TakesEscapedNames refuses a base whose archive names a table "a.b.c",
// if a schema of the database is "a.b" by now: its rows and those of
// another table could be taken for one.
func (b *Base) TakesEscapedNames(database string) error {
	if !b.Has(database) || b.run.FormatVersion >= formatver.EscapedNames {
		return nil
	}
	return exitcode.Wrap(exitcode.Refused, fmt.Errorf("database %q, or a schema of it, has a dot, a slash or a percent sign in its name, and the base was made by dbdr %s without the names being escaped. Take a full dump first; nothing was written", database, b.run.DbdrVersion))
}

// Records reports whether the base says of any table of database what its
// partitions held.
func (b *Base) Records(database string) bool {
	return b != nil && slices.ContainsFunc(b.tables(database), func(t report.Table) bool { return t.Definition != "" })
}

func (b *Base) tables(database string) []report.Table {
	for _, d := range b.run.Databases {
		if d.Name == database {
			return d.Tables
		}
	}
	return nil
}

// Table returns what the base recorded of a table, or nil.
func (b *Base) Table(database, name string) *report.Table {
	if b == nil {
		return nil
	}
	tables := b.tables(database)
	for i := range tables {
		if tables[i].Name == name {
			return &tables[i]
		}
	}
	return nil
}

// Compare says what an increment must hold of a table that base recorded
// and that has these partitions now. Only a partition with the same
// fingerprint in both is unchanged; one without a fingerprint never is.
func Compare(name string, base *report.Table, definition string, now []report.Partition) Table {
	whole := Table{Name: name, Whole: true}
	if base == nil || definition == "" || base.Definition != definition {
		return whole
	}
	before := map[string]string{}
	for _, p := range base.Partitions {
		before[p.ID] = p.Fingerprint
	}
	t := Table{Name: name}
	same := 0
	for _, p := range now {
		if fp, ok := before[p.ID]; ok && fp != "" && fp == p.Fingerprint {
			same++
		} else {
			t.Replaced = append(t.Replaced, p.ID)
		}
		delete(before, p.ID)
	}
	for id := range before {
		t.Gone = append(t.Gone, id)
	}
	slices.Sort(t.Gone)
	if same == 0 && !t.Unchanged() {
		return whole // nothing of the base is of use
	}
	return t
}

// Settled is the partitions to record for a table that was listed as
// before and, when it had been read, as after. What is not the same in
// both lists may have been read in either state, and gets no fingerprint.
func Settled(before, after []report.Partition) []report.Partition {
	was := map[string]string{}
	for _, p := range before {
		was[p.ID] = p.Fingerprint
	}
	var out []report.Partition
	for _, p := range after {
		if was[p.ID] != p.Fingerprint {
			p.Fingerprint = ""
		}
		delete(was, p.ID)
		out = append(out, p)
	}
	for id := range was {
		out = append(out, report.Partition{ID: id})
	}
	slices.SortFunc(out, func(a, b report.Partition) int {
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	return out
}

// Archive is one archive of a chain.
type Archive struct {
	Path      string
	DumpID    string
	BaseID    string // "" for a full dump
	Databases []string
	Tables    []Table // of a full dump, all whole
	// Large is what the archive says of the database's large objects.
	Large Large
}

// Large is what an archive says of the large objects of a database.
type Large int

const (
	LargeUnsaid    Large = iota // it has nothing about them
	LargeHeld                   // it has them all
	LargeUnchanged              // they are as in the dump before
	LargeGone                   // there are none any more
)

// PlanLarge returns the archive of a chain that has the large objects to
// load, or -1 if there are none. An archive that says nothing, after one that
// has some, was made by a dbdr that did not know them: they may be old, or
// gone.
func PlanLarge(chain []Archive) (int, error) {
	at := -1
	for i, a := range chain {
		switch {
		case a.Large == LargeHeld:
			at = i
		case a.Large == LargeGone:
			at = -1
		case a.Large == LargeUnchanged && at < 0:
			return -1, exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s says that the large objects did not change, and no archive before it holds them", a.Path))
		case a.Large == LargeUnsaid && at >= 0:
			return -1, exitcode.Wrap(exitcode.Refused, fmt.Errorf("%s holds large objects, and %s, made on top of it, does not say what became of them. Take a full dump, or restore without them (--large-objects=none). Nothing was changed", chain[at].Path, a.Path))
		}
	}
	return at, nil
}

// CheckChain refuses archives that are not a full dump followed by its
// increments, each made on top of the one before it.
func CheckChain(chain []Archive) error {
	refuse := func(format string, args ...any) error {
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf(format+". Nothing was changed", args...))
	}
	first := chain[0]
	if first.BaseID != "" {
		return refuse("%s is an increment and holds only what changed since the dump %s. Give the full dump as --data, and each increment after it with --increment, in order", first.Path, first.BaseID)
	}
	if len(chain) > 1 && first.DumpID == "" {
		return refuse("%s was made by a dbdr that knew no increments, so it is the base of none", first.Path)
	}
	for i := 1; i < len(chain); i++ {
		prev, a := chain[i-1], chain[i]
		switch {
		case a.BaseID == "":
			return refuse("%s is a full dump, not an increment. Restore it as --data", a.Path)
		case a.BaseID != prev.DumpID:
			for _, other := range chain {
				if other.DumpID == a.BaseID {
					return refuse("the increments are not in order: %s belongs directly after %s", a.Path, other.Path)
				}
			}
			return refuse("the chain is broken: %s was made on top of the dump %s, and the one before it here, %s, is %s. An increment between them is missing", a.Path, a.BaseID, prev.Path, prev.DumpID)
		case !slices.Equal(a.Databases, first.Databases):
			return refuse("%s holds the database %v, and %s holds %v", a.Path, a.Databases, first.Path, first.Databases)
		}
	}
	return nil
}

// Load is how one table is brought to its state in the last archive.
type Load struct {
	Table string
	Steps []Step
}

// Step drops partitions and then, if Rows, loads the table's rows from
// one archive.
type Step struct {
	Archive int // index in the chain
	Drop    []string
	Rows    bool
}

// Plan works out the loads for a chain that CheckChain accepts. The tables
// are those of the last archive.
func Plan(chain []Archive) ([]Load, error) {
	find := func(i int, name string) *Table {
		for j := range chain[i].Tables {
			if chain[i].Tables[j].Name == name {
				return &chain[i].Tables[j]
			}
		}
		return nil
	}
	last := len(chain) - 1
	var loads []Load
	for _, t := range chain[last].Tables {
		var steps []Step
		for i := last; ; i-- {
			var a *Table
			if i >= 0 {
				a = find(i, t.Name)
			}
			if a == nil {
				return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s says that %s did not change, and no archive before it holds the table", chain[last].Path, t.Name))
			}
			if a.Whole {
				steps = append(steps, Step{Archive: i, Rows: true})
				break
			}
			if !a.Unchanged() {
				drop := append(append([]string{}, a.Replaced...), a.Gone...)
				steps = append(steps, Step{Archive: i, Drop: drop, Rows: len(a.Replaced) > 0})
			}
		}
		slices.Reverse(steps)
		loads = append(loads, Load{Table: t.Name, Steps: steps})
	}
	return loads, nil
}
