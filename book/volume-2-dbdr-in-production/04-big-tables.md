# Chapter 4 — Big Tables

Small databases need no tuning. On big ones, three settings matter:
`--fetch-batch-size`, `--fetch-retries` and `--split-insert-size`. A
fourth thing, the table's sort key, isn't a setting at all, but it
decides how well the other three work.

## How a big table is read

`dbdr` never reads a large table in a single query. A query held open
for hours is exactly what a busy server stalls, and one stall would
cost the whole table. Instead:

| Format | How a table is cut | Cut on |
|---|---|---|
| `sql` (ClickHouse) | pages of `--fetch-batch-size` rows, each continuing after the last row of the one before | the whole sort key |
| `native` | about `rows / --fetch-batch-size` ranges, at most 256, worked out before reading | the first sort-key column |
| `portable` | the same ranges, for tables over `--fetch-batch-size` rows | the first sort-key column |
| Postgres `native` / `portable` | the same ranges | the first primary-key column, using `pg_stats` where it can |

A table with no sort key (`ORDER BY tuple()`, or a Log engine) is read
in one query. So is one whose first key column has a type ClickHouse's
`quantiles()` can't handle, such as `String` or `Date32`:

```
  shop_dates.events32: computing 1 range boundaries on d... unsupported key type, falling back to a single unchunked fetch
```

That is always correct, but it gives up the protection. If a very large
table shows this line, it is worth knowing why. See "Choosing a sort
key" below.

After the ranges, one more query fetches the rows whose key compares
with no boundary at all: a NULL key, or on ClickHouse a NaN. It usually
returns nothing. Before v0.11 those rows were silently left out.

### Memory and temporary disk (native format)

`dbdr` writes each range to a temporary file beside the archive,
`.<archive name>.range.tmp`, and copies it into the archive once the
range is complete. A failed attempt is thrown away with the file, and
`dbdr`'s own memory stays at a few megabytes whatever the table's size.

The file is readable by its owner only and is removed when the dump
ends, however it ends. It holds one range, uncompressed. For a table
read in one query that is the whole table, so plan the output
directory's free space as *archive + largest unsplittable table*.

If the output is in a bucket (`s3://`), the spool file is in `TMPDIR`
instead, and holds at most half of the free space there and never more
than 1 GiB. A range that outgrows it is uploaded as it arrives and cannot
be retried. So a dump needs neither the disk for its output nor the disk
for its largest table, and a host with a few hundred megabytes free can
dump a database of terabytes.

### A read the server fails part-way (ClickHouse)

ClickHouse sends `200 OK` before a query has finished. If the query then
fails (a memory limit, a row limit, a killed query), the status cannot
change any more; the server writes a marked error at the end of the
body. `dbdr` looks for that mark on every range and fails the dump at
once with the server's message. It does not retry: the query would fail
again.

A server too old to write the mark is handled differently. `dbdr`
notices that the response carries no `X-ClickHouse-Exception-Tag`
header, prints one line, and from then on sends `wait_end_of_query=1`.
The server then finishes each query before it answers and a failure
arrives as an error status. The cost is one range buffered on the
*server's* disk.

## Dumping while the database is written to

ClickHouse has no snapshot that spans queries, so each of the queries
above sees the table as it is when that query runs, and tables are read
one after another. For a table that only receives inserts, every row
that was there before the dump started is in the dump exactly once: the
ranges do not overlap and together cover every key. A row inserted
during the dump is in it only if its range had not been read yet.

Rows that are removed or rewritten during the dump (a mutation, a
lightweight delete, a TTL, a merge in a `ReplacingMergeTree` or
`SummingMergeTree`) can be in one range and gone from another. And a
rollup is read at a different moment from its source table, so the two
can disagree in the dump when they agreed in the database.

Postgres is different. dbdr reads a Postgres database inside one
`REPEATABLE READ` transaction, so a dump is of one moment whatever is
written meanwhile, provided schema and data come from one run: give the
data run `--schema-output=<file>` and it writes the schema from the same
snapshot. A lost connection ends such a dump, since the snapshot dies
with it.

For an exact copy of a ClickHouse database, stop the writes for the
length of the dump, or dump a replica that has stopped fetching; stop merges and TTL as well if
tables collapse or expire rows. There is no flag that does this for
you. The README's "A dump taken while the database is written to" has
the statements.

## --fetch-batch-size

The default is 100,000 rows. Each piece or range is held **in memory in
full** before it is written, which is what makes a retry clean. So the
batch size controls two things:

- **Memory.** Roughly the batch size times your average row size, for
  each table being dumped. A table with wide rows (large JSON or text
  columns) at 100,000 rows can need hundreds of megabytes.
- **What a failure costs.** A failed piece is fetched again. Smaller
  pieces mean less repeated work, but more queries.

Reasonable starting points:

| Situation | Try |
|---|---|
| Narrow rows, a healthy network | the default, 100000 |
| Wide rows, or a small machine running `dbdr` | 10000 to 20000 |
| A flaky link, where failures are expected | smaller, plus more retries |

