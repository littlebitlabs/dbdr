# 0016 — A partitioned Postgres table is dumped twice and restored unpartitioned (research)

Reported by Commotion on 2026-12-24 (their item D24), from a run
against PostgreSQL 18 with dbdr v0.10.1. Reproduced here on 2026-12-24 with dbdr built from `31d59a8`, against
PostgreSQL 18.7; see "Reproduction" below.

## Symptom

A table with 1 parent and 21 partitions:

- The data archive holds the rows under the parent and again under each
  partition.
- The schema file creates 22 ordinary, unrelated tables. `PARTITION BY`
  and the link between parent and partitions are gone.

Both commands exit with status 0.

## Root cause

**Parent and partitions are both treated as plain tables.**
`introspectRelations` reads relations of kind `r` (ordinary table, which
includes each partition) and `p` (partitioned parent), and maps both to
`kindTable` (`postgres/introspect.go:71`, `introspect.go:91-93`).
Nothing reads `pg_inherits`, `relispartition` or the partition key, and
the DDL writer has no partition clause.

**The data follows from that.** Every `kindTable` has data
(`postgres/entity.go:108-110`). The fetch is
`SELECT * FROM <table>` (`postgres/native.go:309`). For a parent, that
query returns the rows of all its partitions. Each partition is then
dumped again under its own name.

## Affected

- Every Postgres database with declarative partitioning, in the native
  format. The portable format lists tables the same way
  (`postgres/xportable.go:83`) and is expected to behave the same; not
  run.
- Tables using older inheritance (`INHERITS`) should behave the same,
  since a `SELECT` from the parent includes its children. From reading;
  not run.
- What a restore produces depends on the schema it meets:
  - **dbdr's own schema:** every table has its own correct row count,
    so a count check passes, but the data is stored twice, new rows
    inserted into the parent no longer reach a partition, and partition
    pruning and detach/drop of old partitions no longer work.
  - **A real partitioned schema** (from `pg_dump`, or migrations): the
    parent's entry routes every row into the partitions, then each
    partition's entry loads them again. Rows are doubled, or the load
    fails on a primary key.

## Severity

**High** for a database that uses partitioning. The restored database
differs in structure from the source, silently, and a restore into the
correct structure doubles the data. Databases without partitioned
tables are not affected.

## Reproduction

`ev` is partitioned by range on a date into `ev_2026_01` (526 rows) and
`ev_2026_02` (474 rows); 1,000 rows in all. Every command exited 0.

- The schema file has three plain `CREATE TABLE` statements and no
  `PARTITION` clause.
- The archive has three entries: `public.ev` (27,021 bytes),
  `public.ev_2026_01` (14,223) and `public.ev_2026_02` (12,819).
- Restored with dbdr's schema: three ordinary tables
  (`relkind = 'r'`, `relispartition = false`) holding 1,000, 526 and
  474 rows.
- Restored into a hand-made partitioned `ev` with no primary key:
  `SELECT count(*), count(DISTINCT id) FROM ev` gives 2000 and 1000.

The portable format and `INHERITS` tables were not run.
