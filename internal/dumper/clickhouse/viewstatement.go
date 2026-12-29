package clickhouse

import (
	"encoding/hex"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/dumper"
)

// viewStatement is what a materialized view's CREATE statement says of
// where its rows go.
type viewStatement struct {
	view dumper.TableRef
	// target is the TO table; none if the view has a table of its own.
	target  dumper.TableRef
	refresh refreshKind
	// stopped is a statement that cannot be read, as far as it was.
	stopped string
}

// refreshKind is what a view with a schedule of its own (REFRESH EVERY)
// does to the rows it has.
type refreshKind int

const (
	refreshNone refreshKind = iota
	refreshReplaces
	refreshAppends
)

// readView reads the statement that system.tables.create_table_query has
// for a materialized view. It goes from clause to clause, in the order in
// which the server writes them:
//
//	CREATE MATERIALIZED VIEW <name> [UUID '...'] [REFRESH ...]
//	  [TO <name> | TO INNER UUID '...'] [(<columns>)] [(<aliases>)]
//	  ENGINE = ...                   a table of its own
//	  ... AS ...                     with TO
//
// A "to" in any other place is a name or part of a string (bug 0023). ok
// is false for a statement that does not go like this: to guess would
// leave rows out of a dump, or load them twice. A clause after TO that is
// not known here does not matter, except ENGINE, which contradicts it.
func readView(statement string) (v viewStatement, ok bool) {
	r := &clauseReader{rest: statement}
	if v, ok = r.view(); !ok {
		v.stopped = r.upToHere(statement)
	}
	return v, ok
}

func (r *clauseReader) view() (v viewStatement, ok bool) {
	if v, ok = r.viewHead(); !ok {
		return v, false
	}
	if v.target.Table == "" {
		return v, r.words("ENGINE") && r.sign('=')
	}
	for !r.words("AS") {
		if r.words("ENGINE") && r.sign('=') || !r.skip() {
			return v, false
		}
	}
	return v, true
}

// viewHead takes everything up to the columns, and them. All names that
// can be the same as a keyword of a later clause are in it.
func (r *clauseReader) viewHead() (v viewStatement, ok bool) {
	if !r.words("CREATE", "MATERIALIZED", "VIEW") {
		return v, false
	}
	r.words("IF", "NOT", "EXISTS") // in a schema file written by hand
	if v.view, ok = r.table(); !ok {
		return v, false
	}
	if r.words("UUID") && !r.str() {
		return v, false
	}
	if v.refresh, ok = r.refresh(); !ok {
		return v, false
	}
	if r.words("TO") && !(r.words("INNER", "UUID") && r.str()) {
		if v.target, ok = r.table(); !ok || v.target == (dumper.TableRef{Table: "INNER"}) {
			return v, false
		}
		if v.target.Database == "" {
			v.target.Database = v.view.Database
		}
	}
	for range 2 {
		if r.at('(') && !r.brackets() {
			return v, false
		}
	}
	return v, true
}

// clauseReader takes a statement apart from its start. Every method takes
// what it is named after, or takes nothing and returns false.
type clauseReader struct{ rest string }

func isWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80
}

// at reports whether c comes next.
func (r *clauseReader) at(c byte) bool {
	r.rest = strings.TrimLeft(r.rest, " \t\r\n")
	return r.rest != "" && r.rest[0] == c
}

func (r *clauseReader) sign(c byte) bool {
	if !r.at(c) {
		return false
	}
	r.rest = r.rest[1:]
	return true
}

// word takes the word or number that comes next, or returns "".
func (r *clauseReader) word() string {
	r.at(0)
	n := 0
	for n < len(r.rest) && isWordByte(r.rest[n]) {
		n++
	}
	w := r.rest[:n]
	r.rest = r.rest[n:]
	return w
}

// words takes these keywords. The server writes them in capitals.
func (r *clauseReader) words(want ...string) bool {
	before := r.rest
	for _, w := range want {
		if r.word() != w {
			r.rest = before
			return false
		}
	}
	return true
}

