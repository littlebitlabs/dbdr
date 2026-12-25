# 0010 — A retried native load stores the rows twice (research)

Reported by Commotion on 2026-12-24 (their item D2), from a run against
ClickHouse 26.10.4 with dbdr v0.10.1. Reproduced here on 2026-12-24 with dbdr built from `31d59a8`, against
ClickHouse 26.10.39.10 and PostgreSQL 18.7; see "Reproduction" below.

## Symptom

A TCP proxy forwards the whole `INSERT` to the server, then closes the
connection to dbdr as the server's reply starts, as a network fault
would:

```
$ dbdr restore -un=scratch --tls=disable --http-port=18123 --data=data.zip
loading d2.t... done in 1.487s            (exit status 0)
SELECT count(), uniqExact(id) FROM d2.t   ->  2000000   1000000
```

The table held 1,000,000 rows when it was dumped. Nothing in the output
mentions a retry.

## Root cause

`RestoreNative` sends one table as one HTTP `INSERT ... FORMAT Native`
and, on a retryable error, sends the whole entry again
(`clickhouse/native.go:359-374`). `isRetryableErr` counts every network
error and every EOF as retryable (`clickhouse/data.go:272-292`).

A network error says nothing about whether the server stored the rows.
When the connection drops after the server has finished the insert but
before dbdr has read the reply, the rows are already there, and the
second attempt adds them again. Nothing between attempts looks at the
table or empties it, and a plain `MergeTree` table does not by default
recognise a repeated insert.

The retry is also silent: the loop prints nothing, so a doubled table
and a clean load look the same (`cmd/dbdr/restore.go:182-188`).

## Affected

- Every `dbdr restore --data=<zip>` onto ClickHouse, for any table,
  whenever a connection fails late in a load. Slow links, proxies and
  load balancers with idle timeouts make this more likely for large
  tables, which take longest to acknowledge.
- **A connection cut in the middle of a load also doubles rows.**
  Commotion expected the server to abort the whole insert (from
  reading). It does not: the server keeps the blocks it had already
  stored. A 6,000,000-row load cut after 100 MB of 170 MB left
  2,129,920 rows in the table, and the retry added all 6,000,000 on
  top. A fix therefore cannot assume that a failed attempt left the
  table as it found it.
- **Postgres:** `RestoreNative` retries on every error, retryable or not
  (`postgres/native.go:351`). `COPY` is a single statement, and the
  retry reuses the same connection, so a lost reply most likely fails
  the retry instead of doubling rows. Not run. A permanent error (a
  constraint violation, say) is still retried six times, 31 seconds in
  all, before it is reported.

## Severity

**High.** Silent data corruption with exit status 0, in the tool's main
restore path. The restored table has the wrong row count and every
aggregate over it is wrong, and nothing tells the operator to look.

## Reproduction

`d2.big` holds 6,000,000 rows (170 MB as Native). A TCP proxy sits
between dbdr and the destination's HTTP port.

| Fault | dbdr exit status | `count()` | `uniqExact(id)` |
|---|---|---|---|
| Proxy drops the server's reply to the first `INSERT` | 0 | 12,000,000 | 6,000,000 |
| Proxy cuts the first `INSERT` after 100 MB, `--fetch-retries=0` | 1 | 2,129,920 | 2,129,920 |
| Same cut, default retries | 0 | 8,129,920 | 6,000,000 |

In both exit-0 runs the output was the normal `loading d2.big... done`
line with no mention of a retry. The Postgres points above were not
run.
