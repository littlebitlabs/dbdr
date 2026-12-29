package compress

import (
	"archive/zip"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"math"
	"time"
	"unicode/utf8"

	"github.com/littlebitlabs/dbdr/internal/config"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/increment"
	"github.com/littlebitlabs/dbdr/internal/resume"
	"github.com/littlebitlabs/dbdr/internal/store"
	"github.com/littlebitlabs/dbdr/internal/tablekey"
)

// Archive writes the zip file of a native dump: one entry per table. In
// a dump made with --resume it can be taken up again after the last
// entry that was recorded as finished (issue #36).
type Archive struct {
	path   string
	out    io.WriteCloser
	kept   *resume.Output // out, if the dump can be resumed
	dump   *resume.Dump
	sink   *archiveSink
	zw     *zip.Writer
	method uint16
	entry  *archiveEntry // the one being written
	flate  *flate.Writer // used by one entry after the other

}

// archiveSink is where the zip writer writes. While an archive's
// directory is built again nothing goes on to the file.
type archiveSink struct {
	w      io.Writer
	replay bool
	n      int64
}

func (s *archiveSink) Write(p []byte) (int, error) {
	if s.replay {
		s.n += int64(len(p))
		return len(p), nil
	}
	n, err := s.w.Write(p)
	s.n += int64(n)
	return n, err
}

