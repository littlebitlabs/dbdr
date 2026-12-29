# 0025 — ClickHouse: rows doubled or lost around views (research)

Issue: [#50](https://github.com/littlebitlabs/dbdr/issues/50) (items a and b;
the others were found while bugs 0022 and 0023 were fixed and have no issue
yet). Reproduced on 2026-12-29 with dbdr built from `8cde15d` (v0.23.1)
against ClickHouse 26.10.40.7 and 24.8.14.39, one container each. Line
numbers are of that commit; files without a path are in
`internal/dumper/clickhouse/`. "Both" means both servers.

## Summary

| Item | Confirmed | Exit | Severity |
|---|---|---|---|
| a. View to a `Distributed` or `Buffer` table: rows doubled, also in a database that is not restored | yes, both | 0 | **high** |
| b. Refreshable views: `APPEND` adds rows; plain `REFRESH` replaces the restored ones; SQL files too | yes; `APPEND` is not in 24.8 | 0 | **high** |
| d. `--rebuild-mv-data` with `--database=<new>`: rows go into the live old table | yes, both | 0 | **high** |
| c. Detached views and tables are missing from a dump, or stay off, unsaid | yes, both | 0 | **high** for the dump, medium for the restore |
| g. Engines whose rows are left out unsaid, fail the dump, or are dumped twice | partly | 0 or 1 | medium |
| e. Old archives with a target's rows under the view's name | yes, both; it fails, it does not double | 1 | medium |
| f. `--dry-run` passes what the restore refuses | yes | 0 | low |

Found on the way: a view that sends rows out of the server sends them again
(a4); a portable restore into tables with views doubles rows (i); a
refreshable view is not rebuilt with `--rebuild-mv-data` (b4).

## a. Views that write through another table

`viewsToDetach` (`restore.go:390`) compares the archive's tables with the
table named after `TO` (`:409`). It does not know that some tables only pass
rows on. 100 rows at the source, native restore, exit 0, both servers:

| View writes to | Table that ends up with the rows | Rows after restore |
|---|---|---|
| a1. `Distributed` over a table of the archive | `ga.local` | **200** |
| a2. `Distributed` over a table of another database, not in the archive | `fa.t` | **200** (100 were there) |
| a3. `Buffer` over a table of the archive | `ga.bt` | **200** |
| `Null`, and a second view from there to a table | `ga.nt` | 100, correct |
| `Null`, second view, `Distributed` | `ga.ch` | **200** |
| `Merge` | - | the server refuses the insert (code 48) |

- `Null` is right because the rows are followed through views (`:422`).
- `Merge` is harmless and dropped.
- a2 breaks the promise of bug 0023 that a load leaves other databases alone.

**a4.** The same gap sends rows out of the server again. View `gu.mv` writes
to a table with engine `URL`. Dumped without the view and that table, and
loaded with `--data` where both exist: the receiver had 100 rows from the
source and got 100 more. A `Kafka`, `MySQL` or `S3` target takes the same path in
the code; those were not run.

An SQL file with schema and data is not affected: each view comes after its
source's rows.

## b. Refreshable views

A refreshable view runs at once when it is created or attached and a refresh
is due. For a view just attached it always is: the server does not keep the
time of the last one. A plain `DETACH` and `ATTACH` by hand adds 100 rows to
the target of an `APPEND` view.

| View, 26.10 | Source | After native restore |
|---|---|---|
| b1. `REFRESH ... APPEND TO` | 100 | **200** |
| b1. `REFRESH ... APPEND INCREMENTAL TO` | 100 | **200** |
| b2. `REFRESH ... TO`, the target holds 50 rows more than the query gives | 150 | **100** |
| b2. `... APPEND TO ... EMPTY`, never run yet | 0 | **100** |
| b2. `... TO ... EMPTY`, never run yet | 0 | **100** |

- `findHidden` (`restore.go:582`) refuses `APPEND` and prints the note about
  replaced rows, but only for a view with its own table (`:585`).
- b2 loses rows only the archive has. The source server would replace them
  too, but at its next refresh, not at once.
- The server does not store `EMPTY`; it is not in `create_table_query`.

**b3. SQL files are affected as well.** The view is created after its
source's rows and runs at once. On 26.10 an `APPEND` view went from 100 rows
to 200, with `TO` and with its own table. On 24.8 the target of a plain
`REFRESH ... TO` lost the one row that only the dump had (101 to 100).

**b4. `--rebuild-mv-data`** says `filled on restore by materialized view v`
(`entity.go:148`). A refreshable view does not fire on inserts: it ran on the
empty source, and the target had 0 rows until the next refresh (a year away),
both servers. `SYSTEM REFRESH VIEW` filled it.

Two facts for the design, both servers unless noted:

