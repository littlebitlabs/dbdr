// Package tablefilter chooses tables by name for --include-table and
// --exclude-table, on a dump and on a restore.
//
// A pattern is a shell pattern as path.Match reads it: * matches any run
// of characters, ? one character, [abc] one of a set. It is matched
// against every spelling of a table's name the caller offers; Postgres
// offers "schema.table" and "table", so "orders" finds the table in any
// schema and "audit.*" finds every table of one schema.
//
// A / in a name is a character like any other.
//
// A table is kept if it matches some include pattern (or there is none)
// and matches no exclude pattern.
package tablefilter

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

// Filter holds the patterns of one run. The zero value and nil keep
// everything.
type Filter struct {
	include, exclude []string
	includeMatched   []bool
}

// New builds a Filter. Each value may hold several patterns separated by
// commas. A pattern that is empty or malformed is an error.
func New(include, exclude []string) (*Filter, error) {
	f := &Filter{}
	var err error
	if f.include, err = split("--include-table", include); err != nil {
		return nil, err
	}
	if f.exclude, err = split("--exclude-table", exclude); err != nil {
		return nil, err
	}
	f.includeMatched = make([]bool, len(f.include))
	return f, nil
}

func split(flag string, values []string) ([]string, error) {
	var out []string
	for _, v := range values {
		for _, p := range strings.Split(v, ",") {
			p = strings.TrimSpace(p)
			if p == "" {
				return nil, fmt.Errorf("%s: empty pattern", flag)
			}
			if _, err := path.Match(p, ""); err != nil {
				return nil, fmt.Errorf("%s: malformed pattern %q", flag, p)
			}
			out = append(out, p)
		}
	}
	return out, nil
}

// String is the filter as the flags would give it.
func (f *Filter) String() string {
	if !f.Active() {
		return ""
	}
	return "include " + strings.Join(f.include, ",") + " exclude " + strings.Join(f.exclude, ",")
}

// Active reports whether any pattern was given.
func (f *Filter) Active() bool {
	return f != nil && (len(f.include) > 0 || len(f.exclude) > 0)
}

// Includes reports whether an include pattern was given.
func (f *Filter) Includes() bool { return f != nil && len(f.include) > 0 }

// slash stands for / in a match: path.Match lets no * or ? match a /.
var slash = strings.NewReplacer("/", "\x00")

func matchAny(pattern string, names []string) bool {
	pattern = slash.Replace(pattern)
	for _, n := range names {
		if ok, _ := path.Match(pattern, slash.Replace(n)); ok {
			return true
		}
	}
	return false
}

// Keep reports whether a table is kept. names are the spellings of its
// name to match against. Every include pattern that matches is
// remembered, for Unmatched.
func (f *Filter) Keep(names ...string) bool {
	if !f.Active() {
		return true
	}
	included := len(f.include) == 0
	for i, p := range f.include {
		if matchAny(p, names) {
			f.includeMatched[i] = true
			included = true
		}
	}
	if !included {
		return false
	}
	for _, p := range f.exclude {
		if matchAny(p, names) {
			return false
		}
	}
	return true
}

// Unmatched returns the include patterns that no table offered to Keep
// since the last Reset has matched. Such a pattern is a mistake: the
// table it was written for is not there.
func (f *Filter) Unmatched() []string {
	if f == nil {
		return nil
	}
	var out []string
	for i, p := range f.include {
		if !f.includeMatched[i] {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// Reset forgets which include patterns have matched, before the tables
// of another database are offered.
func (f *Filter) Reset() {
	if f == nil {
		return
	}
	for i := range f.includeMatched {
		f.includeMatched[i] = false
	}
}

// UnmatchedError is the error for include patterns that matched nothing
// in where (a database, an archive), or nil if every one matched.
func (f *Filter) UnmatchedError(where string) error {
	u := f.Unmatched()
	if len(u) == 0 {
		return nil
	}
	return fmt.Errorf("--include-table: no table in %s matches %s; nothing was written or loaded for it", where, strings.Join(u, ", "))
}
