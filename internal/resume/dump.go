package resume

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/increment"
	"github.com/littlebitlabs/dbdr/internal/report"
	"github.com/littlebitlabs/dbdr/internal/store"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// Dump is the state of a dump made with --resume. A nil *Dump is a dump
// made without: nothing is finished and nothing is kept.
type Dump struct {
	f     *file
	state dumpState
	found bool

	// AfterTable, if set, is called when a table's rows are written and
	// before the table is recorded as finished.
	AfterTable func(ctx context.Context, database, table string) error

	open  map[string]*Output
	saved time.Time
	cost  time.Duration
	kept  bool // a state has been written, by this run or an earlier one
	safe  int  // how many finished tables it names
}

type dumpState struct {
	head
	Report    *report.Run          `json:"report"`
	Databases []string             `json:"finished_databases,omitempty"`
	Files     []string             `json:"files,omitempty"` // of the finished databases
	Tables    map[string]*Finished `json:"finished_tables"`
	// LargeObjects are the databases whose large objects are written.
	LargeObjects []string               `json:"finished_large_objects,omitempty"`
	Outputs      map[string]outputState `json:"outputs"`
	// Whole is true when all outputs are, and the run was giving them
	// their names.
	Whole bool `json:"whole,omitempty"`
}

// Finished is what is recorded of a table whose rows are written.
type Finished struct {
	// Shape identifies the table's definition as it was read.
	Shape string `json:"shape"`
	// File is the output the table is in.
	File string `json:"file"`
	// Names is the format version its name in a portable file is of.
	Names int `json:"names,omitempty"`
	// Columns is the table's column list, for a native archive.
	Columns []Column `json:"columns,omitempty"`
	// Layer is what an increment holds of the table.
	Layer *increment.Table `json:"layer,omitempty"`
}

// Column is a column of a native archive's column list.
type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// outputState is how far one output is whole.
type outputState struct {
	store.State
	Content int64 `json:"content"` // the same, before encryption
	// Series and Containers are the position of an encrypted output.
	Series     string `json:"series,omitempty"`
	Containers int    `json:"containers,omitempty"`
	// Entries are the headers of a zip archive's entries.
	Entries []*zip.FileHeader `json:"entries,omitempty"`
}

// OpenDump opens the state at path, or prepares one.
func OpenDump(path, dbdrVersion string, now time.Time, s Settings) (*Dump, error) {
	d := &Dump{open: map[string]*Output{}}
	want := head{Version: version, Command: "dump", DbdrVersion: dbdrVersion, Settings: s, Runs: []time.Time{now}}
	var err error
	if d.f, d.found, err = open(path, &d.state, &d.state.head, want); err != nil {
		return nil, err
	}
	d.kept, d.safe = d.found, len(d.state.Tables)
	if d.state.Tables == nil {
		d.state.Tables = map[string]*Finished{}
	}
	if d.state.Outputs == nil {
		d.state.Outputs = map[string]outputState{}
	}
	return d, nil
}

// Continues reports whether an earlier run is being gone on with.
func (d *Dump) Continues() bool { return d != nil && d.found }

// Report is the record the earlier run left, or nil.
func (d *Dump) Report() *report.Run { return d.state.Report }

// SetReport names the record that is saved with the state.
func (d *Dump) SetReport(r *report.Run) { d.state.Report = r }

// Runs is when each run began, this one last.
func (d *Dump) Runs() []time.Time { return d.state.Runs }

// Files are the files of the finished databases.
func (d *Dump) Files() []string { return d.state.Files }

func key(database, table string) string { return tablekey.In(database, table) }

// FinishedTables is how many tables a later run would find finished.
func (d *Dump) FinishedTables() int { return d.safe }

// DatabaseFinished reports whether nothing of database is left to do.
func (d *Dump) DatabaseFinished(database string) bool {
	if d == nil {
		return false
	}
	for _, n := range d.state.Databases {
		if n == database {
			return true
		}
	}
	return false
}

