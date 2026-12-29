# 0016 — A partitioned Postgres table is dumped twice and restored unpartitioned (design)

See the [research note](0016-postgres-partitioned-tables-research.md).

## Fix, part 1: read the partition structure

`introspectRelations` also reads, for each table:

- whether it is a partitioned parent (`relkind = 'p'`) and its key,
  from `pg_get_partkeydef(oid)`;
- whether it is a partition (`relispartition`), its parent from
  `pg_inherits`, and its bound from
  `pg_get_expr(relpartbound, oid)`;
- for older-style inheritance, its parents from `pg_inherits`.

These go on `entity` as `PartitionKey`, `PartitionOf`,
`PartitionBound` and `Inherits`.

## Fix, part 2: each row is dumped once (native format)

- A partitioned parent has no data of its own: `hasData` is false for
  it. Its rows are dumped under its partitions.
- Every data query reads `FROM ONLY <table>`: the fetch, the row count
  and the boundary query. For an ordinary table this changes nothing.
  For an inheritance parent it leaves out the children's rows, which
  are dumped under the children.

## Fix, part 3: the schema keeps the partitioning

- A parent's `CREATE TABLE` ends with `PARTITION BY <key>`.
- A partition is created as today, as a complete table with its own
  columns, constraints and indexes. After every table exists, the
  schema file attaches each one:
  `ALTER TABLE <parent> ATTACH PARTITION <child> <bound>;`
  Parents are attached before their own children's children, so
  several levels work. A default partition's bound is `DEFAULT`.
- An inheritance child gets
  `ALTER TABLE <child> INHERIT <parent>;` in the same place.
- The topological order gains an edge from each partition to its
  parent, so `--add-drop-statement` drops them in a valid order.

Why attach instead of `CREATE TABLE ... PARTITION OF`: a partition
created with `PARTITION OF` inherits the parent's primary key and
indexes, so dbdr would have to work out which of the partition's own
constraints and indexes to leave out. With `ATTACH`, Postgres matches
the partition's existing key to the parent's. Checked by hand on
PostgreSQL 18.7: a parent and a child, each created with its own
primary key, attach cleanly, the child keeps one index, and a `COPY`
into the child is visible through the parent.

## Fix, part 4: the portable format carries one table

The portable schema has no notion of partitioning, and its purpose is
to move data to another engine. A partition is left out of both the
portable schema and the portable data. The parent is dumped as one
table holding every row (its query keeps reading without `ONLY`). The
book's chapter on the portable format says that partitioning is not
carried.

Inheritance children are different tables with their own columns, so
they stay in the portable dump, and their parent is read with `ONLY`.

## Tests

- **Unit** (`postgres/ddl_test.go`, new): from hand-built entities,
  the schema text for a range-partitioned parent, a list-partitioned
  one, a default partition, a two-level tree and an inheritance child;
  and the attach order.
- **Unit:** `hasData` for a parent, a partition and a plain table; the
  portable table list leaves partitions out.
- **Integration** (new case `pg-partitions`, PostgreSQL 18): a table
  partitioned by range with a primary key, a default partition and one
  sub-partitioned partition, plus an inheritance pair.
  - native: after restore, `pg_get_partkeydef` and every bound match
    the source; counts match per partition and in total; `count(*)
    FROM ONLY parent` is 0; a new row inserted through the parent lands
    in the right partition; restoring the data into a schema made by
    `pg_dump --schema-only` gives the same counts.
  - portable to Postgres and to ClickHouse: one table, every row once.
- **By hand:** the `ev` example in the research note.

## Not covered

- Partition-level settings that `pg_dump` carries and dbdr still does
  not (tablespaces, storage parameters, ownership, grants). Those are
  part of the reporter's D9.
- `scripts/integration.sh` defaults to PostgreSQL 17.10. This case is
  written to pass on 17 and 18; moving the default to 18 is the reporter's
  D18 and is not part of this fix.

## As implemented (2026-12-24)

- Code: `postgres/entity.go`, `introspect.go` (`introspectParents`),
  `ddl.go` (`attachStatements`), `native.go`, `xportable.go`.
- **Found while implementing, and fixed with it:**
  - A partition must not have an identity column of its own, or
    Postgres refuses to attach it. A partition's column is written
    without the identity; the parent's applies.
  - A foreign key that references a partitioned table has one more
    `pg_constraint` row per partition on the referencing table. These
    were written out as extra constraints. They are now left out.
  - `pg_stats` can hold two rows for a column (own rows, and own plus
    children's). The boundary query now picks the one that matches the
    rows it reads, and a table with no statistics falls back to
    `percentile_disc` instead of failing.
- Checked on PostgreSQL 18.7 with a two-level tree, a default partition,
  an identity column, foreign keys and an inheritance pair: counts,
  bounds, indexes and constraints match the source, also when the data
  is restored into a schema made by `pg_dump`.
- Also run on 2026-12-25 on PostgreSQL 17.10, the integration script's
  default image: all 16 cases pass, `pg-partitions` among them.
- **Not covered:** an archive made by v0.10 or earlier still holds a
  partitioned table's rows twice. The README says to dump again.
- Tests: `postgres/ddl_test.go`, integration case `pg-partitions`.
