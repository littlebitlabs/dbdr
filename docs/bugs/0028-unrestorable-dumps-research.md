# 0028 — Dumps that succeed and cannot be restored; recomputed columns (research)

Found on 2026-12-29 during [0026](0026-silent-omissions-research.md) and
[0027](0027-portable-values-research.md), and reproduced the same day with
dbdr built from `8cde15d` against ClickHouse 26.10.40.7 and PostgreSQL 17.10.
Line numbers are of that commit. No issue is open yet. The fix is proposed in
the [0028 design](0028-unrestorable-dumps-design.md).

## Symptom

The dump exits 0, and the restore fails for reasons that lie in dbdr and not
in the data. Whoever does not test a restore finds out when the source is
gone. The rows are in the dump in every case below.

## 1. Portable

| Source | Destination | Restore |
|---|---|---|
| PG `bytea`; CH `FixedString` | PostgreSQL | exit 1, `unable to encode … into binary format for bytea` |
| `date[]`, `timestamp[]`, `bytea[]`; CH `Array(Date)`, `Array(DateTime64)` | PostgreSQL | exit 1, the same for the array |
| CH `Array(Array(Int32))` | PostgreSQL | exit 1, the same |
| CH `Array(Array(Int32))` with `[[],[1]]` | ClickHouse | **panic**, exit 2: `reflect.Set: value of type []string is not assignable to type []int32` |
| **Any PG array column that may be NULL** | ClickHouse | exit 1, `Nested type Array(Int32) cannot be inside Nullable type` |
| PG `jsonb` `"x"` | PostgreSQL | exit 1, `invalid input syntax for type json` |
| The same | ClickHouse | **exit 0, and the value is `x`** |
| PG `numeric(5,-2)` | ClickHouse | exit 1, `Negative scales … are not supported` |

Causes:

- `pgGoValue` hands a `bytes` value over as a Go string
  (`internal/dumper/postgres/xportable.go`, the `default` branch), and
  `pgArray` turns every element into text with `fmt.Sprint`. pgx has no
  encoding from text for these types. With `[]byte`, and with
  `pgtype.Array`, all twelve types tried were stored correctly.
- `chGoArray` (`internal/dumper/clickhouse/xportable.go`) takes the type of
  the slice from the last element, and `[]string` for an empty one.
- `renderCreateTable` puts `Nullable(..)` around every type.
- pgx decodes JSON into Go values. A string loses its quotes on the way.

**The restore says why it fails and is right:** a `String` that is not UTF-8
into a PostgreSQL `text`, and `NaN` in a `numeric` into a ClickHouse
`Decimal`. Neither has an equivalent.

## 2. PostgreSQL, native: `NOT VALID` constraints

A `CHECK` added with `NOT VALID` tolerates the rows that were there before.

- On a table it is written inside `CREATE TABLE` (`introspect.go:249`,
  `ddl.go`, `createTableStatement`). PostgreSQL ignores `NOT VALID` there and
  checks every row: `new row for relation "t" violates check constraint "nv"`,
  exit 1, no rows in that table or any after it.
- On a domain it is written inside `CREATE DOMAIN`, which is a syntax error.
  The **schema** cannot be restored then, whatever the rows are.

Foreign keys are not affected: they are added after the rows, as written.

## 3. ClickHouse, native and SQL: `MATERIALIZED` columns

`SELECT *` does not return them (`native.go:453`, `data.go:278`, `:344`), so
they are not in the dump, and the server computes them again on the load. If
the expression is not a function of the row alone, or was changed since, the
values differ. `r UInt64 MATERIALIZED rand64()`:

    source:   1  8801129218682576089
    restored: 1  12078241817583145460

`now64()` gave the time of the restore. Both exit 0, without a note. A
creation time kept in such a column is lost. Not documented.

What the server allows: `INSERT INTO t (id, r) FORMAT Native` with
`insert_allow_materialized_columns = 1` stores the values as sent. Without
the column list, the column in the data is ignored and computed again.

**Portable:** a table with a `MATERIALIZED`, `ALIAS` or `EPHEMERAL` column
cannot be dumped at all, exit 1: `unexpected column count 1, want 2`. The
column list has them (`introspectColumnsPortable`) and `SELECT *` does not.

## 4. Seen on the way: portable dumps that fail

These end the dump with exit 1 and name the column. Nothing is lost silently,
but types that the documentation lists cannot be dumped:

| PostgreSQL type | |
|---|---|
| **`json`, `jsonb`** with an object or a number | listed as supported |
| **`numeric` without precision** | listed as supported |
| an array with a NULL element, from either engine | not mentioned |
| `time`, `interval`, ranges, `point`, `bit`, `oid`, domains over numbers | documented as "becomes `string`, with a warning" |
| `infinity` as a date or timestamp | not mentioned |

From ClickHouse: `Int128` to `UInt256`, listed as supported, and `Tuple`,
`Map`, `JSON`, `Variant`, documented as becoming `string`.

## Severity

- **High:** `bytea`, nullable arrays into ClickHouse, `NOT VALID`. Common
  features, and a backup that turns out useless.
- **Medium:** `MATERIALIZED`. Values change silently, but in most tables the
  expression depends on the row alone and gives the same again.
- **Medium:** the failing dumps of section 4. Loud, but contrary to the
  documentation.

## What a user can do now

- Portable: `--format=native` within one engine. For ClickHouse, create the
  table by hand with `Array(..)` in place of `Nullable(Array(..))`, and
  restore with `--data` alone.
- `NOT VALID`: take the constraint out of the schema file, restore, and add
  it with `ALTER TABLE .. ADD CONSTRAINT .. NOT VALID`.
- `MATERIALIZED` with `now()` or `rand()`: keep a copy of the column with
  `INSERT INTO copy SELECT id, r FROM t`.