// Begun reports whether tables of database are finished, but not all.
func (d *Dump) Begun(database string) bool {
	if d == nil || d.DatabaseFinished(database) {
		return false
	}
	for k := range d.state.Tables {
		if strings.HasPrefix(k, tablekey.Prefix(database)) {
			return true
		}
	}
	return d.LargeObjectsFinished(database)
}

// CheckTables compares the finished tables of database with the tables
// it has now, by name and shape. One that is gone or was changed cannot
// be in the same dump as what is still to be read.
func (d *Dump) CheckTables(database string, shapes map[string]string) error {
	if d == nil {
		return nil
	}
	for k, t := range d.state.Tables {
		name, ok := strings.CutPrefix(k, tablekey.Prefix(database))
		if !ok {
			continue
		}
		shape, there := shapes[name]
		switch {
		case !there:
			return refuse("--resume=%s cannot be continued: %s.%s is in the dump already and is no longer in the database. Delete the file to start from the beginning", d.f.path, database, name)
		case shape != t.Shape:
			return refuse("--resume=%s cannot be continued: %s.%s is in the dump already and its definition has changed since. Delete the file to start from the beginning", d.f.path, database, name)
		}
	}
	return nil
}

// CheckNames refuses to go on with a portable dump of database whose
// finished tables are of another format version than the rest needs: a
// table was added or removed that decides how they are named, or a value
// that only formatver.WideValues holds. It returns the version to go on
// with, which is that one if the dump began with it.
func (d *Dump) CheckNames(database string, version int) (int, error) {
	if d == nil {
		return version, nil
	}
	for k, t := range d.state.Tables {
		if strings.HasPrefix(k, tablekey.Prefix(database)) && t.Names == formatver.WideValues {
			version = t.Names
		}
	}
	for k, t := range d.state.Tables {
		if !strings.HasPrefix(k, tablekey.Prefix(database)) || t.Names == version {
			continue
		}
		if version == formatver.WideValues {
			return 0, refuse("--resume=%s cannot be continued: a table of %s now needs format version %d, for a date before 1677 or after 2262, an array of arrays, a NULL inside an array, or a numeric column without a precision, and the finished ones are of version %d. Delete the file to start from the beginning", d.f.path, database, version, t.Names)
		}
		return 0, refuse("--resume=%s cannot be continued: since it was interrupted, a table that decides how the dump names its tables was created or dropped in %s (one outside the schema public, or with a special character in its name). Delete the file to start from the beginning", d.f.path, database)
	}
	return version, nil
}

// Finished returns what is recorded of a table, or nil if it is still to
// be read.
func (d *Dump) Finished(database, table string) *Finished {
	if d == nil {
		return nil
	}
	return d.state.Tables[key(database, table)]
}

// saveShare keeps the time spent on saving to about a tenth: a state is
// not saved while less than this many times the cost of the last save has
// passed. It matters for a database of thousands of small tables.
var saveShare time.Duration = 10

// TableDone records that a table's rows are in o. The state on disk says
// so once o is durable up to here.
func (d *Dump) TableDone(ctx context.Context, o *Output, database, table string, t Finished) error {
	if d == nil {
		return nil
	}
	if d.AfterTable != nil {
		if err := d.AfterTable(ctx, database, table); err != nil {
			return err
		}
	}
	t.File = o.path
	d.state.Tables[key(database, table)] = &t
	if time.Since(d.saved) < saveShare*d.cost {
		return nil
	}
	if ok, err := o.settle(); err != nil || !ok {
		return err
	}
	return d.save()
}

// LargeObjectsDone is TableDone for the large objects of database, which are
// written after all of its tables.
func (d *Dump) LargeObjectsDone(o *Output, database string) error {
	if d == nil {
		return nil
	}
	d.state.LargeObjects = append(d.state.LargeObjects, database)
	if ok, err := o.settle(); err != nil || !ok {
		return err
	}
	return d.save()
}

