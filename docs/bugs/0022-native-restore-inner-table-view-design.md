# 0022 — A native restore fails if a materialized view has a table of its own (design)

Research: [0022 research](0022-native-restore-inner-table-view-research.md).
Issue: [#47](https://github.com/littlebitlabs/dbdr/issues/47).
**Approved on 2026-12-29** with the recommended option of each of the
three decisions marked below, and implemented the same day; see "As
implemented" at the end.

## Fix: load the rows into the view's own table while the view is off

The view is detached as today. Its rows go straight into its hidden table,
which stays on the server.

- Before the views are detached, `BeforeLoad` asks `system.tables` for the
  hidden table of each view without `TO`: `.inner_id.<uuid of the view>`,
  or `.inner.<name>` where the view has no UUID. The UUID is the one at the
  destination. The one at the source is not in the archive and is not
  needed.
- If a view has no such table, the restore stops before it detaches or
  loads anything, and names the view.
- The backend keeps the pairs for the length of the load. Everything in it
  that addresses a table being loaded goes through them: the check for
  existing rows, the insert, the emptying before a retry, the counts that
  `--resume` makes. Messages, the result and the state file keep the view's
  name.
- **Attach before looking.** What a killed run left detached is attached
  again before the check for existing rows, not after it. Without this,
  `--resume` after a `kill -9` still fails for such a view.

Nothing changes in the dump or in the archive, so **existing dumps restore
with one command**. No format version is needed. Views with `TO`, the order
of the load, and `--rebuild-mv-data` are not touched.

`--include-table=src` still leaves the view empty, which is the rule of bug
0013: loading one table changes that table only. The view's rows can then
be loaded with `--include-table=mv`, which fails today.

### Tried out

The idea was built in a scratch copy, without the "attach before looking"
part, and run on ClickHouse 26.10.40.7 with the archives of the research
note:

| Case | Result |
|---|---|
| `Atomic`; `Ordinary` into both kinds; `POPULATE`; empty view; one view reading from another; table after the view; one increment | exit 0, view equal to the source |
| `--include-table=mv`; `--resume` without an interruption | exit 0, equal |
| `--append` onto a restored database | exit 0, twice the rows, as asked |
| A new row in `src` afterwards | reaches the view once |
| `--resume` after `kill -9` | still fails, as expected without that part |
| Refreshable views | see decision 2 |

## Decisions for the reviewer

**1. How to load the rows.**

- (a) *Recommended:* into the hidden table, as above. The view is off for
  the whole load, so nothing can fire, in whatever order the tables come.
  Cost: it relies on how ClickHouse names hidden tables, which the dump
  side already does (`isInternal`, and the parts of a view in an
  increment). And a login with grants on single tables needs `INSERT`,
  `SELECT` and `TRUNCATE` on the hidden table, whose name is new after each
  restore; in practice, grants on the database. A grant on the view alone
  was tried and is refused.
- (b) Load every ordinary table first, then attach each such view just
  before its own rows are loaded, and insert through the view. Uses
  documented SQL and the view's own grants. Cost: the order of the load
  becomes part of what makes it right, across chains of views, increments
  and `--resume`; and a refreshable view starts to refresh as soon as it is
  attached, while its rows are being loaded. Not tried out as a whole; an
  insert into an attached view was, and works.
- (c) Do not load such views, and say so. Small. Cost: loses rows that are
  in the archive and often nowhere else.
- (d) Create the views only after the rows. Rejected for bug 0013 for
  reasons that still hold: dbdr would have to take statements out of
  `schema.sql`, and a data-only restore has the views already.

**2. Refreshable views** (`REFRESH EVERY ...`) with a table of their own.
Such a view does not follow inserts. It runs its query on a schedule and,
as was seen, also soon after it is attached. With (a) of decision 1:

- a plain one was 1440 instead of 2880 right after the restore, because
  the refresh replaced the restored rows with what `src` still gives. The
  next refresh at the source would do the same;
- one with `APPEND` had 5760 instead of 2880: the refresh added its rows to
  the restored ones, and the restore exited 0.

The options:

- (a) *Recommended:* load the plain kind and print a line for each: `n1.mv
  refreshes itself: its rows are replaced at its next refresh`. Refuse an
  `APPEND` one before anything is loaded, with exit status 4, and say how
  to go on: `--exclude-table=mv`, then load its rows by hand. It fails today
  too, so nobody loses anything. Cost: one kind of view still needs a
  second step.
- (b) Stop the view's refreshes (`SYSTEM STOP VIEW`), load it, and leave it
  stopped, with a line that says how to start it. Restores the rows
  exactly. Cost: a restored database in which a view does not run until
  someone acts; and not tried out, in particular whether the stop outlasts
  the attach.
- (c) Treat all refreshable views as another bug, and load them as they
  come. Cost: an `APPEND` view that fails loudly today would be doubled
  without a word.

A refreshable view *with* `TO` has the first of these problems today. It is
in the research note and is not changed here.

**3. The view with `TTL ... TO DISK`, whose rows the dump leaves out** (end
of the research note).

- (a) *Recommended:* its own issue, research and design, and soon, because
  it loses data without a word. Until then the restore treats such a view
  as today.
- (b) Fix it here: the restore reads the same pattern
  (`newViewInfo`). One change. Cost: a restore bug and a dump bug in one
  document, and the dump side needs its own research, for example into what
  else the pattern matches.

## Tests

Written first, and failing before the fix.

Unit tests, with the fake server of `clickhouse/restore_test.go`:

- The hidden table of a view: with a UUID, without one, with a name that
  needs quoting, and not there (stops before the first `DETACH`).
- A load of a detached view: count, insert and the emptying before a retry
  all go to the hidden table, and the messages name the view.
- A view with `TO` is loaded as today.
- What an earlier run left detached is attached before the first count.
- `cmd/dbdr` with the fake backend: that order, with and without
  `--resume`.

Integration case `ch-mv-inner`:

- `src` and an hourly view without `TO` that holds history `src` no longer
  has, a second one that reads from the first, one created with
  `POPULATE`, one that is empty, and a table that comes after them. Full
  dump and restore: every table equal by count and checksum, and one new
  row reaches the view once.
- The same from a full dump and two increments, in one of which the view
  has not changed.
- `--include-table=src`, then `--include-table=mv`; `--append`;
  `--rebuild-mv-data`.
- `--resume` after a kill during the load of `src`, and during that of the
  view.
- An `Ordinary` database.
- A network error during the load of the view (`scripts/faultproxy`): it is
  emptied and loaded again, once.
- The refreshable views of decision 2.

By a person, in about five minutes:

1. Take a native dump of a database with such a view, with the last
   release. Restore it with that release and see it fail.
2. Restore the same dump with the fix into a new database. Compare with
   `dbdr verify <manifest> -un=...`.
3. Insert a row into the source table. Does the view count it once?
4. Is the output clear about which view was off, and that it is on again?

Not covered by a test: `Replicated` databases, which need a Keeper that the
harness does not start, and other server versions. If a server named its
hidden tables in another way, the restore would stop before loading
anything.

## Documentation

- README: "Materialized view data", the `--format=native` paragraph.
- `docs/design/0035-incremental.md`: the item under "Limits" goes.
- Book, Volume II, chapter 2: the grants for a view with a table of its
  own.
- Release note: native dumps of such databases, made by any version since
  v0.11.1, can now be restored; the dumps were complete.

## As implemented

`internal/dumper/clickhouse/restore.go`: `findHidden` looks the tables up
before the first `DETACH`, and `hiddenTables` is what every statement of
the load asks for a table's name. `LoadGuard` has a new method, `PutBack`,
which `cmd/dbdr/restore.go` calls before the check for existing rows.
Differences from the text above, and what was found on the way:

- **The refusals look at what the run loads**, not at what the archive
  holds. Otherwise `--exclude-table=mv`, which the refusal of an `APPEND`
  view tells to use, would be refused too. The view is still off during the
  load, by the rule of bug 0013.
- **A hidden table that is not shown** is also what a login with a grant on
  the view alone gets. The message says so. The exit status is 4.
- **Loading an `APPEND` view by hand** takes more than an insert: it has
  run when it was attached again. The refusal gives the steps, and they
  were run: `SYSTEM STOP VIEW`, `TRUNCATE TABLE`, the insert, `SYSTEM START
  VIEW`. The start does not make it run before its next time.
- **The views that read from the view** are looked up for the hidden table.
  On ClickHouse 26.10.40.7 a view that reads from another materialized view
  does not run for rows that reach that one, whether they come from its
  source or are inserted into it; so nothing is missed.

Limits:

- `--dry-run` does not say that an `APPEND` view will be refused, nor that
  a hidden table is not there.
- After a restore with `--resume` that failed, a refreshable view is on
  until the next run. If a refresh then leaves a view that was loaded with
  no rows, or with more than before, the next run refuses to go on, as for
  any finished table that something else has changed.

Tests: `clickhouse/innertable_test.go`, `cmd/dbdr/restore_native_test.go`
and integration case `ch-mv-inner`.
