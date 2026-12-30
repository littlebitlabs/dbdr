# 0035 — PostgreSQL 18.7: a schema dump of a database with a view cannot be restored (research)

Found on 2026-12-30 with v0.25.2 on PostgreSQL 18.7, while the databases of a
real installation were dumped and restored. Reproduced the same day on the
image `pgvector/pgvector:pg18` (18.7). PostgreSQL 17.10 is not affected. The
fix is proposed in the [0035 design](0035-server-column-option-design.md).

## Symptom

```sql
CREATE TABLE t (id int);
CREATE VIEW v AS SELECT id FROM t;
```

The dump exits 0. The restore stops:

```
statement 8/9 (ALTER TABLE ONLY "public"."v" ALTER COLUMN "id" SET ("pg_attver"='42637096')):
ERROR: ALTER action ALTER COLUMN ... SET cannot be performed on relation "v" (SQLSTATE 42809)
```

Any database with a view of its own is affected. A database without one
restores, but the option of the source is set on every column of its tables.

## Cause

On 18.7 the server itself keeps `pg_attver=<number>` in
`pg_attribute.attoptions`, for the columns of tables and views alike. On 17.10
`attoptions` is NULL for the same two relations.

`introspectColumnDetails` (`internal/dumper/postgres/details.go`) reads
`attoptions` of every column, and `columnDetailStatements` writes all of it as
`ALTER TABLE ONLY ... ALTER COLUMN ... SET (...)`. For a view the server refuses
that. `pg_dump` 18.7 writes no such statement.

## Severity

High. The dump looks complete, and the fault is found only when the restore is
tried. The rows are in the archive. Way out for a schema file that exists:
remove its lines with `SET ("pg_attver"=`. The example above restores that way.
