# 0030 — An SQL dump of ClickHouse leaves out rows that share a sorting key (research)

Issue: [#51](https://github.com/littlebitlabs/dbdr/issues/51). Found on
2026-12-29 in the review of another design, and reproduced the same day with
v0.23.1 on ClickHouse 26.10.40.7. Line numbers are of `8cde15d`.

## Symptom

`dbdr --format=sql`, the default for ClickHouse, writes fewer rows than the
table has, and exits 0. Tables of 250,000 rows, default flags:

| Table | sql | native | portable |
|---|---|---|---|
| `ORDER BY d`, one `Date` | **100,000** | 250,000 | 250,000 |
| `ORDER BY d`, 30,000 rows a day | **210,000** | 250,000 | 250,000 |
| `ORDER BY n`, unique | 250,000 | 250,000 | 250,000 |

The manifest has the number of rows that were written, so `dbdr verify`
against the restored database finds nothing wrong either.

## Root cause

`buildChunkQuery` (`internal/dumper/clickhouse/data.go:270`) pages with

```sql
WHERE (key) > (last key of the page before) ORDER BY key LIMIT 100000
```

A sorting key does not have to be unique. If a page ends between two rows with
the same key, the next page starts after both. The rest of that key's rows are
in no page.

There is a second way: the last key goes through Go and back as a parameter,
and the driver binds a `DateTime64` in whole seconds. A review saw 1,900 of
2,500 rows for a `DateTime64(3)` key with a small batch.

`streamTableRowsChunked` (`xportable.go:359`) says in its comment that a cursor
drops rows that tie, and uses fixed ranges for that reason, as the native
format does. The SQL path was not changed at the time.

Not the same fault: the PostgreSQL paths page by a primary key or a unique
index.

## Affected

- Every version: the code is of 2026-07-12, before the first release.
- `--format=sql` with data, of a table with more rows than
  `--fetch-batch-size` (100,000) whose sorting key is not unique. That is
  common: `ORDER BY (tenant, day)`, `ORDER BY timestamp`.
- An existing dump cannot be repaired.

Severity: **critical**. Rows missing from a backup, in the default format,
with nothing that says so.

## Also found

The old loop read on until a page was empty, because a dropped connection can
end a result early without an error from the driver. The portable path has no
such check, so a table or range could come out short there. It was not
reproduced on a server.
