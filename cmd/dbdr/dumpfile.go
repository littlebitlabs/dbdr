package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/dumper"
	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/portable"
	"github.com/littlebitlabs/dbdr/internal/safe"
	"github.com/littlebitlabs/dbdr/internal/schema"
	"github.com/littlebitlabs/dbdr/internal/store"
)

// dumpFiles opens the files of a dump for reading, encrypted or not
// (issue #28). A file stays open until close, and is opened once: what
// was checked is what is read later. Every error it returns names the
// file.
type dumpFiles struct {
	key  *envelope.PrivateKey // --decrypt-key, or nil
	open map[string]*dumpFile

	engine config.DatabaseType // the one restored into

	// Of a portable dump, set by checkFormatVersions: the .dbdata files to
	// load, their highest format version, the tables the manifest lists
	// (nil without one), and which table a section is of.
	rows    []string
	version int
	known   []schema.Table
	resolve portable.Resolver

	// Of a native dump, set by checkLoad: tables not to be loaded.
	leaveOut []dumper.TableRef
	// wantsLarge says whether this run is to load large objects, and large
	// are those (see chooseLarge).
	wantsLarge bool
	large      []nativeLarge
	// tables are those of a portable restore, as the backend names them.
	tables []dumper.TableRef
}

// dumpFile is the plain content of one file of a dump.
type dumpFile struct {
	io.ReaderAt
	size      int64
	encrypted bool
	f         store.File
}

func newDumpFiles(key *envelope.PrivateKey) *dumpFiles {
	return &dumpFiles{key: key, open: map[string]*dumpFile{}}
}

func (fs *dumpFiles) close() {
	for _, d := range fs.open {
		_ = d.f.Close()
	}
	fs.open = map[string]*dumpFile{}
}

// get opens path. An encrypted file is authenticated from its first
// chunk to its last before get returns, so nothing of a file that was
// altered or cut short, or that the key does not open, is ever used. It
// is known by its content, not by its name.
//
// With a key given, a plain file is refused: whoever can write where the
// dumps are kept could otherwise put one in the place of an encrypted
// one.
func (fs *dumpFiles) get(path string) (*dumpFile, error) {
	if d, ok := fs.open[path]; ok {
		return d, nil
	}
	if err := refusePartial(path); err != nil {
		return nil, err
	}
	f, err := store.Open(path)
	if err != nil {
		return nil, err
	}
	d, err := fs.read(path, f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	fs.open[path] = d
	return d, nil
}

func (fs *dumpFiles) read(path string, f store.File) (*dumpFile, error) {
	start := make([]byte, len(envelope.Magic))
	n, err := f.ReadAt(start, 0)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if !envelope.IsContainer(start[:n]) {
		if fs.key != nil {
			return nil, exitcode.Wrap(exitcode.Archive, fmt.Errorf("%s is not an encrypted file, and --decrypt-key was given. If it is meant to be plain, leave --decrypt-key out", path))
		}
		return &dumpFile{ReaderAt: f, size: f.Size(), f: f}, nil
	}
	r, err := envelope.NewReader(path, f, f.Size(), fs.key)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(safe.Stderr, "checking encrypted file %s (%s)...\n", path, human(f.Size()))
	if err := r.Verify(); err != nil {
		return nil, err
	}
	return &dumpFile{ReaderAt: r, size: r.Size(), encrypted: true, f: f}, nil
}

// encrypted is how many of the open files are encrypted.
func (fs *dumpFiles) encrypted() int {
	n := 0
	for _, d := range fs.open {
		if d.encrypted {
			n++
		}
	}
	return n
}

// reader reads the content from its start.
func (d *dumpFile) reader() io.Reader { return io.NewSectionReader(d, 0, d.size) }

// readAll returns the content of path. A pipe has no positions to read
// at, so it is read as it is, and only when nothing has to be decrypted.
func (fs *dumpFiles) readAll(path string) ([]byte, error) {
	if info, err := os.Stat(path); err == nil && !store.IsRemote(path) && !info.Mode().IsRegular() && fs.key == nil {
		return os.ReadFile(path)
	}
	d, err := fs.get(path)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(d.reader())
}

// plainName is a dump file's name without the extension encryption adds:
// the name that says what is in it.
func plainName(path string) string { return strings.TrimSuffix(path, envelope.Ext) }

func isPortableSchema(path string) bool { return strings.HasSuffix(plainName(path), ".dbschema") }
func isPortableData(path string) bool   { return strings.HasSuffix(plainName(path), ".dbdata") }

// refusePartial refuses a file of a dump that was interrupted and can be
// resumed: it lacks tables, and may not say so.
func refusePartial(path string) error {
	if strings.HasSuffix(path, store.Partial) {
		return exitcode.Wrap(exitcode.Refused, fmt.Errorf("%s belongs to a dump that is not finished. Run the dump's command again, with its --resume, to finish it", path))
	}
	return nil
}
