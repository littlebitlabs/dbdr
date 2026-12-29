# 0013 — Materialized-view target tables restore short by default, and doubled with `--dump-mv-data` (design)

See the [research note](0013-materialized-view-targets-lost-or-doubled-research.md).

There are two faults and they are fixed separately. Part 2 changes a
default and needs your decision.

## Fix, part 1: a view does not fire while its own target is being loaded

Rule, applied by `dbdr restore` before it loads a ClickHouse native
archive:

> A materialized view is detached for the duration of the load if the
> archive holds data for the table it writes to (or, for a view with no
> `TO` table, for the view itself).

- dbdr reads the views of the destination database from
  `system.tables`, applies the rule, and runs `DETACH TABLE` for each
  match. Then it loads the data, then runs `ATTACH TABLE` for each one.
- The re-attach runs whether the load succeeded or failed. Each detach
  and attach prints a line. If a re-attach fails, the exit status is
  non-zero and the message names every view still detached, with the
  command to attach it.
- The detach is not `PERMANENTLY`, so a server restart also brings the
  views back.

Why this rule: it is right for both kinds of archive without the
archive having to say which kind it is. A default dump holds no data
for the target, so the view stays attached and rebuilds it, as designed.
A `--dump-mv-data` dump holds the target's data, so the view is kept
quiet and the data is loaded once. It also works for a chain of views
and for a data-only restore into an existing schema.

Checked by hand on ClickHouse 26.10.39.10: with the view detached, the
research note's `--dump-mv-data` archive restored `hourly` with
`sum(v) = 6000` (exact), and one row inserted after re-attaching raised
it to 6001.

In the code this is a new optional interface next to `Dumper`,
implemented by the ClickHouse backend:

```go
// LoadGuard lets a backend prepare the destination for a native load
// and undo that afterwards. tables are the archive's entries.
type LoadGuard interface {
    BeforeLoad(ctx context.Context, cfg *config.Config, tables []TableRef) (after func(context.Context) error, err error)
}
```

The rule itself is a pure function from (views, archive entries) to the
list to detach.

## Fix, part 2: a default dump must not silently leave history out

Two options. Both print, for every table whose data is left out, a line
such as
`d1.hourly: data not dumped (filled by materialized view mv_hourly)`.

- **Option A (recommended): dump the data by default.** `--dump-mv-data`
  becomes the default. A new `--rebuild-mv-data` gives today's
  behaviour for those who want targets recomputed from their sources.
  A backup is then complete unless the operator asks otherwise. Cost: a
  behaviour change for existing users, larger archives, and a restore
  that no longer recomputes targets. It is a significant change, so it
  takes a minor version bump and a release note.
- **Option B: keep the default, add only the warning.** No behaviour
  change. The default dump still loses history that exists nowhere
  else; the operator is told, on standard error, at dump time.

Part 1 is needed for either option.

## Considered and rejected

- **Hold back `CREATE MATERIALIZED VIEW` statements until the data is
  loaded.** Needs dbdr to pick statements out of `schema.sql`, and does
  nothing for a data-only restore into a schema that already has its
  views.
- **Write the native archive in the SQL format's interleaved order.**
  The archive has no schema in it to interleave.

## Tests

- **Unit:**
  - the rule function: view with `TO` target in the archive; target not
    in the archive; view with no `TO` table; a chain of two views; a
    view in another database.
  - `cmd/dbdr` with a fake backend: `BeforeLoad` runs before the first
    table, `after` runs after the last, and also when a table fails.
  - `shouldDumpData` for the chosen default, and the "not dumped" line.
- **Integration** (new case `ch-mv-history`): a source with 1 day of
  rows, an hourly rollup fed by it and a daily rollup fed by the hourly
  one, each holding history the source no longer has. Dump and restore
  natively. All three tables must match the source on count and on a
  hash of `toString(tuple(*))`, and one row inserted afterwards must
  reach each rollup once. This is the reporter's own acceptance test.
- **By hand:** the three rows of the research note's reproduction
  table.

## Not covered

- A load interrupted by killing dbdr leaves the views detached until
  they are attached by hand or the server restarts. The line printed at
  detach time is the only record. A cleanup on SIGINT is included; a
  `kill -9` cannot be handled.
- `DETACH TABLE` needs a privilege on the view that a restore may not
  have had before. Volume II, Chapter 2 is updated.
- Rows that live writers insert into the source table while the views
  are detached do not reach the targets. Restoring into a database that
  is taking writes is outside what dbdr supports today; the book will
  say so.

## As implemented (2026-12-24)

- Decision taken: **Option A.** View-target data is dumped by default;
  `--rebuild-mv-data` gives the old behaviour.
- Code: `internal/dumper/restore.go` (`LoadGuard`),
  `clickhouse/restore.go` (`viewsToDetach`, `detachViews`),
  `clickhouse/entity.go` (`rebuiltByViews`), `config/config.go`,
  `cmd/dbdr/restore.go`.
- `--dump-mv-data` is still accepted. `--dump-mv-data=false` means
  `--rebuild-mv-data`; giving both as true is an error.
- An interrupt (Ctrl-C, SIGTERM) cancels the load, and the views are
  attached again on the way out under a context of their own.
- **A consequence to know:** with the new default, an SQL-format file
  made with `--only=data` holds the targets' rows. Replayed into a
  database whose views are attached, it doubles them. `dbdr restore`
  does not load SQL data files, so it cannot guard this; the README and
  the book say to detach the views first or to use `--rebuild-mv-data`.
- Tests: `clickhouse/restore_test.go`, `config/config_test.go`,
  `cmd/dbdr/restore_native_test.go`, integration case `ch-mv-history`.
- **Tested by hand on 2026-12-25** (ClickHouse 26.10): `SIGINT` sent
  during a 40,000,000-row native load while a view was detached. dbdr
  exited 1 within a second, attached the view again, did not retry, and
  said the table may hold part of the load. The automated suite covers
  the order of calls with a fake backend, not a signal.
