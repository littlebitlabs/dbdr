// Package formatver is the format version dbdr stamps into every dump
// file it writes, and the check restore makes before it changes
// anything.
//
// The promise: a dbdr reads every format version up to its own Current,
// and files written before versioning (version 0, no stamp). It refuses
// a file with a higher version, because it cannot know what that file
// holds. Current goes up only when a file written the new way would be
// read wrongly, or not at all, by a dbdr that knows only the old way.
package formatver

import (
	"encoding/json"
	"fmt"
)

// Current is the format version this dbdr writes, unless a dump needs one
// of those below: one number for all three formats (the native archive,
// .dbschema and .dbdata).
const Current = 1

// Increment is the format version of the archive of an incremental dump
// (issue #35). A dbdr that knows only Current would load it as if it
// held whole tables.
const Increment = 2

// QualifiedNames is the format version of a portable dump that names its
// tables with their schema (bug 0021). A dbdr that knows only Current
// would load a table's rows into another one of the same name. A dump
// that does not need it stays Current; see portable.VersionFor.
const QualifiedNames = 3

// OwnTableViews is the format version of a native archive, full or an
// increment, of a ClickHouse database with a materialized view that has a
// table of its own and whose rows are dumped (bug 0023). An older dbdr
// may take a name out of the view's statement for the table it writes to,
// leave the view on during the load, and so load its rows twice.
const OwnTableViews = 4

// EscapedNames is the format version of a native archive with a schema
// or a database whose name is escaped in the names of its entries: see
// package tablekey (bug 0026). An older dbdr would look for a schema of
// that name, or take part of a database's name for the table's.
const EscapedNames = 5

// WideValues is the format version of a portable dump with a value that
// no earlier one holds (bugs 0027 and 0028): a date or time outside 1677
// to 2262, an array of arrays from PostgreSQL, a NULL inside an array, or
// a numeric without a precision. Dates and times are seconds and
// nanoseconds in it, and each element of an array has a NULL mark. Tables
// are named as in QualifiedNames. 5 is for native archives.
const WideValues = 6

// LargeObjects is the format version of a native archive that holds the
// large objects of a PostgreSQL database, and of an increment on a base that
// had them (bug 0033). An older dbdr would restore the rest of it and say
// nothing. Names are escaped in it as in EscapedNames.
const LargeObjects = 7

// newest is the highest version this dbdr reads.
const newest = LargeObjects

// Writer is the dbdr version recorded beside the format version. main
// sets it at startup; it is information for a person, never checked.
var Writer = "dev"

// Check refuses a file whose format version this dbdr does not know.
// what names the file for the message; writer is the dbdr version the
// file says wrote it, if any. Version 0 is a file from before versioning.
func Check(what string, version int, writer string) error {
	if version >= 0 && version <= newest {
		return nil
	}
	by := ""
	if writer != "" {
		by = fmt.Sprintf(", written by dbdr %s", writer)
	}
	if version < 0 {
		return fmt.Errorf("%s has format version %d%s, which is not a version dbdr ever wrote; nothing was changed", what, version, by)
	}
	return fmt.Errorf("%s has format version %d%s; this dbdr (%s) reads versions up to %d. Nothing was changed. Restore it with a dbdr at least as new as the one that wrote it",
		what, version, by, Writer, newest)
}

// nativeStamp is what a native archive carries as its zip comment. A
// comment, not an entry: a dbdr from before versioning ignores it and
// still restores the archive.
type nativeStamp struct {
	Format        string `json:"format"`
	FormatVersion int    `json:"format_version"`
	DbdrVersion   string `json:"dbdr_version"`
	DumpID        string `json:"dump_id,omitempty"`
	BaseID        string `json:"base_id,omitempty"`
	RebuildMVData bool   `json:"rebuild_mv_data,omitempty"`
}

const nativeFormatName = "dbdr-native"

// NativeComment is the zip comment for a native archive written now by
// the dump dumpID; baseID is the dump an increment is made on top of.
// version is what the tables in it need. rebuildMVData says that the dump
// was made with --rebuild-mv-data.
func NativeComment(version int, dumpID, baseID string, rebuildMVData bool) string {
	if baseID != "" {
		version = max(version, Increment)
	}
	b, _ := json.Marshal(nativeStamp{Format: nativeFormatName, FormatVersion: version, DbdrVersion: Writer,
		DumpID: dumpID, BaseID: baseID, RebuildMVData: rebuildMVData})
	return string(b)
}

// NativeRebuildsMVData reports whether the archive says that it was made
// with --rebuild-mv-data. One written before v0.23.1 does not say.
func NativeRebuildsMVData(comment string) bool {
	var s nativeStamp
	return json.Unmarshal([]byte(comment), &s) == nil && s.Format == nativeFormatName && s.RebuildMVData
}

// NativeIDs reads the two IDs back; empty if the archive has none.
func NativeIDs(comment string) (dumpID, baseID string) {
	var s nativeStamp
	if err := json.Unmarshal([]byte(comment), &s); err != nil || s.Format != nativeFormatName {
		return "", ""
	}
	return s.DumpID, s.BaseID
}

// ParseNativeComment reads a native archive's zip comment. An empty
// comment, or one dbdr did not write, is an archive from before
// versioning: version 0.
func ParseNativeComment(comment string) (version int, writer string) {
	var s nativeStamp
	if err := json.Unmarshal([]byte(comment), &s); err != nil || s.Format != nativeFormatName {
		return 0, ""
	}
	return s.FormatVersion, s.DbdrVersion
}
