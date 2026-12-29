# 0015 — A same-engine restore ignores `--database` and appends to existing rows (design)

See the [research note](0015-same-engine-restore-destination-research.md).

Four small fixes. Parts 1 and 2 each have a choice for you.

## Fix, part 1: `--database` is honoured or refused, never ignored

- **With a native archive and no `--schema`:** the archive's tables are
  loaded into the database named by `--database`. If the archive holds
  more than one database, the restore stops and says so.
- **With a same-engine `schema.sql`:** the database name is part of the
  file's text. If `--database` names a different database, the restore
  stops before connecting:
  `--database=<x> cannot rename a same-engine schema; <file> creates <y>`.

Alternative: refuse `--database` in both cases. That is the smaller
change, but the first case is safe, is what the help text already
promises, and gives the reporter a test restore beside live data as soon
as the schema exists there.

Rewriting the name inside `schema.sql` is not proposed here. It means
editing SQL text, including view definitions that name other tables,
and belongs with the reporter's D7 as a feature.

## Fix, part 2: a table that already has rows is not loaded into silently

Before loading a table, restore checks that it is empty (the same check
bug 0010's fix makes).

- **Option A (recommended): refuse.** The restore stops, names the
  table and its row count, and suggests `--append`. A new `--append`
  flag allows the load; with it, a failed attempt is not retried (bug
  0010). The check runs for every table in the archive before any table
  is loaded, so a refusal changes nothing.
- **Option B: warn and continue.** One line per non-empty table on
  standard error. No behaviour change, and the doubled-rows accident
  stays possible.

Option A is a behaviour change for anyone who appends on purpose today.
The book already tells operators not to.

## Fix, part 3: `--only=schema --add-drop-statement` drops views (ClickHouse)

`Dump` writes the view-drop preamble whenever `--add-drop-statement` is
set and the dump includes schema, not only in a combined dump
(`clickhouse.go:213`).

## Fix, part 4: the README

The paragraph at `README.md:349-353` is corrected: views are dropped up
front only with `--add-drop-statement`.

## Tests

- **Unit** (`cmd/dbdr/restore_test.go`, fake backend):
  - `-db=x --data=one-db.zip`: every `RestoreNative` call gets `x`.
  - `-db=x --data=two-db.zip`: error, no load.
  - `-db=x --schema=schema.sql` creating `y`: error before `Connect`.
  - `-db=y --schema=schema.sql` creating `y`: accepted.
  - a non-empty table: error naming it, no table loaded; with
    `--append`, loaded.
- **Unit** (`clickhouse/schema_test.go`): a schema-only dump with
  `--add-drop-statement` contains the preamble; without the flag it
  contains no `DROP`.
- **Integration** (new case `ch-restore-beside`): restore `shop`,
  create `shop_test` from the same schema by hand, restore the archive
  with `-db=shop_test`, and check that `shop` has the same counts and
  hash as before and `shop_test` matches the source. Then restore a
  second time without `--append` and expect a non-zero exit and
  unchanged counts.
- **By hand:** the commands in the research note's Reproduction.

## Not covered

- Restoring a same-engine schema under a new name (feature, D7).
- Postgres was read, not run, for these faults. The unit tests cover
  the shared code in `cmd/dbdr`; the integration case gets a Postgres
  twin, `pg-restore-beside`.

## As implemented (2026-12-24)

- Decisions taken: `--database` is **honoured** for a native archive
  with no schema file, and a table that holds rows is **refused**
  unless `--append` is given.
- Code: `cmd/dbdr/restore.go` (`checkSchemaDatabase`, `retargetEntries`,
  `checkTablesEmpty`), `internal/dumper/restore.go` (`RowChecker`),
  `clickhouse/clickhouse.go` (`dropsViewsFirst`), `README.md`.
- **Differs from the design:** the refusal names the tables but not
  their row counts. An exact count means a full scan on Postgres, so the
  check asks only whether a row exists.
- **Not covered:** the check for existing rows applies to native
  archives only. A portable `.dbdata` restore still adds to a table that
  holds rows.
- Tests: `cmd/dbdr/restore_native_test.go`, `clickhouse/schema_test.go`,
  integration cases `ch-restore-beside` and `pg-restore-beside`.
