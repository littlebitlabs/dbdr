# 0025 — ClickHouse: rows doubled or lost around views (design)

Research: [0025 research](0025-views-on-restore-research.md).
Issue: [#50](https://github.com/littlebitlabs/dbdr/issues/50).
**Approved on 2026-12-29** by three independent reviews, with the recommended
option for each of the six decisions, and with the changes listed next.
Released in v0.24.1.

Two rules cover most of it:

1. **While dbdr loads an archive, no view writes to a table that the archive
   fills, or to anything outside the databases it fills.**
2. **What a dump leaves out, it says**, on the terminal and in `left_out`.

It can go in two commits, in this order: restore (a, b, d, e, f, i), reports
(c, g).

## Changes the reviews require

Where they differ from the text further down, these hold.

1. A view that was stopped before the restore is never started, not even to
   try out a grant: `CHECK GRANT` does that. A line says that it stays off.
2. `SYSTEM STOP VIEW` only asks: wait until the view is `Disabled`. The server
   forgets it at a restart: look again before `START`, and exit with an error
   if the view was running. After a killed run, name stopped views as well as
   detached ones, with the `SYSTEM START VIEW` line.
3. `EMPTY` also when dbdr applies a schema and rows follow it
   (`--schema --data`). The grant is checked in `CheckLoad`, so a dry run
   sees it.
4. A `Replicated` database: `STOP`/`START REPLICATED VIEW`. It is kept in
   Keeper, so `--resume` has to undo it. `DETACH` is refused there, so refuse
   before the load.
5. A target that is itself a materialized view is resolved to that one's
   target. `total_rows` of a `Buffer` includes its destination: subtract.
6. `system.detached_tables` leaves out what the login has no `SHOW TABLES`
   on: README. "Not checked" goes into the manifest too.
7. The portable guard asks over the native connection, since the HTTP port may
   be closed. From PostgreSQL to ClickHouse, say that the rows of views that
   write elsewhere have to be inserted by hand.
8. `--resume` and increments must not count a stopped view as a reader that
   prevents a table from being emptied, or a partition from being dropped.
9. Old archives made with `--rebuild-mv-data` have no mark: print what stays
   empty. An old archive's `Alias` entry: say what happens to it. A count of
   the things left out at the end of the dump.
10. (e) leaves the entry out only if this run's filters keep the target.
11. CI runs the new cases on 24.8 too. Small tables, no sleeps. Cases for a
    view the operator stopped, a kill, a closed HTTP port, and an increment
    with a refreshable view.

## h. Quoting

Moved to bug 0029 (`0029-name-quoting-design.md`), which goes first.

## a. Follow the rows through tables that keep none

`materializedViews` also reads `engine` and `engine_full`. `viewsToDetach`
resolves a view's target before it applies its rules:

| Target's engine | The rows go to |
|---|---|
| `Distributed(cluster, db, table)`, `Buffer(db, table, ...)`, `Alias` | that table; resolved again, with a stop for circles |
| `Null` | nowhere; its readers are followed as today |
| engines that keep rows on this server | the table itself |
| any other (`Kafka`, `URL`, `MySQL`, `S3`, ...), arguments that cannot be read, a table that is not there | outside |

A view is off if the resolved table is in the archive, or is in a database
that the archive does not fill, or is outside. The line says which:
`detached materialized view ga.v while ga.local is loaded from the archive
(it writes there through ga.dist)`.

A `Distributed` table can name a table that only other servers have. That is
"outside", so nothing is sent to them. Its rows are in the dump of that server.

**Decision 1. How to treat a target that is "outside".**

- (a) *Recommended:* off during the load, with a line. The rows went there
  when they were first written; to send them to a queue or another database
  again cannot be taken back. Cost: who relied on a restore to fill such a
  target has to insert by hand; the line and the README say so.
- (b) Leave the view on, print a warning. Cost: the warning comes when the
  rows are already out.
- (c) Refuse. Cost: a restore that would be right with the view off fails.

## b. Refreshable views: stop, do not detach

For a view with `REFRESH`, `SYSTEM STOP VIEW` takes the place of `DETACH`, and
`SYSTEM START VIEW` that of `ATTACH`. The view then does not run when it comes
back, so `APPEND` adds nothing and plain `REFRESH` replaces nothing until its
schedule says so. A refresh that falls due during the load runs after it.

- `--resume` records such views with how they were turned off (a new field in
  the state file; a file without it means "detached").
- Rows of a view with its own table go into the hidden table, as today. The
  refusal of `APPEND` goes away, and with it that half of (f).
- `SYSTEM VIEWS` joins the grants that the README names. It is asked for
  before the load: `START VIEW` on a view that is on changes nothing.
- A server restart during the load starts the view again. The README says it.

**Decision 2. A login without `SYSTEM VIEWS`.**

- (a) *Recommended:* refuse, exit 4, before anything is loaded, with the
  `GRANT` to run. Cost: a restore of a plain `REFRESH` view that works today
  with other grants needs one more.
- (b) Fall back to `DETACH` for plain `REFRESH`, with the note that its rows
  are replaced at once, and refuse only `APPEND`. No new failure. Cost: rows
  that only the archive has are lost, as today, and there are two paths.

**SQL files.** `EMPTY` before `DEFINER`, `SQL SECURITY` or `AS` stops the run
at creation; tried on 26.10 with `TO` and with an own table (100, not 200),
and on 24.8 (101 kept).

**Decision 3. Where to write `EMPTY`.**

- (a) *Recommended:* only in an SQL file that also has the rows of the view or
  of its target. A schema alone stays as the server gave it, and the view
  fills itself at creation.
- (b) In every file. Cost: after a restore of the schema alone, the view is
  empty until its next refresh, which may be far away.
- (c) Not at all, and a warning in the README. Cost: the fault stays.

**`--rebuild-mv-data` (b4).** A refreshable view does not rebuild anything on
insert, and `APPEND` history cannot be rebuilt at all. *Recommended, no option
seen that is better:* dump the rows of such views and of their targets also
with the flag, and print
`gr.t: data dumped (--rebuild-mv-data does not apply: gr.v refreshes on a schedule)`.
The restore treats them by rule 1.

## d. `--rebuild-mv-data` and another database

The exception for `viewsFire` goes: a view never writes to a database that the
archive does not fill. The flag keeps its meaning for targets in the view's own
database, the only ones it leaves out of a dump.

`gd2.t` then stays empty, because the view that should fill it writes to
`gd.t`. **Decision 4:**

- (a) *Recommended:* if `--database` gives the archive's database a new name,
  the archive was made with the flag, and a view in the new database reads a
  loaded table and writes to the old name, refuse with exit 4 before the load:
  `gd2.mv writes to gd.t. Create it again with TO gd2.t, or restore into gd`.
- (b) Load with the view off and print that `gd2.t` stays empty. Cost: exit 0
  with an empty table.

Without the flag the restore is right. Its line gets an addition, because the
view is back on afterwards: `rows inserted into gd2.src from now on go to
gd.t`. Printed only with `--database` and only for the old name, so that views
meant to write elsewhere cause no noise.

## e. Old archives with rows under the view's name

`CheckLoad` also looks at views whose target is in their own database:

- The archive holds the target too: the entry is left out, with the line
  `ge.v: the archive has its rows twice, also as ge.a_t; loaded once`. What is
  read from a view with `TO` is its target's rows, so nothing is lost.
- It does not: refused, exit 4, before anything changes, with the message
  that a view with a target in another database gets.

No format change; `--resume` and increments get the same list.

## f. What `--dry-run` sees

`findHidden` moves behind `CheckLoad`. Views that exist are checked in full.
Views that the schema file will create get their hidden table with them, so
only their grants matter. The missing hidden table is then reported by the dry
run, and by the restore before it applies the schema. `APPEND` is no longer
refused.

## i. Portable restores

`BeforeLoad` and `CheckLoad` run for the portable format too, with the tables
of the data file. Same lines, same grants, only if a view reads or fills one
of them. The state file of `--resume` already has the field. The other way, a
README warning, leaves rows doubled with exit 0.

## c. Detached views and tables

**Dump.** For each database, read `system.detached_tables`. Each entry gives a
line and a `left_out` item:
`gk.mv: detached, not in this dump (ATTACH TABLE gk.mv to include it)`.
Independent of that, a hidden table (`.inner_id.<uuid>`, `.inner.<name>`)
without an owner in `system.tables` gives one too, with its row count. That
needs no extra grant and no new server version, and covers the case that loses
rows.

**Restore.** The same list for the databases of the archive, before the load:
`gk.mv is detached and will stay so (ATTACH TABLE gk.mv). An interrupted
restore can be the cause`. dbdr does not attach it: it cannot know who took it
off, or why.

A server without `system.detached_tables`, or a login that may not read it:
one line that this was not checked, exit 0.

**Decision 5. What a detached object does to the exit status of a dump.**

- (a) *Recommended:* nothing; a line and `left_out`, as for other things left
  out. `dbdr verify` shows them.
- (b) Exit 4 unless `--exclude-table` names it. Safer for a backup nobody
  reads. Cost: a table detached on purpose stops every nightly dump after the
  upgrade.

## g. Engines

| Engine | Change |
|---|---|
| `WindowView` with its own table | line and `left_out`; the rows stay out |
| `Buffer` with `total_rows` > 0 | line and `left_out`: `N row(s) not yet in <table>; OPTIMIZE TABLE <buffer> writes them on` |
| `Set`; `TimeSeries` where `SELECT` is not supported (code 48) | schema only, line and `left_out`; the rest of the dump goes on |
| `Alias` | no data, as for `Distributed`. If its table is in a database that is not dumped: line and `left_out` |
| `File` without a file (code 107) | counts as empty, in the dump and in the check for existing rows |

An archive of v0.23.1 with an `Alias` entry: left out on restore if the
archive holds its table, by the rule of (e).

**Decision 6. Rows waiting in a `Buffer`.**

- (a) *Recommended:* report them. A dump changes nothing on the server.
- (b) Run `OPTIMIZE TABLE` first. Complete, but it writes to the source and
  needs a grant for that.

## Dropped as harmless

`Merge` as a target; `LiveView`; the order of plain views on escaped names
(fixed with bug 0029); engines that hold no rows.

## Tests

**Unit**

- `viewsToDetach`: every row of the tables in (a) and (d), chains, a circle,
  unreadable arguments, with and without the flag.
- `EMPTY`: put into each statement of `testdata/views/26.10.jsonl` that has
  `REFRESH`, and into no other; `readView` reads the result the same.
- `CheckLoad`: (d) refused, (e) left out and refused, (f) missing hidden table.
- Entities: each engine of (g) gives the line and the `left_out` item; a
  hidden table without an owner; state files with and without the new field.

**Integration**, on 26.10 and 24.8 where the server has the feature. Each
fails on `8cde15d`:

- `ch-view-through`: a1 to a4 and the chains; counts equal the source, the
  receiver of a4 gets nothing, a later insert reaches every target once.
- `ch-view-refresh`: b1 to b4, native and SQL, `--resume` after a kill, a
  login without `SYSTEM VIEWS`.
- `ch-view-renamed`: both rows of (d); `gd.t` never changes.
- `ch-detached`: kill -9, then a dump and a restore; a hidden table alone; a
  login that may not read `system.detached_tables`.
- `ch-engines`: one database with every engine of (g); dump, `left_out`,
  restore, counts.
- `portable-views`: (i).
- `ch-mv-target` gets the archive of (e), and a dry run for (f).

By hand: a cluster of two servers for a1, since the tests have a cluster of
one; and one restore with a `Kafka` target.

## Documents to change

- README, "Materialized view data": tables that pass rows on, refreshable
  views, the grant, targets outside, the renamed database, portable loads.
- README, `left_out` and the notes on exit 4.
- 0023 design, "Limits": point here, and correct the point on old archives
  whose target is in the same database ("treated as before"): they fail.
- `docs/bugs/README.md`: row 25.
- Release note: the counts to check with `dbdr verify` after earlier restores of (a), (b), (d).

## Limits that stay

- A server restart during a load turns the views on again.
- Two restores into the same database at the same time.
- Rows waiting to be sent by a `Distributed` table are not in a dump
  (`system.distribution_queue`); not reproduced. It could get a line like
  `Buffer`, with one more grant.
- An `APPEND` view on 26.10 adds its rows again at every server restart. That
  is the server's doing.

## As implemented

Code, all in `internal/dumper/clickhouse/`: `rowflow.go` (where rows end),
`refresh.go` (stop, wait, start, `EMPTY`), `leftout.go` (what a dump does not
hold), `ask.go` (questions over the native connection), and the rules in
`restore.go`. The guard of a portable load is in `cmd/dbdr/restore.go`.

Differences:

- `EMPTY` goes into every view with `REFRESH` in an SQL file that has rows,
  not only where that view's own rows are in the file: its first run would
  read tables that are not loaded yet.
- The rows of a stopped view with a table of its own are loaded under the
  view's name. The server takes them, and no hidden table is needed.
- Point 8 needed no code. Neither server lists a refreshable view as a reader
  of its source, stopped or not. `ch-view-refresh` restores an increment with
  such views.
- `CHECK GRANT` came after 24.8. On a server without it, a missing
  `SYSTEM VIEWS` is found when the first view is to be stopped, which is still
  before the first row, but after a dry run has passed.
- `REPLICATED` is used where the database is `Replicated` and the view is
  coordinated; for others there the plain statement works.
- With `--rebuild-mv-data`, a view that writes to another database no longer
  fires (d). `ch-mv-target` expected the opposite and was changed.
  In an SQL file made with the flag, such a view, and any other whose rows
  end where the dump leaves nothing out, is created after the rows.
- With `--resume`, a view that is found running after rows were loaded stops
  the run (exit 4): what it did cannot be told.
- What is detached or stopped at the destination is named by a restore, not by
  its dry run.
- `Set` and `TimeSeries` are asked, not assumed: 26.10 reads `TimeSeries` and
  the rows go through a dump and back; `Set` is read by neither server.
- In the count at the end of a dump, tables left out by a filter do not count.

Limits, beside those above:

- A view with `REFRESH` in a database that is not restored, which only reads
  a loaded table and writes to its own database, keeps its schedule. If it is
  due during the load, it sees part of the rows; its next run corrects that,
  unless it has `APPEND`.
- A `--resume` file of v0.23 whose run was killed with a refreshable view
  detached: the first run may refuse once the view is attached, the next one
  works.
- A view that is detached at the source has no schema in the dump either.

Tests: `rowflow_test.go`, `refresh_test.go`, `leftout_test.go`,
`restore_test.go`, `cmd/dbdr/restore_native_test.go`, and the integration
cases named above, on 26.10.40.7 and 24.8.14.39. On the code before this
change, each of the six new cases and `ch-mv-target` fails on 26.10.

Not tested: a cluster of two servers, or a `Replicated` database with two
replicas; a `Kafka` table with a broker (the case has one without, where an
insert would fail); a restart of the server during a load (the case starts the
view by hand instead, which looks the same to dbdr).
