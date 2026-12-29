# 0028 — Dumps that succeed and cannot be restored; recomputed columns (design)

Research: [0028 research](0028-unrestorable-dumps-research.md).
**Approved on 2026-12-29** by two independent reviews, with option (a) for
every decision and the changes at the end.

## Part 1. Portable restore into PostgreSQL

`pgGoValue` returns `[]byte` for `bytes`. `pgArray` returns a `pgtype.Array`
with the elements converted one by one and the dimensions of the value,
nested arrays included. Tried by hand with `bytea` and arrays of twelve types.
An array without a list of dimensions was stored as NULL, so an empty one
needs care and a test of its own.

PostgreSQL has no arrays of unequal length, `[[1,2],[3]]`: the load fails and
names the column. **Existing dumps become restorable** by this part.

## Part 2. Portable restore into ClickHouse

- `chGoArray` builds the slice from the column's type and not from an
  element. No more panic.
- An array column is `Array(..)`, never `Nullable(Array(..))`. For NULL in
  such a column see decision 1.
- `numeric` with a negative scale becomes `Decimal(p - s, 0)`: `(5,-2)` is
  `Decimal(7, 0)`.

## Part 3. Portable dump

- **PostgreSQL:** the column list replaces `SELECT *`. `json`, `jsonb` and
  every type without an equivalent are selected as `column::text`, which is
  the server's own text. This makes JSON exact and removes the failures for
  `time`, `interval`, ranges and the like.
- **ClickHouse:** the column list has the ordinary and the `MATERIALIZED`
  columns, the latter as plain values with a note, as PostgreSQL's generated
  columns are today. `ALIAS` and `EPHEMERAL` columns hold no data and are left
  out with a note. Types without an equivalent, and integers above 64 bits,
  are selected as `toString(column)`; the integers become `string`, with the
  warning.

## Part 4. `NOT VALID`

- On a table: the constraint is left out of `CREATE TABLE` and added in the
  post-data section, before the foreign keys, with the server's own text,
  which ends in `NOT VALID`. Children come before their parents: PostgreSQL
  then merges the two (tried). A constraint that a child only inherits
  (`conislocal` false) is not written for it.
- On a domain: `ALTER DOMAIN .. ADD CONSTRAINT .. NOT VALID`, also in
  post-data, since rows of a table may break it too.

## Part 5. `MATERIALIZED` columns, native and SQL

- The dump names its columns: ordinary and `MATERIALIZED`. A table without the
  latter keeps `SELECT *`, and its dump does not change by a byte.
- **Native:** the archive gets the entry `columns.json` that PostgreSQL
  archives have (`config.NativeColumnsEntry`), for such tables only. The load
  then names the columns and sets `insert_allow_materialized_columns`.
- **SQL:** the file sets the same before the first such `INSERT`.
- Without `columns.json`, as in every existing archive, the server computes
  the column as before, and the restore now says so by name. It needs the
  destination's column list for that, one query per run.

An older dbdr loads the new archive as it loads one of today: without a column
list, the server ignored the extra column and computed it (tried).

## Decisions for the reviewer

**1. NULL in an array column, into ClickHouse,** which has no such thing.

- (a) *Recommended:* store an empty array, and warn with the column and the
  number of rows. Cost: NULL and empty are the same afterwards, which is said.
- (b) Refuse the load. Cost: databases with such rows cannot go to ClickHouse.

**2. A new format version for archives with `MATERIALIZED` columns.**

- (a) *Recommended:* none. An older dbdr gets from a new archive what it gets
  from an old one, so nothing is read worse than before.
- (b) The next free number, 7: an older dbdr refuses. Cost: every ClickHouse
  database with one such column needs the new dbdr to restore.

**3. The other dumps that fail: `numeric` without precision, NULL inside an
array.** They are not silent.

