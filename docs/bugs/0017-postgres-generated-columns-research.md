# 0017 — A Postgres generated column is dumped as a DEFAULT, and its table cannot be restored (research)

Found on 2026-12-25 by reading the code while checking a list of
requested features, then reproduced the same day with dbdr built from
`9a94f39`, against PostgreSQL 18.7; see "Reproduction" below.

## Symptom

A table with a generated column
(`total int GENERATED ALWAYS AS (a + b) STORED`):

- The schema dump exits 0 and writes the column as
  `"total" integer DEFAULT (a + b)`.
- `dbdr restore --schema` stops at that table:
  `ERROR: cannot use column reference in DEFAULT expression (SQLSTATE 0A000)`.
- The native data archive holds the generated value as an ordinary
  field. Loaded into a table that has the generated column (the source
  itself, or a schema made by `pg_dump`), the load fails:
  `ERROR: row field count is 3, expected 2 (SQLSTATE 22P04)`.

So neither the schema nor the data of such a table can be restored by
dbdr, and the dump says nothing.

## Root cause

**The schema.** `introspectColumns` reads a column's expression from
`pg_attrdef` and its identity from `attidentity`, but never
`attgenerated` (`postgres/introspect.go:178-191`, scan at `:201`).
Postgres stores a generated column's expression in `pg_attrdef` too, so
it arrives in `column.Default`. `columnDDL` then writes any non-empty
`Default` as `DEFAULT <expr>` (`postgres/ddl.go:71-83`). A default may
not name another column, so Postgres refuses the statement.

**The data.** The dump reads `SELECT * FROM <table>`
(`postgres/native.go:340`), which includes generated columns. The load
is `COPY <table> FROM STDIN (FORMAT binary)` with no column list
(`postgres/native.go:453`). Postgres does not accept a value for a
generated column in `COPY`, and without a column list it expects only
the other columns, so the field counts differ.

## Affected

- Every Postgres table with a generated column, in the schema dump and
  in the native format. Reproduced with a `STORED` column. PostgreSQL 18
  also has `VIRTUAL` generated columns (the default kind there); the
  code path is the same, **not run**.
- The portable format carries the column as an ordinary column with
  its values. What a portable restore into Postgres or ClickHouse then
  creates was **not run**; from reading, it becomes a plain column that
  is no longer generated.
- Not affected: identity columns (`GENERATED ... AS IDENTITY`), which
  have their own handling, and ClickHouse.

Found in the same run, and **not part of this bug**: a column whose
type is an enum, a domain or an extension type (`vector(3)`) is written
by type name with no `CREATE TYPE` or `CREATE EXTENSION`, and the
schema restore fails with `type "..." does not exist`. That is the
missing object kinds of issue #23, with the same silence as issue #39.

## Severity

**High.** The dump exits 0, and the table can then be restored neither
from the schema file nor, into a correct schema, from the data archive.
The failure is loud, but it comes at restore time, when the backup is
needed. No data is lost or changed silently.

## Reproduction

PostgreSQL 18.7 (`pgvector/pgvector:pg18`), dbdr from `9a94f39`.

```
CREATE TABLE t (a int, b int, total int GENERATED ALWAYS AS (a + b) STORED);
INSERT INTO t (a, b) VALUES (1, 2), (3, 4);

dbdr -e=postgres -db=b_gen --only=schema -o=b_gen.sql          exit 0
    "total" integer DEFAULT (a + b)
dbdr restore -e=postgres --schema=b_gen.sql   (database dropped first)
    statement 2/2: ERROR: cannot use column reference in DEFAULT expression (SQLSTATE 0A000)     exit 1

dbdr -e=postgres -db=b_gen2 --only=data -fmt=native -o=gen2.zip   exit 0
TRUNCATE t;
dbdr restore -e=postgres --data=gen2.zip
    load "public"."t" (attempt 1/6): ERROR: row field count is 3, expected 2 (SQLSTATE 22P04)    exit 1
```
