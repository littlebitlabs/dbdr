# 0035 — PostgreSQL 18.7: a schema dump of a database with a view cannot be restored (design)

Research: [0035 research](0035-server-column-option-research.md).
**Approved** by the owner of the project on 2026-12-30.

## Fix

`columnDetailStatements` leaves `pg_attver` out of a column's options. A column
that has no other option gets no `SET (...)` statement.

## Considered and rejected

- **Write only the options that the documentation names** (`n_distinct`,
  `n_distinct_inherited`). An option that a later version adds would be lost
  without a word.
- **Skip views only.** The restore would work, but the source's number would
  still be set on the columns of the destination's tables.

## Left as it is

A schema file that v0.25.2 or earlier wrote keeps its lines. The research note
has the way out.

## Tests

- Unit: `TestColumnDetailStatements` has a column with `pg_attver` alone, and one
  with `n_distinct` beside it.
- Integration: `pg-schema-complete` has a view, so it fails without the fix on
  18.7.