// LargeObjectsFinished reports whether the large objects of database are
// written.
func (d *Dump) LargeObjectsFinished(database string) bool {
	return d != nil && slices.Contains(d.state.LargeObjects, database)
}

// CheckNoneNew refuses to go on if a table of database is still to be read
// though its large objects are written: it was created since, and its rows can
// refer to objects that the dump does not have.
func (d *Dump) CheckNoneNew(database string, tables []string) error {
	if !d.LargeObjectsFinished(database) {
		return nil
	}
	for _, t := range tables {
		if d.Finished(database, t) == nil {
			return refuse("--resume=%s cannot be continued: %s.%s was created since, and the large objects of the database, which its rows may refer to, are in the dump already. Delete the file to start from the beginning", d.f.path, database, t)
		}
	}
	return nil
}

// DatabaseDone records that database is finished: its outputs are closed,
// and these are its files.
func (d *Dump) DatabaseDone(database string, files []string) error {
	if d == nil {
		return nil
	}
	d.state.Databases = append(d.state.Databases, database)
	d.state.Files = append(d.state.Files, files...)
	return d.save()
}

// AllWritten records that every output is whole, and takes up those that
// earlier runs finished, so that store.Commit gives all their names.
func (d *Dump) AllWritten() error {
	if d == nil {
		return nil
	}
	for p := range d.state.Outputs {
		if d.open[p] == nil {
			if _, err := d.reopen(p, nil); err != nil {
				return err
			}
		}
	}
	d.state.Whole = true
	return d.save()
}

// Whole reports whether the earlier run had written everything, and only
// had to give the outputs their names.
func (d *Dump) Whole() bool { return d != nil && d.state.Whole }

func (d *Dump) save() error {
	start := time.Now()
	for p, o := range d.open {
		st, err := o.state()
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		d.state.Outputs[p] = st
	}
	if err := d.f.save(&d.state); err != nil {
		return err
	}
	d.kept, d.safe = true, len(d.state.Tables)
	d.saved, d.cost = time.Now(), time.Since(start)
	return nil
}

// Fail ends a run that failed. It reports whether there is something for
// a later run to go on with. If not, nothing is left behind.
func (d *Dump) Fail() bool {
	if d.kept {
		for p := range d.open {
			if _, ok := d.state.Outputs[p]; !ok {
				_ = store.Remove(p) // begun, and with nothing finished in it
			}
		}
		store.Suspend()
		d.f.close(false)
		return true
	}
	d.f.close(true)
	return false
}

// Path is the state file's path.
func (d *Dump) Path() string { return d.f.path }

// NotState refuses a file of the dump that would have the state file's
// name: the state is deleted at the end, and the dump would be with it.
func (d *Dump) NotState(path string) error {
	if store.IsRemote(path) {
		return nil
	}
	a, err1 := filepath.Abs(path)
	b, err2 := filepath.Abs(d.f.path)
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	if a == b || a+store.Partial == b || a == b+".lock" {
		return exitcode.Wrap(exitcode.Usage, fmt.Errorf("--resume=%s is the name of a file of the dump; give the state a name of its own", d.f.path))
	}
	return nil
}

// Succeed ends a run whose dump is complete.
func (d *Dump) Succeed() { d.f.close(true) }

// Output is one file or object of a dump made with --resume. What is
// written to it is encrypted if the dump is.
type Output struct {
	path   string
	kept   store.Kept
	series *envelope.Series
	size   int64
	closed bool

	// Entries are the headers of the entries a zip archive holds so far.
	Entries []*zip.FileHeader
}

// Create starts the output path, or takes it up where the state says it
// is whole. With keys, path gets the extension of an encrypted file.
func (d *Dump) Create(path string, to []*envelope.PublicKey) (*Output, error) {
	path = outputPath(path, to)
	if _, ok := d.state.Outputs[path]; ok && d.open[path] == nil {
		return d.reopen(path, to)
	}
	return d.create(path, to)
}

