package compress

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/schema"
	"github.com/littlebitlabs/dbdr/internal/store"
)

// RowFiles writes the .dbdata files of one database's portable dump: one
// for its small tables together, and one for each large table.
//
// The small ones come first, and their file is closed before a large one
// is begun: a dump that can be resumed (issue #36) can then record a
// table as finished without another file being half written.
type RowFiles struct {
	base    string
	version int
	cfg     *config.Config
	files   []string
	group   *rowFile
	current *rowFile
	created Created
}

type rowFile struct {
	path string
	out  io.WriteCloser
	kept *resume.Output
	buf  *bufio.Writer
	pw   *portable.Writer
}

// rowBuffer is the size of the buffer rows are written through.
// portable.Writer makes many small writes for each row, and without a
// buffer each is a system call: about 65 times slower, measured on
// 100,000 rows.
const rowBuffer = 1 << 20

// NewRowFiles writes the rows of tables to files named after base, in this
// format version.
func NewRowFiles(base string, cfg *config.Config, version int) *RowFiles {
	return &RowFiles{base: EnsureExt(base, ".dbdata"), cfg: cfg, version: version}
}

// Section is the name t has in these files.
func (r *RowFiles) Section(t schema.Table) string { return portable.SectionName(r.version, t) }

// alreadyWritten is the error for a path that is one of files, which this
// dump has written before: opening it would empty it (bug 0021). Two
// names that differ only in case are one file on some disks, and the
// table "b_c" of database a is named like the table "c" of database a_b.
func (r *RowFiles) alreadyWritten(path string, files []string) error {
	switch r.cfg.Compression {
	case config.CompressionGzip:
		path += ".gz"
	case config.CompressionZip:
		path += ".zip"
	}
	if len(r.cfg.EncryptTo) > 0 {
		path += envelope.Ext
	}
	for _, have := range files {
		if have == path || strings.EqualFold(have, path) && sameFile(have, path) {
			return fmt.Errorf("%s would overwrite %s, which this dump has just written: to this disk the two names are one. Raise --fetch-batch-size above the tables' row counts, so that they share a file, or dump them apart, with --include-table or one database at a time", path, have)
		}
	}
	return nil
}

// sameFile reports whether two paths are one file on disk, finished or
// not. Objects have no such aliases.
func sameFile(a, b string) bool {
	for _, end := range []string{"", store.Partial} {
		x, err1 := os.Stat(a + end)
		y, err2 := os.Stat(b + end)
		if err1 == nil && err2 == nil && os.SameFile(x, y) {
			return true
		}
	}
	return false
}

func (r *RowFiles) open(path string) (*rowFile, error) {
	f := &rowFile{}
	var err error
	if r.cfg.Resume != nil {
		if f.kept, err = r.cfg.Resume.Create(path, r.cfg.EncryptTo); err == nil {
			f.out, f.path = f.kept, f.kept.Path()
		}
	} else {
		f.out, f.path, err = Open(path, r.cfg.Compression, r.cfg.EncryptTo...)
	}
	if err != nil {
		return nil, fmt.Errorf("create %q: %w", path, err)
	}
	r.created.Add(f.path)
	f.buf = bufio.NewWriterSize(f.out, rowBuffer)
	f.pw = portable.NewWriter(f.buf)
	f.pw.SetVersion(r.version)
	r.cfg.Report.NeedsVersion(r.version)
	if f.kept != nil && f.kept.Size() > 0 {
		f.pw = portable.ContinueWriter(f.buf, r.version)
	}
	return f, nil
}

func (f *rowFile) close() error {
	if f.kept != nil && f.kept.Closed() {
		return nil
	}
	err := f.pw.Close()
	if err == nil {
		err = f.buf.Flush()
	}
	if err != nil {
		_ = f.out.Close()
		return fmt.Errorf("write %q: %w", f.path, err)
	}
	if err := f.out.Close(); err != nil {
		return fmt.Errorf("finalize %q: %w", f.path, err)
	}
	return nil
}

func (r *RowFiles) add(path string) {
	for _, p := range r.files {
		if p == path {
			return
		}
	}
	r.files = append(r.files, path)
}

// Small returns the writer for a table that shares the group's file. It
// returns nil if an earlier run has closed that file: the table then
// needs one of its own.
func (r *RowFiles) Small() (*portable.Writer, error) {
	if r.group == nil {
		if err := r.alreadyWritten(r.base, r.cfg.Report.Paths()); err != nil {
			return nil, err
		}
		var err error
		if r.group, err = r.open(r.base); err != nil {
			return nil, err
		}
		r.add(r.group.path)
	}
	if r.group.kept != nil && r.group.kept.Closed() {
		return nil, nil
	}
	r.current = r.group
	return r.group.pw, nil
}

// SmallDone closes the group's file.
func (r *RowFiles) SmallDone() error {
	if r.group == nil {
		// An earlier run may have finished every table of the file, and
		// not the file.
		if !r.cfg.Resume.Unfinished(r.base, r.cfg.EncryptTo) {
			return nil
		}
		if _, err := r.Small(); err != nil {
			return err
		}
	}
	return r.group.close()
}

// Large returns the writer for a table with a file of its own.
func (r *RowFiles) Large(t schema.Table) (*portable.Writer, error) {
	path := InsertSuffix(r.base, r.Section(t))
	if slices.Contains(r.cfg.PortableGroups, path) {
		// Also if that database has no small table and so no such file: a
		// restore would take this one for it.
		return nil, fmt.Errorf("the file of table %s would be %s, which is the name for the small tables of another database of this dump. Dump one database at a time, or raise --fetch-batch-size above the table's row count", t.Name, path)
	}
	if err := r.alreadyWritten(path, append(r.cfg.Report.Paths(), r.files...)); err != nil {
		return nil, err
	}
	f, err := r.open(path)
	if err != nil {
		return nil, err
	}
	r.current = f
	r.add(f.path)
	return f.pw, nil
}

// TableDone ends the table begun last. It returns the file's path if the
// table has one of its own.
func (r *RowFiles) TableDone(ctx context.Context, database, table string, t resume.Finished) (own string, err error) {
	f := r.current
	t.Names = r.version
	if f != r.group {
		if err := f.close(); err != nil {
			return "", err
		}
		own = f.path
	} else if f.kept != nil {
		if err := f.buf.Flush(); err != nil {
			return "", err
		}
	}
	return own, r.cfg.Resume.TableDone(ctx, f.kept, database, table, t)
}

// Skip takes over a table an earlier run has finished.
func (r *RowFiles) Skip(t *resume.Finished) { r.add(t.File) }

// Files are the files written.
func (r *RowFiles) Files() []string { return r.files }

// Abort removes every file of a dump that failed: a .dbdata file cut off
// in a table still decodes as a clean, shorter stream, and `dbdr
// restore` would load it as if it were complete (bug 0001). Those of a
// dump that can be resumed stay, under another name.
func (r *RowFiles) Abort() {
	if r.cfg.Resume != nil {
		return
	}
	for _, f := range []*rowFile{r.group, r.current} {
		if f != nil {
			_ = f.out.Close()
		}
	}
	_ = r.created.RemoveAll()
	r.files = nil
}
