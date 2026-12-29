package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// This file is for the outputs of a run that can be resumed (issue #36;
// docs/design/0036-resume.md). A local one is written under another name
// until Commit; an object is not there before Commit anyway.

// Partial is what the name of an unfinished local file ends in.
const Partial = ".partial"

// State is what a later run needs to go on with an output. It holds no
// content.
type State struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"` // how far the content is durable
	Closed bool   `json:"closed,omitempty"`

	// For an object: the upload, its parts, and the SHA-256 so far.
	Upload string `json:"upload,omitempty"`
	Parts  []Part `json:"parts,omitempty"`
	Hash   []byte `json:"hash,omitempty"`
}

// Part is one uploaded part.
type Part struct {
	ETag   string `json:"etag"`
	SHA256 string `json:"sha256,omitempty"`
}

// Kept is an output that can be continued by a later run.
type Kept interface {
	io.WriteCloser
	// Settle makes everything written so far durable. It reports false
	// if that is not possible yet, which is no error.
	Settle() (bool, error)
	// State is where the output stands. It is of use to a later run if
	// Settle has just reported true, or the output is closed.
	State() (State, error)
}

// staged are the local files of this run that are not under their names
// yet.
var staged []*localKept

// CreateKept starts the output p. Under its own name it exists only after
// Commit.
//
// An upload keeps back 5 MiB more than a full part: S3 takes no smaller
// part than that, so with less in hand Settle would have to wait.
func CreateKept(p string) (Kept, error) {
	if IsRemote(p) {
		s, key, err := client(p)
		if err != nil {
			return nil, err
		}
		w, err := s.create(p, key)
		if err != nil {
			return nil, err
		}
		u := w.(*upload)
		u.hold = MinPartSize
		return keptUpload{u}, nil
	}
	f, err := openPrivate(p+Partial, os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return nil, err
	}
	l := &localKept{path: p, f: f}
	staged = append(staged, l)
	return l, nil
}

// Reopen goes on with an output that an earlier run left in state st.
// What that run wrote after it was in this state is thrown away.
func Reopen(st State) (Kept, error) {
	if IsRemote(st.Path) {
		s, key, err := client(st.Path)
		if err != nil {
			return nil, err
		}
		u, err := s.reopen(key, st)
		if err != nil {
			return nil, err
		}
		return keptUpload{u}, nil
	}
	l := &localKept{path: st.Path, size: st.Size, closed: st.Closed}
	info, err := os.Stat(st.Path + Partial)
	if errors.Is(err, fs.ErrNotExist) && st.Closed {
		// The run may have ended while it gave its files their names.
		if info, err = os.Stat(st.Path); err == nil && info.Size() != st.Size {
			err = fs.ErrNotExist
		}
		l.done = true
	}
	switch {
	case err != nil:
		return nil, fmt.Errorf("the unfinished file %s cannot be continued: %w", st.Path+Partial, err)
	case info.Size() < st.Size:
		return nil, fmt.Errorf("the unfinished file %s cannot be continued: it has %d bytes, and %d were written", st.Path+Partial, info.Size(), st.Size)
	}
	if !st.Closed {
		if l.f, err = openPrivate(st.Path+Partial, 0); err != nil {
			return nil, err
		}
		if err = l.f.Truncate(st.Size); err == nil {
			_, err = l.f.Seek(st.Size, io.SeekStart)
		}
		if err != nil {
			_ = l.f.Close()
			return nil, err
		}
	}
	staged = append(staged, l)
	return l, nil
}

// Suspend leaves the outputs of the run as they are, for a later run.
func Suspend() {
	for _, l := range staged {
		if l.f != nil {
			_ = l.f.Close()
		}
	}
	staged = nil
	if remote != nil {
		remote.suspend()
	}
}

func openPrivate(p string, flags int) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_WRONLY|flags, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("restrict permissions on %s: %w", p, err)
	}
	return f, nil
}

type keptUpload struct{ *upload }

func (k keptUpload) Settle() (bool, error) { return k.settle() }
func (k keptUpload) State() (State, error) { return k.state() }

type localKept struct {
	path   string
	f      *os.File // nil once it is closed
	size   int64
	closed bool
	done   bool // it has its name
}

func (l *localKept) Write(p []byte) (int, error) {
	if l.f == nil {
		return 0, fs.ErrClosed
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

func (l *localKept) Settle() (bool, error) {
	if l.f == nil {
		return l.closed, nil
	}
	err := l.f.Sync()
	return err == nil, err
}

func (l *localKept) State() (State, error) {
	return State{Path: l.path, Size: l.size, Closed: l.closed}, nil
}

func (l *localKept) Close() error {
	if l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	l.closed = true
	return nil
}

func (l *localKept) commit() error {
	if l.done {
		return nil
	}
	if !l.closed {
		return fmt.Errorf("%s: the file is not whole", l.path)
	}
	if err := os.Rename(l.path+Partial, l.path); err != nil {
		return err
	}
	l.done = true
	return nil
}

func (l *localKept) discard() error {
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
	p := l.path + Partial
	if l.done {
		p = l.path
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
