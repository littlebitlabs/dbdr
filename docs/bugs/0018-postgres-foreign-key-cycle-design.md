# 0018 — A Postgres schema with a foreign-key cycle cannot be restored (design)

Research: [0018 research](0018-postgres-foreign-key-cycle-research.md).
**Approved on 2026-12-25 with options 1(a) and 2(a). Fixed; see "As implemented".**

## Fix: foreign keys are added after the tables exist

`createTableStatement` no longer writes foreign-key constraints. After
every table has been created (and after the "attach partitions"
section that bug 0016 added), the schema file has a new section:

```
-- Foreign keys
ALTER TABLE "public"."a" ADD CONSTRAINT "a_b_fk" FOREIGN KEY (b_id) REFERENCES b(id);
ALTER TABLE "public"."b" ADD CONSTRAINT "b_a_id_fkey" FOREIGN KEY (a_id) REFERENCES a(id);
```

in table order, then constraint name. Primary keys, unique and check
constraints stay inside `CREATE TABLE`.

With `--add-drop-statement`, the file drops those foreign keys before
it drops any table (`ALTER TABLE IF EXISTS ... DROP CONSTRAINT IF EXISTS
...`), in the same preamble that already drops the views. Tables are
still dropped without `CASCADE`, so nothing outside the dump is removed.

The cycle comment in the schema file stays, reworded, since a cycle no
longer changes whether the file can be applied. The dump also prints
the same line on the terminal.

## Open decisions

1. **Which foreign keys move.** (a) *Recommended:* all of them, always.
   One rule, the same layout `pg_dump` uses, and no dependence on the
   cycle detection being right. The schema file's layout changes for
   every Postgres user. (b) Only the foreign keys between tables of a
   cycle. Smaller change to existing files, two code paths.
2. **The data of a cycle.** With either option the schema restores, but
   a native load into tables of a cycle can still be refused by the
   foreign keys (research, "Affected"). (a) *Recommended:* leave that
   to issue #24, which loads data before foreign keys for every table,
   and say so in the README. (b) Do it here: when `dbdr restore` gets
   both `--schema` and `--data`, apply the foreign-key section after
   the data. That is most of issue #24 and needs `dbdr restore` to tell
   the section apart in the schema file.

## Tests

- Unit (`postgres/ddl_test.go`): a table with a foreign key yields a
  `CREATE TABLE` without it and one `ALTER TABLE ... ADD CONSTRAINT`;
  order of the section for several tables.
- Integration (`scripts/integration.sh`, new case `pg-fk-cycle`): the
  two-table cycle and a self-reference; the schema restores into an
  empty server and `pg_constraint` lists the same foreign keys as the
  source; a schema dumped with `--add-drop-statement` can be applied
  twice. The existing Postgres cases must still pass, since every
  schema file changes under option 1(a).
- By a person: the reproduction in the research note, before and after.

## Not covered

- Loading data into tables of a cycle (open decision 2).
- Deferrable constraints: `pg_get_constraintdef` already writes
  `DEFERRABLE` where the source has it, and that is kept.

## As implemented

- As designed, with open decisions 1(a) and 2(a): every foreign key is
  added in the "Foreign keys" section, and loading data into the tables
  of a cycle is left to issue #24.
- **Found while implementing, and fixed with it:** a foreign key on a
  partitioned table has one `pg_constraint` row per partition as well.
  Those were written inside each partition's `CREATE TABLE`. Added
  again by name after the parent's they would fail, so they are left
  out; adding the parent's, after the partitions are attached, creates
  them.
- The foreign-key drops of `--add-drop-statement` also fix something
  the research did not list: a schema file with drop statements could
  not be applied twice whenever one table referenced another, cycle or
  not, because the referenced table could not be dropped.
- The cycle line is now a note, in the file and on standard error.
- Run on 2026-12-25 on PostgreSQL 17.10 and 18 (integration case
  `pg-fk-cycle`): a two-table cycle with a deferrable constraint, a
  self-reference with rows, a parent and child with rows, and a
  partitioned table with a foreign key. `pg_constraint` lists the same
  foreign keys as the source, a foreign key is enforced afterwards, and
  a schema with drops applies twice. The other Postgres cases pass with
  the new layout.
- **Not covered:** data in the tables of a cycle (issue #24).
- Tests: `postgres/ddl_test.go`, integration case `pg-fk-cycle`.
