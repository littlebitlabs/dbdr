# 0023 — The table a materialized view writes to is misread: its rows are left out of the dump, or loaded twice (design)

Research: [0023 research](0023-view-target-misread-research.md).
Issue: [#48](https://github.com/littlebitlabs/dbdr/issues/48).
**Approved on 2026-12-29** by three independent reviews: option (a) for each
of the three decisions, with the changes listed next.

## Changes the reviews require

1. **A view that writes to another database is off during the load.** With
   decision 2 (a) alone, restoring `fo` and then `g` would go from a refusal
   to a silent doubling: `g.mv` is no longer in the archive, so nothing says
   that it "already holds rows", the view stays attached, and loading `g.src`
   adds to `fo.tgt`. So a restore also detaches a view that reads a table it
   loads and whose target is in a database the archive does not hold, prints
   a line for each, and attaches it again. Other views on the server are left
   alone. With `--rebuild-mv-data` the views fire, as that flag asks; the
   documentation says what that does to a target in another database.
2. **An existing archive that holds rows of such a view** is refused, exit
   status 4, before anything is changed. The message says how to go on: leave
   the view out with `--exclude-table`, and how to load its rows by hand if
   they are the only copy.
3. **The reader is strict.** `TO` counts only in its place among the clauses,
   `INNER` only with `UUID '...'` after it. A target without a database is in
   the view's own. A `TO` target together with `ENGINE`, an empty statement,
   and one with neither cannot be read.
4. **"Cannot be read" stops only what it concerns.** On a dump it is raised
   after the table filter and before anything is written, so
   `--exclude-table=<view>` gets the rest backed up; `--dry-run` reports it.
   On a restore it counts only for views of a database that is restored or
   that read a table that is loaded, and it stops before anything is detached
   or loaded. The message names the view, the likely cause (a grant is
   missing) and that flag.
5. **One reader.** It also returns the kind of refresh, and the patterns that
   bug 0022 added for that go. They miss an `APPEND` view if the statement
   has a `UUID` after the name.
6. **Decision 3 is version 4** (3 is that of bug 0021), for full dumps and
   increments: the highest version an archive needs. It is decided from the
   list of tables before the archive is created, also for a view that has not
   changed since the base. The manifest says the same version.
7. **A restore of an old dump says what is missing.** If a view with its own
   table has no entry in the archive, a line says that its rows are not in the
   dump and that it holds what its source gives.
8. **`left_out` does not promise another dump:** `g.mv: writes to fo.tgt; its
   rows are not in this dump, dump database fo as well`.
9. **Release note, in addition:** upgrade recovery hosts first; v0.12 and
   earlier do not look at the version; keep old dumps and source data until a
   new full dump has been checked.

## Fix: read the statement word by word, once, for dump and restore

One function takes a view's `CREATE` statement and returns one of three
answers: its own table, a `TO` target (database and name), or "cannot be
read". `introspect` and `newViewInfo` both use it; `mvToClauseRe` and
`mvHeader` go.

- It goes through the statement from the start and passes over strings and
  quoted names as units, with the server's escapes (``\` ``, `\\`). So a
  comment, a default or a column name can no longer be taken for a clause.
- It skips the view's name, and the names after `DEPENDS ON`.
- `TO <name>` before the first parenthesis is the target.
  `TO INNER UUID '...'` is not.
- Otherwise the view has its own table if `ENGINE` follows the column list.
- **Neither: the dump or the restore stops** and names the view. To guess is
  what caused this bug. All views of the research note have one or the
  other.

"Has a target elsewhere" becomes a fact of its own on the entity. Today an
empty `MVTarget` means both "own table" and "target in another database".

**Dump and restore have to change in the same release.** With only the dump
fixed, the restore of today leaves such a view attached and adds its rows to
those of the archive: 4320 instead of 2880, exit 0.

**It has to come with the fix of [bug 0022](0022-native-restore-inner-table-view-design.md),
or after it.** Once these views are read correctly, a native restore treats
them as any view without `TO`, and that fails today.

Existing dumps cannot be repaired. The next dump is complete, and so is the
next increment on an old base: the base has no entry for the view, so the
increment holds it whole.

### Tried out

The idea was built in a scratch copy, without the "cannot be read" answer:

| Case | Result |
|---|---|
| The views of the research note: 46 on 26.10, 39 on 24.8, 37 on 22.8 | all read correctly; on 26.10 compared with the server's `target_table` |
| The same 46 with `TO INNER UUID` in the statements | all correct |
| Native dump of the six views | all six in the archive; also on 24.8 and 22.8 (five views) |
| SQL dump and replay | every view 2880, as at the source |
| Targets `tgt`, ``x`y``, `x\z`, `x.d`, `x-h`, `x"q`, view names before them | schema applies, each 2880 |
| An increment on a base made by `4ef61b7` | holds the five missing views whole |
| Native restore of the six views | not run: needs bug 0022 |

## Decisions for the reviewer

**1. Where the target comes from.**

- (a) *Recommended:* the statement, read word by word, on every server
  version. One path, the same for dump and restore, and tested by unit tests
  without a server. Cost: about 60 lines that have to know the order of the
  clauses. If a later server changes that order, the answer is "cannot be
  read" and the dump stops, or in the worst case is wrong. The integration
  test compares it with `target_table`, so a new server version shows this.
- (b) `system.tables.target_database` and `target_table` where the server
  has them, (a) elsewhere. The server's own answer. Cost: they are in 26.6
  and not in 26.3, so (a) is needed anyway; two paths, of which the
  integration tests run only the first; and one more query, because a column
  that is not there is an error.
- (c) Look for the hidden table. No reading of statements to tell the two
  kinds apart. Cost: a login with grants on single tables does not see the
  hidden table, so rows would still be left out for it; and the name of a
  `TO` target must be read from the statement all the same.
- (d) Repair the pattern: refuse `DISK`, `VOLUME` and `INNER`, and look only
  before the first parenthesis. The smallest change. Cost: names of views,
  users and dependencies are still in that part, and escapes are still wrong.
  A view called `copy to disk` stays broken.

**2. A view whose target is in another database** (`g.mv TO fo.tgt`). Its
rows are now in the dump of `g`, under the view's name, and also in the dump
of `fo`. A restore of both is refused; a restore of `g` alone doubled
`fo.tgt`.

- (a) *Recommended:* do not dump them with `g`, and say so on the terminal,
  in `left_out` and thus in `dbdr verify`: `g.mv: writes to fo.tgt, whose
  rows are in a dump of database fo`. Each row is in one dump, as for a target
  in the same database. Cost: who dumps only `g` has those rows today, by
  accident, and will not have them any more. The release note must say it.
- (b) Leave it as it is, with its own issue. No change for anyone. Cost: the
  function knows the right answer and the caller ignores it; a restore that
  is refused, or doubles rows, stays.
- (c) Keep the rows in the dump, and detach the view on restore. Cost: a
  restore of `g` then writes into `fo`, and the two dumps still collide.

**3. What an older dbdr does with a new dump.** Restored with today's dbdr, a
new native archive doubles the rows of these views, with exit 0 (run). A plain
view without `TO` fails in it with the error of bug 0022.

- (a) *Recommended:* a higher format version for a native archive that holds
  the rows of a view with its own table. An older dbdr then refuses it and
  changes nothing. This is the rule of `formatver.go`: the version goes up
  when an older dbdr would read a file wrongly. Other archives keep their
  version. Cost: an older dbdr also refuses an archive with only a plain such
  view, which it could load in part with `--exclude-table`. The version is in
  the archive's comment, which must then be written after the list of tables
  is known. Increments need it too, and the number has to be agreed with other
  changes in work. Not tried out.
- (b) The same, only if the old pattern misreads one of the views. Refuses
  less. Cost: the faulty pattern stays in the code for good.
- (c) Only a line in the release note. Cost: a silent doubling for whoever
  does not read it, for example on a recovery host with an older dbdr.

## Tests

Written first, and failing before the fix.

Unit tests:

- The function, with the statements that the three server versions returned
  for the views of the research note, kept as test data: every row of its
  table, the names that are read correctly today, `TO INNER UUID`, and a
  statement that has neither clause.
- `introspect`'s result: `hasData`, the order of the schema, the lines of
  `--rebuild-mv-data`, and the table filter, for a view commented "rounded to
  hour" beside a table `hour`. The existing test of those lines sets
  `MVTarget` by hand and has to be changed.
- `viewsToDetach`: a target with a backtick; a view named `copy to disk`; the
  view beside the table `hour` stays attached if its rows are not in the
  archive.
- A target in another database: no rows, and the `left_out` line.
- Format version: with and without such a view, and for an increment.

Integration case `ch-mv-target`:

- The six views of the reproduction, with history the source no longer has.
  Native, SQL and portable dumps: every view is in each, and every restored
  one equals the source by count and checksum. One new row reaches each view
  once.
- Full dump and an increment, with a partition of the source changed.
- The misread targets of the research note: restored once, not twice, also
  with `--rebuild-mv-data`.
- A target in another database, both restored in either order.
- A login whose profile has `show_table_uuid_in_table_create_query_if_not_nil`,
  and one with grants on single tables.
- For every view on the server, the function's answer equals `target_table`.
  Skipped, with a line, if the server has no such column.

By a person, in about five minutes:

1. Create a view with a comment such as "rounded to hour". Dump it with the
   last release: the view is not in the manifest.
2. Dump it with the fix. It is there. Restore, and compare with `dbdr verify`.
3. Restore that archive with the last release. Is it refused, and does the
   message say what to do?
4. Dump a database with a view that writes to another one. Is the line clear
   about where the rows are?

Not covered by a test: `Replicated` databases, which need a Keeper that the
harness does not start, and older servers, which it does not run by default.
The statements kept from 24.8 and 22.8 stand in for them.

## Documentation

- README: "How dependency ordering works (ClickHouse)", for how a target is
  found; "Materialized view data", for a target in another database.
- Book, Volume I, chapter 4: the same.
- Release note, at the top: **dumps of ClickHouse databases made by any earlier
  version may lack rows of materialized views without `TO`.** With the query
  and the comparison of the research note, and the advice to take a new full
  dump.

### Text of the release note

> **ClickHouse: dumps made by any earlier version may lack rows.** If a
> materialized view has no `TO` table and the word "to" is somewhere in its
> statement (a comment, a column, `TTL ... TO DISK`), its rows were left out,
> with exit status 0. Take a new full dump. This lists the views without
> `TO`, for a login that sees all tables:
>
> ```sql
> SELECT database, name FROM system.tables
> WHERE engine = 'MaterializedView'
>   AND ((database, concat('.inner_id.', toString(uuid))) IN (SELECT database, name FROM system.tables)
>     OR (database, concat('.inner.', name)) IN (SELECT database, name FROM system.tables))
> ```
>
> Each must be in the manifest of the dump; one that is not there has no rows
> in it (a dump made with `--rebuild-mv-data` has none of them, on purpose):
>
> ```
> jq -r '.databases[].tables[].name' n.zip.manifest.json
> ```
>
> A restore now names each such view that is not in the archive.
>
> - Upgrade the hosts you restore on first. The new archives have format
>   version 4 if they hold such a view. v0.13.1 and later refuse them; v0.12
>   and earlier do not look at the version, and can load rows twice.
> - Keep old dumps, and the data in the source tables, until a new full dump
>   has been restored and checked with `dbdr verify`.
> - The rows of a view that writes to a table of another database are no
>   longer in the dump of the view's own database. Dump the other one as
>   well; the dump says which. An old archive that holds such rows is refused,
>   with the way to go on.
> - A restore needs `SHOW`, `DROP VIEW` and `CREATE TABLE` on every view that
>   a loaded row would reach and that writes to a database not in the
>   archive. If it cannot be told where a view writes to, dump and restore
>   stop (exit 4).
> - Do not restore two databases that such a view joins at the same time.

## As implemented

`internal/dumper/clickhouse/viewstatement.go` has the reader, `readView`. It
stops at a clause it does not know. After a `TO` target only `ENGINE` stops
it: nothing else there can change the answer. `viewsToDetach` has the rules of the restore, and
`CheckLoad`, a new method of `LoadGuard`, applies them before the schema file
is applied, to the views on the server and those in that file.

What differs from the text above, and what was found on the way:

- **Rows are followed through views that stay on.** If `g.a` writes to a
  table in `g` that is not in the archive, and a view on that table writes to
  `fo`, the second one is off as well. Change 1 names only views that read a
  loaded table.
- **The archive says that it was made with `--rebuild-mv-data`**
  (`rebuild_mv_data` in its comment). Restore cannot tell otherwise, and has
  to, for change 1. Archives of older versions do not have it: the view is
  detached, a line says so, and the other database does not get the rows.
- **A view that is not shown to the login** but is among a loaded table's
  readers counts as one that cannot be read. ClickHouse 26.10.40.7 lists its
  name with the table. A restore by a login with grants on one database only,
  which worked, now stops if another database has a view on a loaded table.
- **`--exclude-table=<view>` on a restore** turns a view that cannot be read
  off for the load. To ignore it would leave it on. The flag does not go with
  a same-engine `--schema`, so the message says to use `--data` alone.
- **On 26.10.40.7 a hidden statement was not seen.** A login with any grant on
  a view, `SHOW TABLES` or `INSERT` alone, is shown the statement; without
  one the view is not in the list at all. That a dump stops on an empty
  statement is checked by unit tests only.
- **No `left_out` line if the run dumps the other database too**, since the
  rows are then in it.
- **`--dry-run` of a restore** has a check `views` that reports these refusals.

Two reviews of the first version led to these changes:

- **Statements of newer servers are read**: a second bracket with column
  aliases (26.4), `REFRESH DEPENDS ON` without `EVERY` or `AFTER` (26.6), and
  `APPEND INCREMENTAL` (26.9). As 26.10.40.7 returned them, they are in
  `testdata/views` and in `ch-mv-target`.
- **The message tells two causes apart**: a statement that the server does not
  show needs a grant; one with an unknown clause is shown up to that clause,
  with the advice to use a newer dbdr.
- **A view in the schema file that cannot be read** is refused before the file
  is applied, also with `--dry-run`. `IF NOT EXISTS` is read, for a file that
  was written by hand.
- **Views that read a hidden table** (`FROM g.".inner_id.<uuid>"`) count as
  readers of the view that owns it. They fired, and doubled rows.
- **A view whose `DETACH` got no answer is attached again**, after the server
  has finished the statement. The same after an interrupt.
- **"Already exists" is not taken at its word.** ClickHouse gives that code
  also for a view that is off and still used by a query. dbdr asks whether the
  view is there, and else tries again for up to 30 seconds. `--resume` does
  the same for the views of a killed run.
- **A login that may not take a view off, or not put it back,** is refused with
  exit 4, every view is on, and the message has the grant. The second is found
  out before the first `DETACH`, by an `ATTACH` of a view that is there. An
  `ATTACH` needs `CREATE TABLE`, not `CREATE VIEW` as the documentation said.
- **An old archive that has the view without rows** is not refused. The entry
  is left out of the load.

Limits:

- A view that a dump's login is not shown at all is not in the dump, and
  nothing says so, as for any table.
- With several databases in one dump, a view in the second that cannot be
  read stops the run after the first was written.
- `kill -9` of a restore without `--resume` leaves views off, and nothing says
  so. A restart of the server brings them back. (Said since bug 0025.)
- Rows are still doubled if a view writes to a `Distributed` table over a
  table in the archive, and if a view with `REFRESH ... APPEND TO` writes to a
  table in the archive. (Fixed with bug 0025.)
- Restores of two databases that a view joins must not overlap.
- Rows of an old archive under the name of a view whose target is in the
  *same* database (the target was misread because of its name) were not
  looked at: such a restore fails. (Fixed with bug 0025.)

Tests: `clickhouse/viewstatement_test.go` with the statements in
`testdata/views`, `clickhouse/viewtarget_test.go`,
`cmd/dbdr/restore_native_test.go` and integration case `ch-mv-target`, which
fails on the commit before this one at its first comparison.
