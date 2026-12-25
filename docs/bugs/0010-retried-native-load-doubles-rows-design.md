# 0010 — A retried native load stores the rows twice (design)

See the [research note](0010-retried-native-load-doubles-rows-research.md).

## What the fix has to cope with

After a failed attempt the table may hold none of the rows, some of
them, or all of them. All three were seen in the reproduction. A retry
is safe only if the table is first put back to the state it was in
before the attempt.

## Fix: empty the table before a retry, and only when that is safe

`RestoreNative` (ClickHouse) does this for each table:

1. **Before the first attempt**, ask the server `SELECT count()` for the
   table. Record whether it is empty.
2. **Send the `INSERT`.** On success, done.
3. **On a retryable error, if the table was empty at step 1:** run
   `TRUNCATE TABLE`, print
   `retrying <db>.<table> (attempt 2/6) after: <error>; table emptied`
   to standard error, wait as today, and send the `INSERT` again.
4. **On a retryable error, if the table was not empty at step 1:** do
   not retry. Fail with a message that says the table held rows before
   the load, so the failed attempt cannot be undone and the table may
   now hold part of the load.
5. **If a materialized view reads from the table** (its name appears in
   `system.tables.dependencies_table`), treat the table as in step 4
   even when it was empty. Truncating the table would not remove the
   rows the view already wrote to its target. After bug 0013's fix a
   view whose target is in the archive is detached during the load, so
   this only applies to a default dump, where the view is meant to
   fire.

The count and the truncate go over the same HTTP client as the insert,
so the whole sequence can be tested against a fake server.

`TRUNCATE` needs the `TRUNCATE` privilege on the destination. If it is
refused, dbdr reports that error and does not retry. Chapter 2 of
Volume II (least privilege) gets the new privilege.

**Postgres.** `RestoreNative` retries only errors that are network
errors, not every error. A retry follows the same rule: the table must
have been empty before the first attempt, and it is truncated before
the retry, on a fresh connection. Whether `ensureDB` reconnects after a
dropped connection has to be checked during implementation; if it does
not, the Postgres retry is removed and a network error fails the load.

## Considered and rejected

- **Load into a staging table and swap it in.** This is all-or-nothing
  for every case, including a destination that already has rows. It
  needs `CREATE TABLE ... AS`, which fails or needs rewriting for
  replicated engines, and a partition move that only the MergeTree
  family supports. Too much engine-specific code for this fix; worth
  revisiting if appending to non-empty tables becomes a supported use.
- **Insert deduplication tokens.** ClickHouse can drop a repeated
  insert block, but for a plain `MergeTree` this needs a table setting
  changed first and is specific to that engine family.
- **No retries at all.** Correct, but a restore of hundreds of tables
  would fail on one transient fault.

## Tests

- **Unit** (`clickhouse/native_test.go`, fake HTTP server):
  - reply dropped after the body is read: requests seen are count,
    insert, truncate, insert; the call succeeds.
  - same fault with a non-zero count: one insert, no truncate, an error
    that names the table.
  - same fault with a dependent view reported: one insert, no truncate.
  - HTTP 500 on the insert: one insert, no retry.
  - truncate refused: the error is returned, no second insert.
- **Integration** (`scripts/integration.sh`, new case `ch-native-faults`):
  a small Go fault proxy, added under `scripts/faultproxy/`, in front of
  the destination. The reproduction's three faults, each ending with
  `count() = uniqExact(id) = 6,000,000` or a non-zero exit status.
- **By hand:** run the reproduction table from the research note again
  and compare the three rows.

## Not covered

A destination table that already has rows gets one attempt and no
retry. That is safe but less convenient than today; see bug 0015 for
whether loading into a non-empty table should be allowed at all.

## As implemented (2026-12-24)

- Code: `internal/dumper/clickhouse/restore.go` (`nativeLoader.load`),
  `internal/dumper/postgres/native.go` (`RestoreNative`).
- **Added to the design:** before the table is emptied, dbdr waits for
  the failed `INSERT` to stop on the server. Each `INSERT` carries a
  `query_id`, and `system.processes` is polled for it for up to 30 s.
  Without this, a truncate could run while the server was still writing
  rows from the failed attempt. If the check fails or times out, there
  is no retry. The backoff wait now comes before the truncate.
- **Postgres:** `ensureDB` did not reconnect after a dropped connection.
  It does now, so the Postgres retry was kept. A retry needs a lost
  connection and an error that is not one the server reported.
- The check for dependent views sees only attached views, because a
  detached view leaves `system.tables`. That is what is wanted: a view
  detached by bug 0013's fix does not fire, so the retry is safe.
- Tests: `clickhouse/restore_test.go` (against a fake server),
  `postgres/native_test.go`, integration case `ch-native-faults`.
- **Tested by hand on 2026-12-25** (PostgreSQL 18.7, a 1,500,000-row
  table, a TCP proxy between dbdr and the server): with the connection
  cut in the middle of the `COPY`, and with it cut as the server's
  `CommandComplete` came back (the rows were committed), dbdr
  reconnected, emptied the table and loaded it again. Count and checksum
  matched the source both times. Not part of `scripts/integration.sh`;
  the automated suite still covers only the rule that decides whether
  to retry.