// CreateAnew starts the output path from the beginning, also if an
// earlier run had written it.
func (d *Dump) CreateAnew(path string, to []*envelope.PublicKey) (*Output, error) {
	path = outputPath(path, to)
	if st, ok := d.state.Outputs[path]; ok {
		// Taken up only to be given up: an object's old upload would
		// otherwise stay with the service. If it is gone, so much the
		// better.
		if _, err := store.Reopen(st.State); err == nil {
			if err := store.Remove(path); err != nil {
				return nil, err
			}
		}
		delete(d.state.Outputs, path)
	}
	return d.create(path, to)
}

// Wrote reports whether the dump has an output named path.
func (d *Dump) Wrote(path string) bool {
	_, saved := d.state.Outputs[path]
	return saved || d.open[path] != nil
}

// Unfinished reports whether an earlier run left the output path open.
func (d *Dump) Unfinished(path string, to []*envelope.PublicKey) bool {
	if d == nil {
		return false
	}
	st, ok := d.state.Outputs[outputPath(path, to)]
	return ok && !st.Closed
}

func outputPath(path string, to []*envelope.PublicKey) string {
	if len(to) > 0 && !strings.HasSuffix(path, envelope.Ext) {
		path += envelope.Ext
	}
	return path
}

func (d *Dump) create(path string, to []*envelope.PublicKey) (*Output, error) {
	if err := d.NotState(path); err != nil {
		return nil, err
	}
	k, err := store.CreateKept(path)
	if err != nil {
		return nil, err
	}
	o := &Output{path: path, kept: k}
	if len(to) > 0 {
		if o.series, err = envelope.NewSeries(k, to, "", 0); err != nil {
			return nil, err
		}
	}
	d.open[path] = o
	return o, nil
}

func (d *Dump) reopen(path string, to []*envelope.PublicKey) (*Output, error) {
	st := d.state.Outputs[path]
	k, err := store.Reopen(st.State)
	if err != nil {
		return nil, refuse("--resume=%s cannot be continued: %v. Delete the file to start from the beginning", d.f.path, err)
	}
	o := &Output{path: path, kept: k, size: st.Content, closed: st.Closed, Entries: st.Entries}
	if st.Series != "" && !st.Closed {
		if o.series, err = envelope.NewSeries(k, to, st.Series, st.Containers); err != nil {
			return nil, err
		}
	}
	d.open[path] = o
	return o, nil
}

// Path is the name the output will have.
func (o *Output) Path() string { return o.path }

// Size is how much was written, before encryption.
func (o *Output) Size() int64 { return o.size }

// Closed reports whether the output is whole.
func (o *Output) Closed() bool { return o.closed }

func (o *Output) Write(p []byte) (int, error) {
	if o.closed {
		return 0, errors.New(o.path + ": the output is closed")
	}
	var w io.Writer = o.kept
	if o.series != nil {
		w = o.series
	}
	n, err := w.Write(p)
	o.size += int64(n)
	return n, err
}

func (o *Output) settle() (bool, error) {
	if o.closed {
		return true, nil
	}
	if o.series != nil {
		if err := o.series.EndPart(); err != nil {
			return false, err
		}
	}
	return o.kept.Settle()
}

func (o *Output) state() (outputState, error) {
	st, err := o.kept.State()
	if err != nil {
		return outputState{}, err
	}
	s := outputState{State: st, Content: o.size, Entries: o.Entries}
	if o.series != nil {
		s.Series, s.Containers = o.series.Position()
	}
	return s, nil
}

// Close ends the output. It has its name once the run is finished.
func (o *Output) Close() error {
	if o.closed {
		return nil
	}
	if o.series != nil {
		if err := o.series.Close(); err != nil {
			return err
		}
	}
	if err := o.kept.Close(); err != nil {
		return err
	}
	o.closed = true
	return nil
}

// Forget gives up the state file as the end of a killed process would,
// for tests.
func Forget(d *Dump) { _ = d.f.lock.Close() }

// SaveAlways makes every finished table save the state, for tests.
func SaveAlways() { saveShare = 0 }
