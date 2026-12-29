// Package tablekey names a table with one string, and takes the string
// apart again (bug 0026). The names are in native archives, manifests and
// --resume files.
//
// The key of a PostgreSQL table is "schema.table", with "%" and "." in
// the schema written as %25 and %2E. The first dot is then the one
// between the two, and "a.b".c and a."b.c" have a key each. A ClickHouse
// table's key is its name.
package tablekey

import "strings"

var schemaEscapes = strings.NewReplacer("%", "%25", ".", "%2E")
var databaseEscapes = strings.NewReplacer("%", "%25", "/", "%2F")
var unescapes = strings.NewReplacer("%25", "%", "%2E", ".", "%2F", "/")

// Postgres is the key of a table of a PostgreSQL database.
func Postgres(schema, table string) string { return schemaEscapes.Replace(schema) + "." + table }

// SplitPostgres takes such a key apart. One without a schema is of a
// table in public.
func SplitPostgres(key string) (schema, table string) {
	schema, table, ok := strings.Cut(key, ".")
	if !ok {
		return "public", key
	}
	return unescapes.Replace(schema), table
}

// FromPlain is the key for "schema.table" as it was written before keys
// were escaped: cut at the first dot.
func FromPlain(name string) string {
	schema, table, ok := strings.Cut(name, ".")
	if !ok {
		return name
	}
	return Postgres(schema, table)
}

// PostgresSQL is the SQL expression for Postgres(schema, table), of two
// SQL expressions.
func PostgresSQL(schema, table string) string {
	return "replace(replace(" + schema + "::text, '%', '%25'), '.', '%2E') || '.' || " + table
}

// EscapedSchema reports whether a key does not have the schema's name as
// it is.
func EscapedSchema(schema string) bool { return strings.ContainsAny(schema, "%.") }

// EscapedDatabase reports the same of In and a database.
func EscapedDatabase(database string) bool { return strings.ContainsAny(database, "%/") }

// Prefix is what every In(database, ..) begins with, and no In of
// another database.
func Prefix(database string) string { return databaseEscapes.Replace(database) + "/" }

// In is a name for the table with this key in database.
func In(database, key string) string { return Prefix(database) + key }

// SplitDatabase takes an In apart.
func SplitDatabase(name string) (database, key string, ok bool) {
	database, key, ok = strings.Cut(name, "/")
	return unescapes.Replace(database), key, ok
}
