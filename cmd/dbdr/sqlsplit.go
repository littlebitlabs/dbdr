package main

import (
	"strings"
)

// A same-engine schema file is SQL text that dbdr applies one statement
// at a time. splitSQL cuts it into those statements. It knows what a
// semicolon can sit inside without ending a statement: a string, a
// quoted identifier, a dollar-quoted body, a comment, and the body of a
// BEGIN ATOMIC function (issue #23). The splitter it replaces cut at
// every ";" that ended a line, which would have cut a function in two.
//
// It is not a SQL parser: it reads the files dbdr writes.

// schemaStmt is one statement of a schema file and the section it is in.
type schemaStmt struct {
	Text    string
	Section string
	// Optional: the restore goes on if the server refuses it. A line
	// "-- dbdr:optional" comes before such a statement. It is about an object
	// that the restore did not make, and may not change, or that is another
	// version there (an extension's), or it needs a newer server (bugs 0026
	// and 0032).
	Optional bool
}

// sqlFile is a schema file cut into statements.
//
// A Postgres schema file is in sections, each opened by a line
// "-- dbdr:section <name>": pre-data (what has to exist before rows can
// be loaded), post-data (indexes, foreign keys, triggers, policies),
// owners and grants. A statement before the first marker has section ""
// and belongs with pre-data; a file from an older dbdr, and every
// ClickHouse file, has no marker at all.
//
// Roles holds, per section, the roles its statements name, from the
// file's "-- dbdr:role <section> <name>" lines, so a restore can find
// out that one is missing before it changes anything.
type sqlFile struct {
	Stmts []schemaStmt
	Roles map[string][]string
	// Locale is the source database's, from "-- dbdr:locale".
	Locale string
}

const (
	sectionPreData  = "pre-data"
	sectionPostData = "post-data"
	sectionOwners   = "owners"
	sectionGrants   = "grants"
)

// hasSections reports whether the file marks any section.
func (f *sqlFile) hasSections() bool {
	for _, s := range f.Stmts {
		if s.Section != "" {
			return true
		}
	}
	return false
}

// optional returns the statements that may be refused.
func (f *sqlFile) optional() map[string]bool {
	out := map[string]bool{}
	for _, s := range f.Stmts {
		if s.Optional {
			out[s.Text] = true
		}
	}
	return out
}

// texts returns every statement, in file order.
func (f *sqlFile) texts() []string {
	out := make([]string, 0, len(f.Stmts))
	for _, s := range f.Stmts {
		out = append(out, s.Text)
	}
	return out
}

// plan returns the statements a restore runs before it loads rows and
// the ones it runs after.
//
// only is --section: "" for the whole file, or pre-data or post-data
// for that part alone (post-data includes owners and grants). The
// statements before the first marker select the database, so they are
// in every plan. noOwner and noPrivileges leave those sections out.
func (f *sqlFile) plan(only string, noOwner, noPrivileges bool) (before, after []string) {
	for _, s := range f.Stmts {
		switch s.Section {
		case "":
			before = append(before, s.Text)
		case sectionPreData:
			if only == "" || only == sectionPreData {
				before = append(before, s.Text)
			}
		default:
			if only == sectionPreData ||
				(s.Section == sectionOwners && noOwner) ||
				(s.Section == sectionGrants && noPrivileges) {
				continue
			}
			after = append(after, s.Text)
		}
	}
	return before, after
}

// rolesNeeded returns the roles the statements of plan(only, noOwner,
// noPrivileges) name, each once, in file order.
func (f *sqlFile) rolesNeeded(only string, noOwner, noPrivileges bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, section := range []string{sectionPreData, sectionPostData, sectionOwners, sectionGrants} {
		switch {
		case section == sectionPreData && only == sectionPostData,
			section != sectionPreData && only == sectionPreData,
			section == sectionOwners && noOwner,
			section == sectionGrants && noPrivileges:
			continue
		}
		for _, r := range f.Roles[section] {
			if !seen[r] {
				seen[r] = true
				out = append(out, r)
			}
		}
	}
	return out
}

// sqlDialect is what differs between the engines' SQL as far as cutting
// statements goes.
type sqlDialect struct {
	// backslashEscapes: a backslash escapes the next character in every
	// string (ClickHouse). Without it only an E'...' string does
	// (PostgreSQL with standard_conforming_strings, the default).
	backslashEscapes bool
	// backticks: `name` is a quoted identifier.
	backticks bool
	// nestedComments: /* */ comments nest.
	nestedComments bool
	// atomicBodies: BEGIN ATOMIC ... END holds statements.
	atomicBodies bool
}

var (
	postgresDialect   = sqlDialect{nestedComments: true, atomicBodies: true}
	clickhouseDialect = sqlDialect{backslashEscapes: true, backticks: true}
)

func isIdentByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 ||
		(c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// dollarTag returns the dollar-quote tag that starts at src[i] ("$$" or
// "$name$"), or "" if there is none.
func dollarTag(src string, i int) string {
	j := i + 1
	for j < len(src) {
		c := src[j]
		if c == '$' {
			return src[i : j+1]
		}
		if !(c == '_' || c >= 0x80 || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (j > i+1 && c >= '0' && c <= '9')) {
			return ""
		}
		j++
	}
	return ""
}

// splitSQL cuts src into statements. Line comments outside strings and
// bodies are dropped; "-- dbdr:" lines among them are read as section
// markers and role lines.
func splitSQL(src string, d sqlDialect) *sqlFile {
	f := &sqlFile{}
	var cur strings.Builder
	section, stmtSection := "", ""
	optional := false
	started := false // cur holds something other than white space

	// BEGIN ATOMIC bodies: depth counts the open BEGIN ATOMIC and the
	// CASE ... END pairs inside it.
	atomicDepth := 0
	prevWord := ""

	flush := func() {
		if text := strings.TrimSpace(cur.String()); text != "" {
			f.Stmts = append(f.Stmts, schemaStmt{Text: text, Section: stmtSection, Optional: optional})
			optional = false
		}
		cur.Reset()
		started = false
		atomicDepth = 0
		prevWord = ""
	}
	put := func(s string) {
		if !started && strings.TrimSpace(s) != "" {
			started = true
			stmtSection = section
		}
		cur.WriteString(s)
	}
	// quoted copies a quoted run that starts at src[i] and ends at the
	// first unescaped quote, and returns the index after it.
	quoted := func(i int, quote byte, backslash bool) int {
		j := i + 1
		for j < len(src) {
			switch {
			case backslash && src[j] == '\\' && j+1 < len(src):
				j += 2
				continue
			case src[j] == quote:
				if j+1 < len(src) && src[j+1] == quote { // a doubled quote is the quote itself
					j += 2
					continue
				}
				put(src[i : j+1])
				return j + 1
			}
			j++
		}
		put(src[i:])
		return len(src)
	}

	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == '-' && i+1 < len(src) && src[i+1] == '-':
			end := strings.IndexByte(src[i:], '\n')
			if end < 0 {
				end = len(src) - i
			}
			line := strings.TrimSpace(src[i+2 : i+end])
			if rest, ok := strings.CutPrefix(line, "dbdr:section "); ok {
				section = strings.TrimSpace(rest)
			} else if line == "dbdr:optional" && !started {
				optional = true
			} else if rest, ok := strings.CutPrefix(line, "dbdr:locale "); ok {
				f.Locale = strings.TrimSpace(rest)
			} else if rest, ok := strings.CutPrefix(line, "dbdr:role "); ok {
				if sec, name, ok := strings.Cut(strings.TrimSpace(rest), " "); ok {
					if f.Roles == nil {
						f.Roles = map[string][]string{}
					}
					f.Roles[sec] = append(f.Roles[sec], unquoteIdent(strings.TrimSpace(name)))
				}
			}
			i += end

		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			depth, j := 1, i+2
			for j < len(src) && depth > 0 {
				switch {
				case d.nestedComments && src[j] == '/' && j+1 < len(src) && src[j+1] == '*':
					depth++
					j += 2
				case src[j] == '*' && j+1 < len(src) && src[j+1] == '/':
					depth--
					j += 2
				default:
					j++
				}
			}
			put(src[i:j])
			i = j

		case c == '\'':
			backslash := d.backslashEscapes
			if !backslash && i > 0 && (src[i-1] == 'E' || src[i-1] == 'e') && (i < 2 || !isIdentByte(src[i-2])) {
				backslash = true
			}
			i = quoted(i, '\'', backslash)
			prevWord = ""

		case c == '"':
			i = quoted(i, '"', d.backslashEscapes)
			prevWord = ""

		case c == '`' && d.backticks:
			i = quoted(i, '`', d.backslashEscapes)
			prevWord = ""

		case c == '$' && (i == 0 || !isIdentByte(src[i-1])) && dollarTag(src, i) != "":
			tag := dollarTag(src, i)
			end := strings.Index(src[i+len(tag):], tag)
			if end < 0 {
				put(src[i:])
				i = len(src)
				break
			}
			j := i + len(tag) + end + len(tag)
			put(src[i:j])
			i = j
			prevWord = ""

		case c == ';' && atomicDepth == 0:
			flush()
			i++

		case isIdentByte(c):
			j := i
			for j < len(src) && isIdentByte(src[j]) {
				j++
			}
			word := strings.ToUpper(src[i:j])
			if d.atomicBodies {
				switch {
				case word == "ATOMIC" && prevWord == "BEGIN" && atomicDepth == 0:
					atomicDepth = 1
				case atomicDepth > 0 && word == "CASE":
					atomicDepth++
				case atomicDepth > 0 && word == "END":
					atomicDepth--
				}
			}
			prevWord = word
			put(src[i:j])
			i = j

		default:
			put(src[i : i+1])
			i++
		}
	}
	flush()
	return f
}

// unquoteIdent undoes quoteIdent-style double quoting; a bare name is
// returned as it is.
func unquoteIdent(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return s
}
