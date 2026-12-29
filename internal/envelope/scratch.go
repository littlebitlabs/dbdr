package envelope

import (
	"crypto/sha256"
	"fmt"
	"io"
)

// Scratch is a temporary file's content, sealed under a random key that
// is only ever in memory: whatever is left of the file, also after the
// program was killed, cannot be read by anyone. The key is replaced each
// time the content is thrown away.
type Scratch struct {
	f interface {
		io.ReaderAt
		io.WriterAt
	}
	box    *box
	chunks int64  // chunks in the file, each full
	buf    []byte // content after them, not in the file
	io     []byte
	plain  []byte
}

// NewScratch returns an empty Scratch kept in f, which must be empty.
func NewScratch(f interface {
	io.ReaderAt
	io.WriterAt
}) (*Scratch, error) {
	s := &Scratch{f: f, buf: make([]byte, 0, ChunkSize), io: make([]byte, sealedChunk), plain: make([]byte, 0, ChunkSize)}
	return s, s.Reset()
}

// Reset empties s. The caller truncates the file.
func (s *Scratch) Reset() error {
	b, err := newBox(newKey(), sha256.Sum256([]byte("dbdr scratch")))
	if err != nil {
		return err
	}
	s.box, s.chunks, s.buf = b, 0, s.buf[:0]
	return nil
}

// Size is the length of the content.
func (s *Scratch) Size() int64 { return s.chunks*ChunkSize + int64(len(s.buf)) }

// Write appends p to the content.
func (s *Scratch) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		m := min(ChunkSize-len(s.buf), len(p))
		s.buf = append(s.buf, p[:m]...)
		p = p[m:]
		if len(s.buf) == ChunkSize {
			sealed, err := s.box.seal(s.io[:0], s.buf, s.chunks, false)
			if err != nil {
				return n, err
			}
			if _, err := s.f.WriteAt(sealed, s.chunks*sealedChunk); err != nil {
				return n, err
			}
			s.chunks++
			s.buf = s.buf[:0]
		}
		n += m
	}
	return n, nil
}

// ReadAt implements io.ReaderAt on the content.
func (s *Scratch) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for n < len(p) {
		pos := off + int64(n)
		if pos >= s.Size() {
			return n, io.EOF
		}
		i := pos / ChunkSize
		if i == s.chunks {
			n += copy(p[n:], s.buf[pos%ChunkSize:])
			continue
		}
		if m, err := s.f.ReadAt(s.io, i*sealedChunk); m < len(s.io) {
			return n, fmt.Errorf("read spool file: %w", err)
		}
		plain, err := s.box.open(s.plain[:0], s.io, i, false)
		if err != nil {
			return n, fmt.Errorf("the spool file was altered while the dump ran: chunk %d is not authentic", i+1)
		}
		n += copy(p[n:], plain[pos%ChunkSize:])
	}
	return n, nil
}