For native and portable dumps the batch size also decides the number of
ranges, `rows / batch`, capped at 256. On a table of a billion rows,
the cap is what applies, and each range is about four million rows.

## --fetch-retries

The default is 5. Each retry waits longer, 1 s, 2 s, 4 s and so on up
to 30 s, and reconnects first. Only network errors are retried:
timeouts, resets, refused or closed connections, and unexpected EOF.
A permission error, a bad query, or any other error the server itself
reports fails at once, because it would only fail the same way again.
Each retry prints a line.

On restore the same flag governs a native load, with one more rule: a
table is loaded again only if it was empty before the load. `dbdr` ends
the session of the failed attempt (PostgreSQL) or waits for it to stop
(ClickHouse), empties the table, says so, and sends it again. If the table already held rows (`--append`), or
an attached materialized view reads from it, there is no retry and the
restore exits non-zero. `--fetch-retries=0` turns retries off, which
is useful when you would rather see the first failure than wait.

## --split-insert-size

This applies to SQL dumps only. It sets how many rows go into each
`INSERT`. Leave it unset and every row is its own statement. That's
fine for reading, but terrible to replay into ClickHouse. Use thousands
or tens of thousands.

## Sharing the server

A backup of a busy server should not take all of it. Three flags, on
`dbdr`, `dbdr restore` and `dbdr verify`, cap what a run may use:

| Flag | What it caps |
|---|---|
| `--max-threads=1` | threads per query; on Postgres, parallel workers |
| `--max-memory=500MiB` | memory per query (ClickHouse only). A query that needs more fails, and the dump with it, so leave room |
| `--max-rate=20MB` | bytes per second to and from the server, all connections together |

Work out the rate from the time you have: 200 GB of table data in an
eight-hour night needs at least 7 MB a second. Leave a margin, and
remember that a Postgres dump holds its snapshot, and so holds back
vacuum, until it ends.

A ClickHouse login with `readonly = 1` cannot use these flags; give it
`readonly = 2`, or put `max_threads` and `max_memory_usage` in its
settings profile, where they hold whatever the command line says.

## Going on after an interruption

`--resume=<file>` makes a dump or a restore of many tables survive a lost
connection or a reboot ([Chapter 5](05-when-a-dump-fails.md)). Its unit is
the table: one that was under way is read, or loaded, from its start. It
helps a database of many tables, and not one that is a single huge table.

## Dumping only what changed

`--base=<manifest of the last dump>` writes only what changed since then:
on ClickHouse the partitions, on Postgres the tables. A nightly dump of a
table partitioned by month then holds this month and not the last five
years.

```sh
dbdr ... --only=data -fmt=native -o=mon.zip --schema-output=mon.sql --base=full.zip.manifest.json
dbdr restore ... -s=mon.sql -d=full.zip --increment=mon.zip
```

It pays when the changes are in few pieces. A ClickHouse table without
partitions is one piece. A Postgres table is always one piece, and there the server still reads every
table to see whether it changed: the dump gets smaller, the load on the
server does not.

A restore needs every dump of the chain, so a long chain is a risk and a
slow restore. A full dump every week with increments on the days between
is a sound start. Delete a chain only as a whole, and rehearse a restore of
the whole chain, not of the full dump alone.

## Choosing a sort key

You rarely choose a sort key for `dbdr`'s sake. But when a table falls
back to a single query, it helps to know why:

- **Date first.** Sort keys such as `(event_date, id)` split well and
  are the most common ClickHouse design. (Versions before the fix for
  issue #1 failed on them. Make sure yours has it.)
- **Numbers first.** These split well. A column with only a few
  distinct values, such as a status with four values, gives only a few
  distinct ranges, so splitting is coarse but still correct.
- **`String` or `Date32` first.** These fall back to one query, as
  above.

## Restore speed

On restore, a native ClickHouse archive is posted to the server as it
is, a Postgres native archive is streamed through `COPY`, and portable
data is loaded in batches of 100,000 rows into ClickHouse or streamed
through `COPY` into Postgres. The server's own write speed is usually
the limit, not `dbdr`. A few things that help:

- Restore into a fresh database with nothing else writing to it.
- On ClickHouse, check that the destination has enough free disk for
  the merges a large insert triggers.
- On Postgres, a database restored with `COPY` is worth an `ANALYZE`
  before it takes traffic. `dbdr` doesn't run one.

## Exercises

**Exercise 4-1.** Dump your largest table with `--fetch-batch-size`
set to 10,000, then 100,000, then 1,000,000. Record the time taken and
the peak memory (`/usr/bin/time -l` on macOS, `-v` on Linux).

**Exercise 4-2.** Find every table in one of your ClickHouse databases
whose first sort-key column has a type `quantiles()` can't handle.
(Hint: `system.tables.sorting_key` and `system.columns.type`.)

**Exercise 4-3.** Run a native dump while restarting the ClickHouse
server partway through. With the default retries, does the dump
survive? With `--fetch-retries=0`?