// CreateArchive starts the archive at path, or goes on with it, as
// cfg.Resume says. version is the format version its tables need.
func CreateArchive(path string, cfg *config.Config, version int) (*Archive, error) {
	a := &Archive{dump: cfg.Resume, method: zip.Store}
	if cfg.Compression == config.CompressionZip {
		a.method = zip.Deflate
	}
	var err error
	if a.dump != nil {
		a.kept, err = a.dump.Create(path, cfg.EncryptTo)
		if err == nil {
			a.out, a.path = a.kept, a.kept.Path()
		}
	} else {
		a.out, a.path, err = Create(path, cfg.EncryptTo...)
	}
	if err != nil {
		return nil, fmt.Errorf("create %q: %w", path, err)
	}
	a.sink = &archiveSink{w: a.out}
	a.zw = zip.NewWriter(a.sink)
	// The archive's format version travels as the zip comment, which a
	// dbdr from before versioning ignores (issue #33).
	dumpID, baseID := ids(cfg)
	rebuild := cfg.DatabaseType == config.ClickHouse && !cfg.DumpMVData
	if err := a.zw.SetComment(formatver.NativeComment(version, dumpID, baseID, rebuild)); err != nil {
		_ = a.Abort()
		return nil, err
	}
	if a.kept != nil && !a.kept.Closed() {
		if err := a.replay(); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// ids are the dump's ID and, for an increment, its base's.
func ids(cfg *config.Config) (dumpID, baseID string) {
	if cfg.Report != nil {
		dumpID = cfg.Report.DumpID
	}
	if cfg.Base.Has(cfg.Database) {
		baseID = cfg.Base.ID()
	}
	return dumpID, baseID
}

// Layer writes the entry that says what an increment holds of database,
// after its tables. A full dump has none.
func (a *Archive) Layer(cfg *config.Config, database string, tables []increment.Table) error {
	if !cfg.Base.Has(database) || a.Whole() {
		return nil
	}
	w, err := a.Entry(tablekey.Prefix(database) + increment.Entry)
	if err == nil {
		err = increment.Write(w, tables)
	}
	if err == nil {
		err = a.EndEntry()
	}
	return err
}

// replay brings the zip writer to where it was when the last finished
// entry had been written, by writing entries of the same names and sizes
// to nowhere.
func (a *Archive) replay() error {
	a.sink.replay = true
	defer func() { a.sink.replay = false }()
	zeros := make([]byte, 1<<20)
	for _, fh := range a.kept.Entries {
		h := *fh
		w, err := a.zw.CreateRaw(&h)
		if err != nil {
			return err
		}
		for left := h.CompressedSize64; left > 0; {
			n := min(left, uint64(len(zeros)))
			if _, err := w.Write(zeros[:n]); err != nil {
				return err
			}
			left -= n
		}
	}
	if err := a.zw.Flush(); err != nil {
		return err
	}
	if a.sink.n != a.kept.Size() {
		return fmt.Errorf("%s cannot be continued: its entries take %d bytes, and it has %d", a.path, a.sink.n, a.kept.Size())
	}
	return nil
}

// Path is the archive's path.
func (a *Archive) Path() string { return a.path }

// Whole reports whether an earlier run had finished the archive.
func (a *Archive) Whole() bool { return a.kept != nil && a.kept.Closed() }

type archiveEntry struct {
	raw     io.Writer
	fh      *zip.FileHeader
	crc     hash.Hash32
	comp    *flate.Writer // nil if the entry is stored
	in, out uint64
}

func (e *archiveEntry) Write(p []byte) (int, error) {
	_, _ = e.crc.Write(p)
	e.in += uint64(len(p))
	if e.comp != nil {
		return e.comp.Write(p)
	}
	return e.put(p)
}

func (e *archiveEntry) put(p []byte) (int, error) {
	n, err := e.raw.Write(p)
	e.out += uint64(n)
	return n, err
}

type putFunc func(p []byte) (int, error)

func (f putFunc) Write(p []byte) (int, error) { return f(p) }

// clock is the time of an entry. Tests stop it.
var clock = time.Now

// Entry starts an entry. EndEntry must be called before the next.
//
// The entry's bytes are made here, not by the zip writer: that one ends
// an entry only when the next begins, and a dump that can be resumed
// needs an end after each.
func (a *Archive) Entry(name string) (io.Writer, error) {
	const streamed, utf8Name = 0x8, 0x800
	now := clock()
	fh := &zip.FileHeader{Name: name, Method: a.method, Flags: streamed, Modified: now,
		CreatorVersion: 20, ReaderVersion: 20}
	for i := range len(name) {
		if name[i] >= utf8.RuneSelf && utf8.ValidString(name) {
			fh.Flags |= utf8Name
			break
		}
	}
	// The time as MS-DOS has it, and as seconds since 1970.
	fh.ModifiedDate = uint16(now.Day() + int(now.Month())<<5 + (now.Year()-1980)<<9)
	fh.ModifiedTime = uint16(now.Second()/2 + now.Minute()<<5 + now.Hour()<<11)
	fh.Extra = binary.LittleEndian.AppendUint32([]byte{0x55, 0x54, 5, 0, 1}, uint32(now.Unix()))

	raw, err := a.zw.CreateRaw(fh)
	if err != nil {
		return nil, fmt.Errorf("create zip entry %q: %w", name, err)
	}
	e := &archiveEntry{raw: raw, fh: fh, crc: crc32.NewIEEE()}
	if a.method == zip.Deflate {
		if a.flate == nil {
			if a.flate, err = flate.NewWriter(io.Discard, 5); err != nil { // archive/zip's level
				return nil, err
			}
		}
		a.flate.Reset(putFunc(e.put))
		e.comp = a.flate
	}
	a.entry = e
	return e, nil
}

// EndEntry ends the entry being written.
func (a *Archive) EndEntry() error {
	e := a.entry
	a.entry = nil
	if e.comp != nil {
		if err := e.comp.Close(); err != nil {
			return err
		}
	}
	fh := e.fh
	fh.CRC32, fh.CompressedSize64, fh.UncompressedSize64 = e.crc.Sum32(), e.out, e.in
	fh.CompressedSize, fh.UncompressedSize = uint32(e.out), uint32(e.in)
	if e.out > math.MaxUint32 || e.in > math.MaxUint32 {
		fh.CompressedSize, fh.UncompressedSize, fh.ReaderVersion = math.MaxUint32, math.MaxUint32, 45
	}
	if a.kept != nil {
		a.kept.Entries = append(a.kept.Entries, fh)
	}
	return a.zw.Flush()
}

// TableDone records that the entry just ended holds a table.
func (a *Archive) TableDone(ctx context.Context, database, table string, t resume.Finished) error {
	if a.dump == nil {
		return nil
	}
	return a.dump.TableDone(ctx, a.kept, database, table, t)
}

// LargeObjectsDone is TableDone for the large objects of database.
func (a *Archive) LargeObjectsDone(database string) error {
	if a.dump == nil {
		return nil
	}
	return a.dump.LargeObjectsDone(a.kept, database)
}

// Close writes the archive's directory and closes the file.
func (a *Archive) Close() error {
	if a.Whole() {
		return nil
	}
	if err := a.zw.Close(); err != nil {
		_ = a.out.Close()
		return fmt.Errorf("finalize %q: %w", a.path, err)
	}
	if err := a.out.Close(); err != nil {
		return fmt.Errorf("close %q: %w", a.path, err)
	}
	return nil
}

// Abort gives up an archive that could not be written. It is removed, not
// left behind: a zip whose directory was written on the way out looks
// complete, and `dbdr restore` would load its truncated entries (bug
// 0001). That of a dump that can be resumed stays, without a directory
// and under another name, until the run ends.
func (a *Archive) Abort() error {
	if a.dump != nil {
		return nil
	}
	return errors.Join(a.out.Close(), store.Remove(a.path))
}
