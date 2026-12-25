# 0015 — A same-engine restore ignores `--database` and appends to existing rows (research)

Prompted by Commotion's item D7, reported on 2026-12-24 from reading
dbdr v0.10.1. The findings were read from the code at `31d59a8` and then reproduced
on 2026-12-24 against ClickHouse 26.10.39.10; see "Reproduction" below. One of Commotion's three claims does not match the
code and is corrected under "Not a bug in the code".

## Symptom

- `dbdr restore -db=commotion_test --data=backup.zip` loads into the
  database the dump was taken from, not into `commotion_test`. The flag
  is accepted and ignored.
- Loading into a table that already has rows adds to them. The restore
  reports success.

Together: an operator who tries a test restore beside live data, using
the flag the help text calls "Destination database name", doubles the
live tables.

## Root cause

**`--database` is not used for a native archive.** `restoreData` takes
the database for each table from the archive entry's path,
`<database>/<table>.native`, and passes that to `RestoreNative`
(`cmd/dbdr/restore.go:184`, `restore.go:303-311`). `rargs.Database` is
copied into the connection config (`restore.go:61`) and read only by the
portable path (`restore.go:113`). No error or warning is given when it
is set and has no effect.

A `schema.sql` has the same limit: the database name is written into
`CREATE DATABASE` and into every qualified object name, and
`restoreSchema` executes the statements as they are
(`restore.go:150-165`).

**Nothing checks that the destination is empty.** Neither `restoreData`
nor either backend's `RestoreNative` looks at the target table before
inserting. Volume II of the book tells the operator to drop the
destination first (`05-when-a-dump-fails.md:138`); the tool does not
enforce it.

## Not a bug in the code

Commotion wrote that a schema file drops the views it names "even
without `--add-drop-statement`". The code does not do that:

- ClickHouse writes the view-drop preamble only when
  `--add-drop-statement` is set, in a combined schema-and-data dump
  (`clickhouse/clickhouse.go:213-215`).
- Postgres writes it only when `--add-drop-statement` is set
  (`postgres/postgres.go:300-302`).

The claim matches the **README**, which says views are "always dropped
in an upfront preamble" regardless of the setting (`README.md:349-353`).
The README is wrong, and the book is right
(`volume-1-inside-dbdr/07-restore.md:175`).

Reading that condition turned up a smaller defect. On ClickHouse,
`--only=schema --add-drop-statement` writes no `DROP` for a view at
all: the preamble is skipped for a schema-only dump
(`clickhouse.go:213`), and `writeSchema` skips views because it expects
the preamble to have handled them (`clickhouse/schema.go:56-57`). A
restore onto a destination that has the view then stops at its `CREATE`.
That failure is loud. It matters because a native dump always pairs with
`--only=schema`.

## Affected

- `dbdr restore` with a `.zip` or `schema.sql`, on ClickHouse and
  Postgres, when `--database` is given or the destination has rows.
- The portable format honours `--database` (bug 0003) and is not
  affected by the first cause. Whether it appends to existing rows was
  not examined.

## Severity

**Medium.** No fault occurs in a restore onto an empty server under the
original name, which is the documented use. But a flag that is silently
ignored sends data to a different database than the one named, and the
result is doubled rows in what may be the live database.

Restoring under a different name and refusing a non-empty destination
are new behaviour, so they are feature work. The parts that are bugs on
their own are the ignored flag, the README text, and the missing view
`DROP`.

## Reproduction

`d1.src` held 3,120 rows on the destination after a restore.

```
$ dbdr restore -un=default ... -db=d1_test --data=d1mv.zip
loading d1.src... done in 77ms                         (exit status 0)
SELECT name FROM system.databases WHERE name LIKE 'd1%'   ->  d1
SELECT count() FROM d1.src                                ->  6240

$ dbdr -db=d1 --only=schema --add-drop-statement -o=d1d.sql
$ grep '^DROP' d1d.sql
DROP TABLE IF EXISTS `d1`.`hourly`;
DROP TABLE IF EXISTS `d1`.`src`;
$ dbdr restore ... --schema=d1d.sql
dbdr: d1d.sql: statement 6/6: code: 57, message: Table d1.mv_hourly already exists
```

No `d1_test` database was created, and the rows went into `d1` a second
time. The Postgres side was not run.
