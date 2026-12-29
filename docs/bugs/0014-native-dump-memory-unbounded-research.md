# 0014 — A native dump holds a whole range, or a whole table, in memory (research)

Reported by a user on 2026-12-24 (their item D4), from runs against
ClickHouse 26.10.4 with dbdr v0.10.1 on a 2 CPU, 4 GiB VM. Reproduced here on 2026-12-24 with dbdr built from `31d59a8`, against
ClickHouse 26.10.39.10 and PostgreSQL 18.7; see "Reproduction" below.

## Symptom

A 305 MB table of 300,000 rows, dumped with `-fmt=native`. Peak memory
is the dbdr process's `VmHWM`.

| Leading key | Distinct values | `--fetch-batch-size` | dbdr peak memory | dbdr said |
|---|---|---|---|---|
| String | 20 | 100,000 | 1,065 MB | unsupported key type, single unchunked fetch |
| String | 300,000 | 100,000 | 1,063 MB | same |
| String | 20 | 10,000 | 1,065 MB | same |
| UInt8 | 20 | 10,000 | 71 MB | chunked |
| UInt64 | 300,000 | 100,000 | 472 MB | chunked, 3 ranges |
| UInt64 | 300,000 | 10,000 | 71 MB | chunked |

With a text key, memory is about 3.5 times the table's size and
`--fetch-batch-size` has no effect. In the reporter's store, 22 of the 37
tables dbdr tried to chunk are keyed by text, among them the largest.

## Root cause

**Each range is buffered whole.** `fetchRangeNative` reads the full
response into a `bytes.Buffer` and writes it to the archive only once
the request has succeeded (`clickhouse/native.go:319-326`). This is
deliberate: a failed attempt then leaves no partial bytes in the output
(`native.go:303-306`). The cost is memory equal to the range's
uncompressed size, and more while the buffer grows by reallocating.

**Three things make a range as large as the table:**

1. *Text keys.* Boundaries come from `quantiles()`, which rejects
   `String` and `LowCardinality(String)`. dbdr then fetches the table
   in one query (`native.go:158-165`). The comment there records why:
   the earlier per-boundary `OFFSET` sampling ran for tens of minutes on
   large tables.
2. *Few distinct values.* Equal boundaries are merged
   (`native.go:243-245`), and all rows sharing one leading value land in
   one range whatever the batch size. Reproduced with 2 distinct
   values; the reporter's `UInt8` key with 20 values did chunk at this
   size.
3. *The range cap.* A table is never split into more than 256 ranges
   (`native.go:29`), so past 256 batches each range grows with the
   table.

## Affected

- ClickHouse native dumps of any table over the batch size whose first
  sort-key expression is text, or has few distinct values, or which is
  larger than 256 batches.
- The ClickHouse portable path has the same text-key fallback
  (`clickhouse/xportable.go:390`). Whether it buffers the same way was
  not examined.
- Postgres native buffers each range the same way
  (`postgres/native.go:320`) and has the same 256-range cap. Its
  boundaries come from `pg_stats` or `percentile_disc`, which accept
  text, so the first cause does not apply.

## Severity

**Medium.** No data is lost or corrupted: the process is killed and the
dump fails. But dbdr's memory cannot be capped below about 3.5 times
the largest text-keyed table, the limit is not documented, and on a
host shared with the database an out-of-memory kill may take the
database instead of dbdr.

## Note for the design

Bug 0011's obvious fix (`wait_end_of_query=1`) makes the server buffer
each response, so the two should be designed together. Any way of
splitting text keys must not bring back the per-boundary scan that the
fallback replaced.

## Reproduction

Three tables of 300,000 rows and about 285 MiB uncompressed each. Peak
memory is the dbdr process's maximum resident set size on macOS
(`/usr/bin/time -l`), with the server in a 2 CPU, 4 GiB VM.

| Leading key | Distinct values | `--fetch-batch-size` | Ranges fetched | dbdr peak memory |
|---|---|---|---|---|
| `String` | 20 | 100,000 | 1 (fallback) | 1,044 MiB |
| `String` | 20 | 10,000 | 1 (fallback) | 1,044 MiB |
| `UInt64` | 300,000 | 100,000 | 3 | 468 MiB |
| `UInt64` | 300,000 | 10,000 | 30 | 81 MiB |
| `UInt8` | 2 | 100,000 | 3 | 917 MiB |
| `UInt8` | 2 | 10,000 | 3 | 916 MiB |

The last two rows show the second cause: with 2 distinct values the
batch size has no effect, and one range holds half the table.
