// Package exitcode names the classes of error dbdr tells apart, and the
// exit status of each (issue #31). The numbers are part of dbdr's
// interface: a class keeps its number across releases, and a new class
// gets a new number.
package exitcode

import (
	"archive/zip"
	"compress/flate"
	"compress/gzip"
	"errors"
	"io"
	"net"
	"syscall"
)

// Class is a class of error.
type Class string

const (
	// OK is no error.
	OK Class = "ok"
	// Other is an error of no more specific class.
	Other Class = "error"
	// Usage is a command line that cannot be run: an unknown flag, a
	// missing or contradictory option, an unreadable password file.
	Usage Class = "usage"
	// Connect is a server that could not be reached or would not let
	// the login in. Nothing was read or written.
	Connect Class = "connect"
	// Refused is a run dbdr declined before changing anything, because
	// of what it found: a destination that already holds rows, a
	// required table the login cannot see, objects --strict-schema does
	// not allow to be left out, a table pattern that matches nothing.
	Refused Class = "refused"
	// ConnectionLost is a connection that was open and broke during the
	// run, beyond what the retries could repair.
	ConnectionLost Class = "connection_lost"
	// Archive is a dump file that cannot be read: truncated, corrupt,
	// not a dbdr file, or of a format version this dbdr does not know.
	Archive Class = "archive"
	// VerifyFailed is `dbdr verify` finding a difference.
	VerifyFailed Class = "verify_failed"
)

var codes = map[Class]int{
	OK: 0, Other: 1, Usage: 2, Connect: 3, Refused: 4, ConnectionLost: 5, Archive: 6, VerifyFailed: 7,
}

// Code returns a class's exit status.
func Code(c Class) int {
	if n, ok := codes[c]; ok {
		return n
	}
	return codes[Other]
}

// Classes lists every class with its exit status, in order of status.
func Classes() []Class {
	return []Class{OK, Other, Usage, Connect, Refused, ConnectionLost, Archive, VerifyFailed}
}

type classed struct {
	class Class
	err   error
}

func (e *classed) Error() string { return e.err.Error() }
func (e *classed) Unwrap() error { return e.err }

// Wrap marks err as being of class c. The message is unchanged. An
// error that already has a class keeps it: the code nearest the cause
// knows best. Wrap(c, nil) is nil.
func Wrap(c Class, err error) error {
	if err == nil {
		return nil
	}
	var have *classed
	if errors.As(err, &have) {
		return err
	}
	return &classed{class: c, err: err}
}

// Of returns err's class: the one it was wrapped with, or else one
// recognised from the error itself (a damaged archive, a broken
// connection), or else Other.
func Of(err error) Class {
	if err == nil {
		return OK
	}
	var c *classed
	if errors.As(err, &c) {
		return c.class
	}

	var corrupt flate.CorruptInputError
	if errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrChecksum) || errors.Is(err, zip.ErrAlgorithm) ||
		errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) || errors.As(err, &corrupt) {
		return Archive
	}

	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return ConnectionLost
	}
	return Other
}
