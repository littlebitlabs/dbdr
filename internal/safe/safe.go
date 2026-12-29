// Package safe makes text that comes from a database -- the names of its
// tables, above all -- harmless where it is not SQL: in a comment of an
// SQL file, in the name of a file, and on a terminal. Quoting names and
// strings in SQL is each engine's own business.
package safe

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Line is s on one line, for a comment that starts with "--": a line
// break in it would end the comment, and what follows would be read as
// SQL (bug 0029). A line break is what any reader of the file may take
// for one, a lone "\r" (PostgreSQL) included. Other control characters
// are written out too.
func Line(s string) string {
	return escape(s, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' })
}

// notUTF8 is what bad is asked about for a byte that is not UTF-8.
const notUTF8 = -1

// escape writes the characters that bad picks as \n, \x1b or \u2028.
func escape(s string, bad func(rune) bool) string {
	var b strings.Builder
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		pick := bad(r)
		if r == utf8.RuneError && n == 1 {
			r, pick = rune(s[0]), bad(notUTF8)
		}
		switch {
		case !pick:
			b.WriteString(s[:n])
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
		s = s[n:]
	}
	return b.String()
}

var (
	filePart = strings.NewReplacer("%", "%25", "/", "%2F", `\`, "%5C", "\x00", "%00")
	unsafe   = regexp.MustCompile(`[/\\\x00]|%(?:25|2F|5C|00)`)
)

// FilePart is a database's name as part of a file's name: without
// anything that could lead to another directory. Two names never give
// the same one, and one that needs no escape stays as it is.
func FilePart(name string) string {
	if !unsafe.MatchString(name) {
		return name
	}
	return filePart.Replace(name)
}

// Stderr and Stdout are for messages: like the files of those names, but
// a control character, or a byte that is not UTF-8, does not get through, so that a name cannot move
// the cursor, hide a line or change the terminal's settings. Line breaks
// and tabs are the messages' own.
var (
	Stderr io.Writer = terminal{&os.Stderr}
	Stdout io.Writer = terminal{&os.Stdout}
)

// terminal looks its file up at every write: tests replace os.Stderr.
type terminal struct{ f **os.File }

func (t terminal) Write(p []byte) (int, error) {
	clean := escape(string(p), func(r rune) bool { return r == notUTF8 || unicode.IsControl(r) && r != '\n' && r != '\t' })
	if _, err := io.WriteString(*t.f, clean); err != nil {
		return 0, err
	}
	return len(p), nil
}
