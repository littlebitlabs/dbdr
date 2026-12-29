package portable

import (
	"fmt"
	"strings"

	"github.com/littlebitlabs/dbdr/internal/exitcode"
	"github.com/littlebitlabs/dbdr/internal/formatver"
	"github.com/littlebitlabs/dbdr/internal/schema"
)

// How a table is named in a portable dump: in its section, and in the
// name of a file of its own (bug 0021). Everything that writes or looks
// for such a name does it here.
//
// Up to format version 2 it is the table's name alone. From
// formatver.QualifiedNames on it is "schema.table", or "table" for an
// engine without schemas, with the characters in nameEscapes escaped: the
// dot between the two parts is then the only one.

var nameEscapes = strings.NewReplacer("%", "%25", ".", "%2E", "/", "%2F", `\`, "%5C", "\x00", "%00")
var nameUnescapes = strings.NewReplacer("%25", "%", "%2E", ".", "%2F", "/", "%5C", `\`, "%00", "\x00")

// Resolver says which table a section is of; see config.PortableTable.
type Resolver = func(version int, section string) (schemaName, table string, err error)

// NextNamed is NextTable with the section's name taken apart by resolve,
// or by ParseSectionName if that is nil.
func (r *Reader) NextNamed(resolve Resolver) (t schema.Table, ok bool, err error) {
	name, cols, ok, err := r.NextTable()
	if err != nil || !ok {
		return t, false, err
	}
	if resolve == nil {
		resolve = ParseSectionName
	}
	s, n, err := resolve(r.version, name)
	if err != nil {
		return t, false, exitcode.Wrap(exitcode.Archive, err)
	}
	return schema.Table{Schema: s, Name: n, Columns: cols}, true, nil
}

// VersionFor is the format version of a dump of these tables: the first
// one, which every dbdr reads, unless a name would be lost or misread, or
// a type needs a later one. Their values may need one too, which only the
// engine can tell.
func VersionFor(tables []schema.Table) int {
	for _, t := range tables {
		for _, c := range t.Columns {
			if c.Type.Innermost().Unlimited() {
				return formatver.WideValues
			}
		}
	}
	for _, t := range tables {
		special := "/\\\x00"
		if t.Schema != "" {
			special = "%./\\\x00"
		}
		if t.Schema != "" && t.Schema != "public" || strings.ContainsAny(t.Name, special) {
			return formatver.QualifiedNames
		}
	}
	return formatver.Current
}

// SectionName is the name of t in a dump of this version.
func SectionName(version int, t schema.Table) string {
	if version < formatver.QualifiedNames {
		return t.Name
	}
	if t.Schema == "" {
		return nameEscapes.Replace(t.Name)
	}
	return nameEscapes.Replace(t.Schema) + "." + nameEscapes.Replace(t.Name)
}

// ParseSectionName takes a SectionName apart. The schema is "" if the
// name does not say it, as no name of an earlier version does.
func ParseSectionName(version int, name string) (schemaName, table string, err error) {
	if version < formatver.QualifiedNames {
		return "", name, nil
	}
	a, b, qualified := strings.Cut(name, ".")
	if !qualified {
		return "", nameUnescapes.Replace(a), nil
	}
	if a == "" || b == "" || strings.Contains(b, ".") {
		return "", "", fmt.Errorf("portable: %q is not the name of a table", name)
	}
	return nameUnescapes.Replace(a), nameUnescapes.Replace(b), nil
}
