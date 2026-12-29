package compress

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/littlebitlabs/dbdr/internal/envelope"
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
type Spool struct {
	f      *os.File
	path   string
	sealed *envelope.Scratch // nil for a plain spool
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
	if len(to) > 0 {
		return NewSealedSpool(archivePath)
	}
	return NewSpool(archivePath)
}

// Path returns the spool file's path.
func (s *Spool) Path() string { return s.path }

// Write appends p to the spool.
func (s *Spool) Write(p []byte) (int, error) {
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
// fewer bytes than the two together. The write position is not moved.
func (s *Spool) CopyTo(dst io.Writer, skipHead, skipTail int64) error {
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