- `SYSTEM STOP VIEW`, load, `SYSTEM START VIEW` left target and source
  exactly as loaded. It needs the grant `SYSTEM VIEWS` (code 497 without).
  On a view that is not refreshable it does nothing and gives no error. On
  26.10 it also worked for an `APPEND` view with its own table, with the rows
  inserted under the view's name: 100, not 200.
- A server restart starts a stopped view again; on 26.10 that added the rows.
  A restart adds them on any server, with or without dbdr.

## c. Detached objects

- **Restore.** After `kill -9` during a load without `--resume`, the view was
  in `system.detached_tables` and not in `system.tables`. The next restore
  loaded both tables, exit 0, and did not mention the view, which stayed off.
- **Dump.** A dump of that database had no trace of the view: not in the
  schema, not on the terminal, not in `left_out`. The same goes for any
  detached table.
- **Worse: rows.** A detached view with its own table leaves its hidden table
  behind. `isInternal` (`entity.go:109`) skips that, because "the MV's own
  data dump covers it". The 100 rows were in no dump, exit 0.

`system.detached_tables` has `database`, `table`, `uuid` and
`is_permanently` on both servers. Reading it needs its own grant (code 497).
An older server without that table was not tried.

## d. Restore into another database

An archive cannot create the renamed schema (`cmd/dbdr/restore.go:406`), so
the operator creates it. If `gd2.mv` still says `TO gd.t`:

| Archive | Printed | `gd.t` (live, 100) | `gd2.t` |
|---|---|---|---|
| default | that the view is off, it writes to `gd` | 100, correct | loaded |
| `--rebuild-mv-data` | nothing | **200** | **0** |

Cause: with that flag the check for another database is skipped
(`!load.viewsFire`, `restore.go:431`). The flag never needs it: a target in
another database is never left out by it (`mvTargetSet`, `entity.go:127`,
knows only targets in the view's own), so its rows are always in the dump of
that database.

Afterwards an insert into `gd2.src` writes to `gd.t`: 101. That is how the
view was written, but nothing points it out.

## e. Old archives with rows under the view's name

v0.21.1 dumped the view ``ge.`copy to s3.daily` `` (`TO ge.a_t`) as if it had
rows of its own. The archive then holds the rows of `a_t` twice. 100 rows:

| Restored with | Result |
|---|---|
| v0.21.1 | exit 0, `a_t` has **300** |
| `8cde15d` | **exit 1** at that entry (`UNKNOWN_TABLE`: the view is off); `src` and `a_t` are loaded and correct |
| `8cde15d --dry-run` | passes |
| `8cde15d --exclude-table=<view>` | exit 0, all correct |

So such an archive now fails part of the way, and the message does not say
what to do. `CheckLoad`
looks only at views whose target is in another database (`restore.go:407`).

## f. `--dry-run`

A view with its own table and `APPEND`: the dry run passed, before and after
the schema was applied; the restore ended with exit 4, after it had created
the schema. `findHidden` runs only in `detachViews`; `CheckLoad` (`:518`),
which the dry run uses, does not call it. The refusal for a missing hidden
table is in the same place; that one follows from the code and was not run.

## g. Engines

`hasData` (`entity.go:89`) leaves out 13 kinds of engines and says nothing.
`AddLeftOut` is called only for the table filter (`filter.go:116`) and for
targets in another database (`entity.go:216`).

| Engine | Result | Verdict |
|---|---|---|
| `WINDOW VIEW` with its own table (24.8; 26.10 no longer has it) | not in the archive, not reported | fault |
| `LIVE VIEW` (24.8; 26.10 no longer has it) | computed from its source | harmless |
| `Buffer` with a row not yet written on | the row is in no dump, not reported; `system.tables.total_rows` shows it | fault |
| `Set` | not readable by `SELECT`: **the whole dump fails**, exit 1 | fault |
| `TimeSeries`, 24.8 | the same | fault |
| `TimeSeries`, 26.10 | dumped and restored | harmless |
| `Alias` (26.10) | rows dumped under both names; restored, the table has **20 of 10**, exit 0 | fault |
| `File` with rows | dumped; the restore stops because the file is not there yet (code 107), exit 1 | fault |
| `File`, never written | the dump fails the same way | fault |
| `Distributed`, `Kafka`, `Merge`, `Dictionary`, `Null`, `GenerateRandom`, `View` | hold no rows of their own | harmless |
| `Log`, `TinyLog`, `StripeLog`, `Memory`, `Join`, `EmbeddedRocksDB` | dumped | harmless |

## h. Names with a backslash

Moved to bug 0029 (`0029-name-quoting-research.md`).

## i. A portable restore into tables with views

`BeforeLoad` is called only for native archives (`cmd/dbdr/restore.go:599`).
A portable `--data` load into a database with `mv TO gp.t`: `gp.t` had **200**
rows instead of 100, exit 0, both servers. The README warns of this for SQL
files and says nothing about the portable format. High where it happens; a
restore with `--schema` is not affected, since the portable schema has no
views.
