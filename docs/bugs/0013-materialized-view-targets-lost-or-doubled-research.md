# 0013 — Materialized-view target tables restore short by default, and doubled with `--dump-mv-data` (research)

Reported by a user on 2026-12-24 (their item D1), from runs against
ClickHouse 26.10.4 with dbdr v0.10.1. Reproduced here on 2026-12-24 with dbdr built from `31d59a8`, against
ClickHouse 26.10.39.10 and PostgreSQL 18.7; see "Reproduction" below.

## Symptom

The reporter's store keeps detailed tables for 1 to 7 days and rollup
tables, filled by materialized views, for up to about 3 years.

- **Default flags:** 16 of 40 tables came back short, with exit status
  0. `cgroups_history` held 6,000 rows and restored 2,384.
- **With `--dump-mv-data`:** the same table restored 8,384 rows, which
  is its own 6,000 plus the 2,384 the view produced again.

Neither run printed a warning.

## Root cause

**Default: the target's data is left out.** `shouldDumpData` skips the
data of every materialized view and of every table that is the `TO`
target of one (`clickhouse/entity.go:109-120`). The stated assumption is
that the view's trigger rebuilds the target when the source table's rows
are loaded (`entity.go:102-108`). That holds only while the source still
has every row the target was built from. Once the source's TTL has
removed rows, the target is the only copy, and the dump does not contain
it. `DumpNative` skips such a table with a bare `continue` and prints
nothing (`clickhouse/native.go:97-99`).

**`--dump-mv-data`: the native restore creates the views first.**
`runRestore` applies the whole schema file, then loads the data
(`cmd/dbdr/restore.go:88-128`). The views therefore exist while the
source tables load, their triggers fill the targets, and then each
target's own dumped rows are added on top.

The SQL format avoids this by writing each object's `CREATE` followed at
once by its data, in dependency order, so a source table is loaded
before the view that reads it exists (`clickhouse/clickhouse.go:243-258`).
A native dump is always two files, a schema and a data archive, and has
no equivalent ordering. The help text's description of `--dump-mv-data`
as an exact snapshot (`internal/config/config.go:499`) is therefore not
true for the native format.

## Affected

- Every ClickHouse database with a materialized view that writes `TO` a
  table, when that table holds rows its source no longer has. Rollup
  and history tables are the usual case.
- With default flags: SQL and native formats both.
- With `--dump-mv-data`: the native format only. The SQL format
  replayed through `dbdr restore` came back exact.
- The reporter's workaround, which restored every table exactly: restore
  the schema, `DETACH VIEW ... PERMANENTLY` each view, restore the
  data, `ATTACH TABLE` each view.

## Severity

**High.** History that exists nowhere else is left out of a default
dump, and the one flag meant to keep it produces doubled rows on a
native restore. Both report success. The README describes the default
as a trade-off, but nothing at run time names the tables whose data was
left out.

## Reproduction

`d1.src` feeds `d1.hourly` (`SummingMergeTree`) through a materialized
view. 6,000 rows were inserted, then the oldest 2,880 were deleted from
`d1.src`, as a TTL would. Source state: `sum(v)` is 3,120 in `src` and
6,000 in `hourly`. Every command exited 0.

| Dump | Entries in the archive | `sum(v)` in restored `hourly` |
|---|---|---|
| Native, default flags | `src` only | 3,120 (2,880 lost) |
| Native, `--dump-mv-data` | `src`, `hourly` | 9,120 (3,120 added twice) |
| SQL, `--dump-mv-data` | n/a | 6,000 (exact) |

The default dump printed `1 table(s)` and nothing about `hourly`.
