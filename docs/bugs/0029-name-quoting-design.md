# 0029 — Security: a name can put its own SQL into a dump (design)

Research: [0029 research](0029-name-quoting-research.md).
**Approved on 2026-12-29** by three independent reviews, with seven changes,
which are all below. Released with bug 0030 in v0.23.2.

## Fix

**ClickHouse, writing.** One function, `quote`, writes names and strings byte
by byte with exactly the escapes the server writes. `quoteIdent` and
`quoteString` call it; `quoteLiteralCH` is gone. Files with ordinary names do
not change.

**ClickHouse, reading.** `UnquoteIdent` uses the reader of
`viewstatement.go`, which now undoes every escape the server knows. The
check of `--database` uses it too. Patterns that look for a quoted name, and
the function that splits a sorting key, know escapes and quotes.

**Portable load.** The `INSERT` has a column list only if every name is
`[A-Za-z0-9_]+`. If not, the server is asked for the columns and the values
are put in that order. The columns must then be the same as the file's, by
name; if not, the restore stops before the first row of that table, and
`--dry-run` says so before anything is loaded. A table's name that is not
plain is written with `\xHH`, so that the driver finds nothing in it. (The
review asked to refuse a table with `(` in its name. This way it loads, on
both servers.)

**Parameters.** In a query with parameters, `$ ? @ {` inside a name are
written `\xHH`.

**Comments.** `safe.Line` writes line breaks (`\n`, `\r`, U+0085, U+2028,
U+2029) and other control characters as escapes. Every comment with a name
goes through it.

**PostgreSQL.** The schema file sets `standard_conforming_strings = on`, at
the start and before the part after the data; so does every session of dbdr.
A string with a backslash is written `E'...'`, which is right either way.

**Paths.** `safe.FilePart` writes `/`, `\` and NUL in the name of a database
as `%2F`, `%5C`, `%00` in file names. Portable file names get `%00` as well.

**Refused, exit 4, nothing written:**

- a native dump of a database with a `/` in its name: such an archive could
  never be restored rightly;
- a portable dump with a ClickHouse name that is not UTF-8;
- a PostgreSQL dump with two tables that read the same as `schema.table`.
  With more than one dot in it, a restore asks the server which table it is.

**Terminal.** Messages go through `safe.Stderr` and `safe.Stdout`: control
characters and bytes that are not UTF-8 come out as `\x1b`.

## Tests

- `quote_test.go` in both engines: every byte, 20,000 random names from the
  characters that matter, and fuzz tests, all with "read back, it is the same
  name". A table of names against what the server itself writes. Comments,
  the `INSERT`, the key, parameters.
- `internal/safe`: lines, file names, the terminal.
- Integration case `hostile-names`: such names, comments, key values and
  binary strings in every format, replayed with `clickhouse-client`, `psql`
  and dbdr. Tables that the names try to drop, and a file that `\!` would
  make, show whether anything ran; rows and names must be equal. Run on
  ClickHouse 26.10 and 24.8, PostgreSQL 17 and 18, the PostgreSQL servers
  with `standard_conforming_strings` off. It fails on `8cde15d`.

## Release note

Must say:

- Upgrade, and take new dumps. Dumps made before are not repaired, and
  `restore` cannot tell whether one is affected.
- Do not replay an older SQL or schema file from a server where people you do
  not trust can create or rename tables or columns, until you have looked at
  these names at the source:

  ```sql
  -- ClickHouse
  SELECT database, table, name FROM system.columns
  WHERE database != 'system' AND match(concat(database, table, name, comment), '[\\\\`[:cntrl:]]');
  -- PostgreSQL, in each database
  SELECT c.oid::regclass, a.attname FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
  WHERE a.attnum > 0 AND concat(c.relname, a.attname) ~ '[[:cntrl:]]';
  ```

  On PostgreSQL the name of any object will do, a type or a function too.

  The source may have changed since the dump. In the file itself, look for a
  line that starts with `\` outside a function's body (PostgreSQL), and for
  `DROP`, `ALTER`, `GRANT` and `INSERT ... SELECT` that you do not expect.
- An SQL dump of a ClickHouse table with binary data in a String column has
  changed bytes: take it again, or compare with `dbdr verify`.
- The new refusals above, and `%2F` in file names.

## Limits that stay

- A manifest is JSON: ClickHouse names that are not UTF-8 are not exact
  there, so `verify` cannot match them.
- A line break in a name still starts a new line in a message.
- In a schema file, a role with a control character in its name has it as an
  escape in the `dbdr:role` line, so the check for missing roles names
  another one.