// quoted takes a string or a name in quotes and returns what it says. A
// quote in it is doubled or has a backslash before it.
func (r *clauseReader) quoted(quote byte) (string, bool) {
	if !r.at(quote) {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(r.rest); i++ {
		c := r.rest[i]
		switch {
		case c == '\\' && i+1 < len(r.rest):
			s, n := unescape(r.rest[i+1:])
			b.WriteString(s)
			i += n
		case c != quote:
			b.WriteByte(c)
		case i+1 < len(r.rest) && r.rest[i+1] == quote:
			i++
			b.WriteByte(c)
		default:
			r.rest = r.rest[i+1:]
			return b.String(), true
		}
	}
	return "", false
}

// unescape reads what follows a backslash, as the server does (compared on
// 26.10 and 24.8 for every byte), and says how many bytes that is. The
// server writes few of these, but a file made by hand or by an older dbdr
// can have any.
func unescape(s string) (string, int) {
	c := s[0]
	if e := strings.IndexByte(escapes+"aev", c); e >= 0 {
		return (escaped + "\a\x1b\v")[e : e+1], 1
	}
	switch {
	case c == 'x' && len(s) > 2:
		if b, err := hex.DecodeString(s[1:3]); err == nil {
			return string(b), 3
		}
	case c == 'N':
		return "", 1
	case c < ' ', strings.IndexByte("\\'\"`/=", c) >= 0:
		return s[:1], 1
	}
	return `\` + s[:1], 1
}

func (r *clauseReader) str() bool {
	_, ok := r.quoted('\'')
	return ok
}

func (r *clauseReader) name() (string, bool) {
	for _, q := range []byte{'`', '"'} {
		if r.at(q) {
			return r.quoted(q)
		}
	}
	w := r.word()
	return w, w != ""
}

// table takes the name of a table, with that of its database if it has one.
func (r *clauseReader) table() (t dumper.TableRef, ok bool) {
	if t.Table, ok = r.name(); !ok || !r.sign('.') {
		return t, ok
	}
	t.Database = t.Table
	t.Table, ok = r.name()
	return t, ok
}

// skip takes whatever comes next: a word, a name, a string, everything in
// brackets, or one sign.
func (r *clauseReader) skip() bool {
	switch {
	case r.at('\''):
		return r.str()
	case r.at('('), r.at('['), r.at('{'):
		return r.brackets()
	}
	if _, ok := r.name(); ok {
		return true
	}
	if r.rest == "" || r.at('`') || r.at('"') { // no closing quote
		return false
	}
	r.rest = r.rest[1:]
	return true
}

// upToHere is what has been read of statement and the next word, on one
// line, for a message; of a long one the end.
func (r *clauseReader) upToHere(statement string) string {
	if r.word() == "" && r.rest != "" {
		r.rest = r.rest[1:]
	}
	const most = 200
	read := []rune(strings.Join(strings.Fields(statement[:len(statement)-len(r.rest)]), " "))
	if len(read) > most {
		return "..." + string(read[len(read)-most:])
	}
	return string(read)
}

// brackets takes everything up to the bracket that closes the next one.
func (r *clauseReader) brackets() bool {
	for depth := 0; r.rest != ""; {
		switch c := r.rest[0]; c {
		case '\'', '`', '"':
			if _, ok := r.quoted(c); !ok {
				return false
			}
			continue
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		}
		r.rest = r.rest[1:]
		if depth == 0 {
			return true
		}
	}
	return false
}

// refresh takes the schedule of a view, if it has one.
func (r *clauseReader) refresh() (kind refreshKind, ok bool) {
	if !r.words("REFRESH") {
		return refreshNone, true
	}
	timed := r.words("EVERY") || r.words("AFTER")
	if timed && !r.interval() ||
		r.words("OFFSET") && !r.interval() ||
		r.words("RANDOMIZE", "FOR") && !r.interval() {
		return refreshNone, false
	}
	depends := r.words("DEPENDS", "ON")
	if !timed && !depends {
		return refreshNone, false
	}
	if depends {
		for more := true; more; more = r.sign(',') {
			if _, ok := r.table(); !ok {
				return refreshNone, false
			}
		}
	}
	if r.words("SETTINGS") {
		for more := true; more; more = r.sign(',') {
			if _, ok := r.name(); !ok || !r.sign('=') || !r.value() {
				return refreshNone, false
			}
		}
	}
	if r.words("APPEND") {
		r.words("INCREMENTAL")
		return refreshAppends, true
	}
	return refreshReplaces, true
}

// interval takes "1 DAY", or several such in a row.
func (r *clauseReader) interval() bool {
	n := 0
	for r.at(0); r.rest != "" && r.rest[0] >= '0' && r.rest[0] <= '9'; r.at(0) {
		if r.word(); r.word() == "" {
			return false
		}
		n++
	}
	return n > 0
}

// value takes the value of a setting.
func (r *clauseReader) value() bool {
	if r.at('\'') {
		return r.str()
	}
	if r.at('[') || r.at('(') || r.at('{') {
		return r.brackets()
	}
	r.sign('-')
	if r.word() == "" {
		return false
	}
	return !r.sign('.') || r.word() != ""
}
