package compress

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/littlebitlabs/dbdr/internal/disk"
	"github.com/littlebitlabs/dbdr/internal/envelope"
	"github.com/littlebitlabs/dbdr/internal/store"
)

// Spool is a temporary file that holds one fetched range of a native dump
// before it is copied into the archive. A zip entry cannot be rewound, so
// a range must be complete before any of it is written there; holding it
// in a file instead of memory keeps dbdr's memory use independent of the
// size of the range (bug 0014).
//
// The file sits beside the archive: that directory was chosen by the
// operator to hold the database's contents, and the file is private to
// its owner like the archive itself (bug 0008).
//
// The spool of an encrypted dump is sealed: its content is encrypted
// under a key that is only in memory (see envelope.Scratch), so the file
// holds nothing readable even if the program is killed (issue #28).
//
// The spool of a dump to object storage has a limit, so that such a dump
// needs little disk however large a range is (issue #37): what does not
// fit is passed on to the archive. See PassTo.
type Spool struct {
	f      *os.File
	path   string
	sealed *envelope.Scratch // nil for a plain spool

	limit  int64     // 0 is none
	dst    io.Writer // where a range over the limit goes
	head   int64     // how much of the range's start dst does not get
	passed bool      // part of the range has gone to dst
}

const (
	// SpoolTail is how much of the end of a range stays in the spool
	// when the rest is passed on: a server reports a failure there.
	SpoolTail = 4096

	minSpoolLimit = 1 << 20
)

// MaxSpoolLimit is the most a limited spool holds. Tests lower it.
var MaxSpoolLimit int64 = 1 << 30

// newLimitedSpool creates a sealed spool in the system's temporary
// directory. It has no name there once it is open, where the system
// allows that, so that nothing stays behind a dump that is killed.
func newLimitedSpool() (*Spool, error) {
	dir := os.TempDir()
	free, err := disk.Free(dir)
	if err != nil {
		return nil, fmt.Errorf("free space of %s: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, ".dbdr-*.range.tmp") // mode 0600
	if err != nil {
		return nil, fmt.Errorf("create spool file: %w", err)
	}
	_ = os.Remove(f.Name())
	s := &Spool{f: f, path: f.Name(), limit: SpoolLimit(free)}
	if s.sealed, err = envelope.NewScratch(f); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// SpoolLimit is how much a limited spool holds when free bytes of disk
// are free.
func SpoolLimit(free int64) int64 {
	return min(max(free/2, minSpoolLimit), MaxSpoolLimit)
}

// PassTo is called before each range. If the range outgrows the spool's
// limit, all of it but its first skipHead bytes and its last SpoolTail
// goes to dst while it arrives. Passed then reports true, and the range
// cannot be fetched again.
func (s *Spool) PassTo(dst io.Writer, skipHead int64) { s.dst, s.head, s.passed = dst, skipHead, false }

// Passed reports whether part of the current range is in the archive
// already.
func (s *Spool) Passed() bool { return s.passed }

func (s *Spool) pass() error {
	size, err := s.Size()
	if err != nil {
		return err
	}
	if size <= s.head+SpoolTail {
		return nil
	}
	tail, err := s.Tail(SpoolTail)
	if err != nil {
		return err
	}
	err = s.CopyTo(s.dst, s.head, SpoolTail)
	s.passed = true
	if err != nil {
		return err
	}
	if err := s.Reset(); err != nil {
		return err
	}
	_, err = s.put(tail)
	return err
}

// SpoolPath returns the path of the spool file used for archivePath:
// ".<archive name>.range.tmp" in the same directory.
func SpoolPath(archivePath string) string {
	return filepath.Join(filepath.Dir(archivePath), "."+filepath.Base(archivePath)+".range.tmp")
}

// NewSpool creates the spool file for archivePath, readable and writable
// by its owner only. Close removes it.
func NewSpool(archivePath string) (*Spool, error) {
	path := SpoolPath(archivePath)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create spool file: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("restrict permissions on %s: %w", path, err)
	}
	return &Spool{f: f, path: path}, nil
}

// NewSealedSpool creates a spool file whose content is encrypted.
func NewSealedSpool(archivePath string) (*Spool, error) {
	s, err := NewSpool(archivePath)
	if err != nil {
		return nil, err
	}
	if s.sealed, err = envelope.NewScratch(s.f); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

// OpenSpool creates the spool file for an archive that is encrypted to
// the keys in to: a sealed one, or a plain one if there are none.
func OpenSpool(archivePath string, to []*envelope.PublicKey) (*Spool, error) {
	if store.IsRemote(archivePath) {
		return newLimitedSpool()
	}
	if len(to) > 0 {
		return NewSealedSpool(archivePath)
	}
	return NewSpool(archivePath)
}

// Path returns the spool file's path.
func (s *Spool) Path() string { return s.path }

// Write appends p to the spool.
func (s *Spool) Write(p []byte) (int, error) {
	if s.limit > 0 && s.dst != nil {
		size, err := s.Size()
		if err != nil {
			return 0, err
		}
		if size+int64(len(p)) > s.limit {
			if err := s.pass(); err != nil {
				return 0, err
			}
		}
	}
	return s.put(p)
}

func (s *Spool) put(p []byte) (int, error) {
	if s.sealed != nil {
		return s.sealed.Write(p)
	}
	return s.f.Write(p)
}

// content is what was written, readable at any position.
func (s *Spool) content() io.ReaderAt {
	if s.sealed != nil {
		return s.sealed
	}
	return s.f
}

// Reset empties the spool, ready for the next attempt or the next range.
func (s *Spool) Reset() error {
	if err := s.f.Truncate(0); err != nil {
		return fmt.Errorf("truncate spool file: %w", err)
	}
	if _, err := s.f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind spool file: %w", err)
	}
	if s.sealed != nil {
		return s.sealed.Reset()
	}
	return nil
}

// Size returns the number of bytes in the spool.
func (s *Spool) Size() (int64, error) {
	if s.sealed != nil {
		return s.sealed.Size(), nil
	}
	st, err := s.f.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// Tail returns up to the last n bytes of the spool. The write position is
// not moved.
func (s *Spool) Tail(n int64) ([]byte, error) {
	size, err := s.Size()
	if err != nil {
		return nil, err
	}
	if n > size {
		n = size
	}
	buf := make([]byte, n)
	if _, err := s.content().ReadAt(buf, size-n); err != nil && err != io.EOF {
		return nil, err
	}
	return buf, nil
}

// CopyTo copies the spool's contents to dst, leaving out the first
// skipHead and the last skipTail bytes. It is an error if the spool holds
// fewer bytes than the two together. The write position is not moved. If
// the range's start has been passed on already, its head went with it.
func (s *Spool) CopyTo(dst io.Writer, skipHead, skipTail int64) error {
	if s.passed {
		skipHead = 0
	}
	size, err := s.Size()
	if err != nil {
		return err
	}
	if size < skipHead+skipTail {
		return fmt.Errorf("spooled data is %d bytes, shorter than its %d-byte framing", size, skipHead+skipTail)
	}
	_, err = io.Copy(dst, io.NewSectionReader(s.content(), skipHead, size-skipHead-skipTail))
	return err
}

// Close closes the spool file and removes it. It is safe to call more
// than once.
func (s *Spool) Close() error {
	if s.f == nil {
		return nil
	}
	closeErr := s.f.Close()
	s.f = nil
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return closeErr
}
