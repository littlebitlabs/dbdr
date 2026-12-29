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

// newest is the highest version this dbdr reads.
const newest = QualifiedNames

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
}

const nativeFormatName = "dbdr-native"

// NativeComment is the zip comment for a native archive written now by
// the dump dumpID; baseID is the dump an increment is made on top of.
func NativeComment(dumpID, baseID string) string {
	v := Current
	if baseID != "" {
		v = Increment
	}
	b, _ := json.Marshal(nativeStamp{Format: nativeFormatName, FormatVersion: v, DbdrVersion: Writer, DumpID: dumpID, BaseID: baseID})
	return string(b)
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