- (a) *Recommended:* fix them here, because version 6 of
  [0027](0027-portable-values-design.md) is being made now, and later they
  would need a version of their own. In version 6 each element of an array
  has the same NULL mark as a column. `numeric` is a `decimal` without
  precision: `numeric` in PostgreSQL, `String` with a warning in ClickHouse.
  Only dumps that have them get version 6, and no older dbdr can make those.
- (b) Correct the documentation. Cost: plain `numeric` still cannot be dumped.

Stays an error in both: `infinity`, and `NaN` in a `numeric` into ClickHouse.

## Tests

Written first, and failing before the fix.

Unit: `pgArray` and `chGoArray` for every kind, empty, with an empty inner
array, with NULL, nested; the column list of a dump for each kind of column;
the order of `NOT VALID` statements for a parent, a child and a domain;
`columns.json` only where needed; the text of each warning.

Integration:

- `portable-values` of 0027 gets these types too, in all four directions.
- `pg-not-valid`: a table, a partitioned table with the constraint on the
  parent, one with it on both, and a domain, each with a row that breaks it.
  After the restore the rows are there, the constraint is still not valid, and
  a new row that breaks it is refused.
- `ch-materialized`: `rand64()`, `now64()`, one computed from the row, an
  `ALIAS` and an `EPHEMERAL` column, native, SQL and portable: values equal to
  the source. An archive of v0.23.1 restores with the note, and v0.23.1 loads a
  new archive.

By a person: restore a dump with a NULL array into ClickHouse. Is the warning
clear? Not covered: `insert_allow_materialized_columns` on older servers. It
is only sent for tables that have such a column.

## Documentation

README: the portable section and "Known limitations". Book: Volume I, chapter
6, A.7 and A.11. Release note: `bytea` and arrays in existing portable dumps
can now be restored; the way out for existing schema files with `NOT VALID`.

## Changes the reviews require

- A destination that has a `MATERIALIZED` column not at all, or as `ALIAS`:
  leave it out, with a note.
- The setting goes with each `INSERT`, not with a `SET` before it.
- `cityHash64(*)`, the checksum, skips `MATERIALIZED` columns: check.
- The text of a value depends on the session. Set `DateStyle`,
  `IntervalStyle`, `TimeZone`, `bytea_output` and `extra_float_digits`.
- `::text` of a domain over `character(5)` drops the padding.
- PostgreSQL 18: `NOT NULL .. NOT VALID` has `attnotnull` set, and `NOT
  ENFORCED` is not validated either, and does not end in `NOT VALID`.
- A NULL inside an array: `Array(Nullable(T))` for the innermost only, found
  with `unnest`.
- Release note: native dumps grow.

## As implemented

As designed, with these differences:

- Types without an equivalent are read with `format('%s', column)`, which
  keeps the padding, and not with `::text`.
- `infinity` works between two PostgreSQL servers
  ([0027](0027-portable-values-design.md)), and `NaN` in a `numeric` without a
  precision goes into ClickHouse, as text. `NaN` in a `numeric(p,s)` into
  ClickHouse stays an error.
- An array of nothing but empty arrays, `[[], []]`, is `{}` in PostgreSQL,
  which has no other; one warning per column with the number.
- The destination's columns are read for each table, not once per run: the
  load asks two questions about each table already.
- `cityHash64(*)` does skip `MATERIALIZED` columns (tried). A
  `dbdr verify` therefore does not notice other values in them. The checksum
  stays as it is, so that existing manifests keep their meaning.
- An older dbdr loads a new archive and computes the column, as said in part 5.
  An increment on top of an archive by an older dbdr adds a column list; the
  rows of the older archive then get computed values, without the note.

**Not tested:** `insert_allow_materialized_columns` on servers older than
26.10.

**Release note.** `bytea` columns and arrays in existing portable dumps can now
be restored into PostgreSQL. Native archives of ClickHouse tables with
`MATERIALIZED` columns grow by those columns. An existing schema file with a
`NOT VALID` constraint: move the constraint out of `CREATE TABLE` and add it
with `ALTER TABLE .. ADD CONSTRAINT .. NOT VALID` after the rows.
