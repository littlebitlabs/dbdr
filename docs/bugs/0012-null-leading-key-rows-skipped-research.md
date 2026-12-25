# 0012 — Chunked dumps skip rows whose leading key is NULL (research)

Reported by Commotion on 2026-12-24 (their item D5), from a run against
ClickHouse 26.10.4 with dbdr v0.10.1. Reproduced here on 2026-12-24 with dbdr built from `31d59a8`, against
ClickHouse 26.10.39.10 and PostgreSQL 18.7; see "Reproduction" below.

## Symptom

```
CREATE TABLE d5.t (k Nullable(UInt32), id UInt64, v String)
  ENGINE=MergeTree ORDER BY (k,id) SETTINGS allow_nullable_key=1;
INSERT INTO d5.t SELECT if(number%10=0, NULL, toUInt32(number)), number, 'x' FROM numbers(300000);

$ dbdr ... -db=d5 --only=data ...
  d5.t: computing 2 range boundaries on k ... range 1/3, 2/3, 3/3 done     (exit status 0)
$ dbdr restore ...                                                          (exit status 0)
SELECT count(), countIf(k IS NULL) FROM d5.t  ->  270000   0
```

30,000 of 300,000 rows are missing from the dump, with no warning.

## Root cause

A table larger than `--fetch-batch-size` is read as a series of ranges
on its leading key. `buildRangePredicates` writes those ranges as
`key <= b1`, `key > b1 AND key <= b2`, ..., `key > bN`
(`clickhouse/native.go:289-301`, `postgres/native.go:285-301`). A
comparison with NULL is never true, so a row with a NULL key belongs to
no range and is never fetched. The ranges were assumed to cover every
row (`clickhouse/native.go:130`), and nothing counts the rows fetched
against the `count()` taken a few lines earlier.

The same function serves four call sites:

| Path | Call site |
|---|---|
| ClickHouse native | `clickhouse/native.go:172` |
| ClickHouse portable | `clickhouse/xportable.go:399` |
| Postgres native | `postgres/native.go:193` |
| Postgres portable | `postgres/xportable.go:306` |

## Affected

- **ClickHouse:** a table over the batch size whose first sort-key
  expression can be NULL. That requires `allow_nullable_key=1`, so it
  is uncommon.
- **Postgres:** a table with no primary key and a unique constraint.
  `introspectPrimaryKeys` falls back to the first unique constraint
  (`postgres/introspect.go:239-277`), and its columns may be NULL. This
  is an ordinary schema. Reproduced.
- **NaN, ClickHouse only:** a floating-point leading key holding NaN
  is lost the same way, since NaN compares false in both directions.
  Reproduced. Postgres orders NaN above every other value, so the last
  range should pick it up; not run.
- Tables at or under the batch size are read in one query with no
  predicate and are not affected.
- **The ClickHouse SQL format loses the same rows.** It pages by a
  different method, a cursor on the key (`clickhouse/data.go:240`), and
  a NULL key never compares greater than the cursor. Reproduced; the
  cause in that function was not traced further.

## Severity

**High.** Rows are silently left out of a dump that reports success,
and the restore reports success too. The trigger is narrow on
ClickHouse and ordinary on Postgres.

## A related trap for testing

Commotion's first check missed this loss: `sum(cityHash64(*))` ignores
any row containing a NULL, so 300,000 rows and the surviving 270,000
gave the same checksum. A test for this bug must compare row counts, or
hash `toString(tuple(*))`.

## Reproduction

Each table has 300,000 rows, 30,000 of them with a NULL (or NaN)
leading key, except the SQL-format case, which has 3,000 and 300 and
ran with `--fetch-batch-size=500`. Every dump and restore exited 0.

| Engine | Format | Key | Rows restored | NULL or NaN keys restored |
|---|---|---|---|---|
| ClickHouse | native | `Nullable(UInt32)` | 270,000 | 0 |
| ClickHouse | native | `Float64` with NaN | 270,000 | 0 |
| ClickHouse | portable | `Nullable(UInt32)` | 270,000 | 0 |
| ClickHouse | portable | `Float64` with NaN | 270,000 | 0 |
| ClickHouse | SQL | `Nullable(UInt32)` | 2,700 of 3,000 | 0 |
| Postgres | native | `int UNIQUE`, no primary key | 270,000 | 0 |
| Postgres | portable | `int UNIQUE`, no primary key | 270,000 | 0 |

The portable dump even prints the short count as if it were the total:
`d5.t: 270000 row(s) -> d5p_t.dbdata`.
