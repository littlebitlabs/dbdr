# 0017 — A Postgres generated column is dumped as a DEFAULT, and its table cannot be restored (design)

Research: [0017 research](0017-postgres-generated-columns-research.md).
**Awaiting approval. Nothing is fixed yet.**

## Fix, part 1: the schema says the column is generated

`introspectColumns` also reads `a.attgenerated` (`''`, `'s'` stored,
`'v'` virtual). `column` gains a `Generated` field. `columnDDL` writes

```
"total" integer GENERATED ALWAYS AS (a + b) STORED
```

for `'s'` and `... VIRTUAL` for `'v'`, and never `DEFAULT` for such a
column. `VIRTUAL` is written only because the source had it, so a dump
of an older server never contains it.

## Fix, part 2: generated values are not dumped (native format)

A generated column's value is computed by the destination; it is not
data. The native dump selects the table's non-generated columns by
name, in column order, instead of `*`. The load names the same columns:
it asks the destination for the table's non-generated columns in
column order and runs `COPY <table> (<columns>) FROM STDIN`.

For a table without generated columns the bytes in the archive and the
statement's effect are the same as today, so existing archives of such
tables load unchanged.

## Fix, part 3: the portable format

A portable schema has no generated columns. The column stays an
ordinary column with its values, as today, and the dump prints one line
per such column: `<table>.<column>: generated column, carried as plain
values`. Leaving something out of what a format can express is said,
not done silently.

## Open decisions

1. **Old archives.** A native archive made before this fix holds the
   generated value as a field. Options: (a) *recommended* — refuse it
   as today (the field counts differ, the load fails loudly) and say in
   the README to dump again; (b) detect the extra field and skip it,
   which needs the archive to say which column it is, and it does not.
2. **Column names in every `COPY`.** Part 2 names columns only to leave
   the generated ones out; the order still comes from the destination.
   Recording the source's column names in the archive is issue #24 and
   is not part of this fix.

## Tests

- Unit (`postgres/ddl_test.go`): `columnDDL` for a stored and a virtual
  generated column, and for an identity column and a plain default,
  which must not change.
- Unit (`postgres/native_test.go`): the column list built for a table
  with and without generated columns.
- Integration (`scripts/integration.sh`, new case `pg-generated`): a
  table with a stored generated column and rows; schema and native
  data restore into an empty server; the column is still generated
  (`attgenerated`), and counts and checksums match. On PostgreSQL 18
  the case also covers a virtual column.
- By a person: the reproduction in the research note, before and after.

## Not covered

- Enum, domain and extension types, which are issue #23.
- A portable restore does not recreate the column as generated.
