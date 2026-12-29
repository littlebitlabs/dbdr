# Chapter 8 — Testing and Debugging

`make test` takes less than a second and needs no database. That is a
real virtue, and it shapes how code in this project is written: logic
that can be pulled out of a function that talks to a server *is* pulled
out, into a pure function that can be tested on its own. This chapter
shows what that covers, what it doesn't cover, and how to find out what
went wrong when a dump misbehaves.

## What the tests cover

```
$ go test ./...
ok   github.com/littlebitlabs/dbdr/cmd/dbdr                  0.426s
?    github.com/littlebitlabs/dbdr/internal/compress          [no test files]
ok   github.com/littlebitlabs/dbdr/internal/config            0.377s
?    github.com/littlebitlabs/dbdr/internal/dumper            [no test files]
ok   github.com/littlebitlabs/dbdr/internal/dumper/clickhouse 0.351s
?    github.com/littlebitlabs/dbdr/internal/dumper/mysql      [no test files]
ok   github.com/littlebitlabs/dbdr/internal/dumper/postgres   0.345s
ok   github.com/littlebitlabs/dbdr/internal/portable          0.380s
ok   github.com/littlebitlabs/dbdr/internal/schema            0.379s
```

| Package | What's tested |
|---|---|
| `internal/config` | flag parsing, aliases, cross-flag rules, the order of password sources |
| `internal/schema` | type parsing and rendering for both engines; origin markers |
| `internal/portable` | encode/decode round trips, including values above `MaxInt64`; canonical conversion |
| `clickhouse` | the sort, dependency extraction, `shouldDumpData`, splitting key expressions, building chunk queries, value formatting, portable conversions |
| `postgres` | portable conversions |
| `cmd/dbdr` | output naming, finding restore files |

The tests are written in one style: a table of cases next to the code,
one row per input. When you fix a bug, the input that caused it becomes
a new row. This keeps the history of what went wrong inside the test
file, where the next person will see it.

## What the tests don't cover

Everything that needs a live server is tested only by hand. That
includes the introspection queries, the HTTP Native stream, splicing
binary `COPY` streams, retrying and reconnecting, `Finalize`, and every
complete round trip. The Postgres backend in particular is tested only
at its portable conversions.

The round trips in Chapter 1 are the kind of test that is missing, and
`shop-database.sql` was written to be their fixture. A harness could
look like this:

1. Put the tests behind a build tag (`//go:build integration`) so that
   `make test` stays fast.
2. Start throwaway servers. Use `testcontainers-go`, or read
   `DBDR_IT_CLICKHOUSE` and `DBDR_IT_POSTGRES` connection strings from
   the environment for CI machines that already have servers.
3. Load `shop`, dump it every way, restore each dump into a fresh
   database, and compare counts and a checksum on both sides. On
   ClickHouse, `sum(cityHash64(*))` works. On Postgres, use an
   aggregate `md5` over ordered rows.
4. Do all four directions for portable: CH→CH, CH→PG, PG→PG and PG→CH.
5. Add a `make it` target and a CI job.

The totals to expect for `shop` are 250,000 orders, 1,749,985 units,
250 days, 4 products and 500 customers. They are the same in both
engines, by construction.

A first version of that harness now exists as a shell script,
`scripts/integration.sh` (`make it`), and CI runs it on every push. It
uses Docker in place of `testcontainers-go`. It checks the totals above
on both sources, then runs seven round trips: `ch-sql`, `ch-native`,
`ch-portable-ch`, `ch-portable-pg`, `pg-native`, `pg-portable-pg` and
`pg-portable-ch`. Every case prints its totals as `name=value` lines, so
a failure names the total that differs:

```
FAIL ch-sql: totals differ (< source, > destination):
< daily_units.units=1749985
> daily_units.units=3499970
```

That one comes from writing every `CREATE` before any `INSERT` while
still dumping the target of a materialized view, so the view fires on
rows the file also carries: the mistake Chapter 1 warns about.

Twelve more cases cover one fixed bug each, with their own small
databases: `ch-null-key`, `pg-null-key`, `ch-native-memory`,
`ch-native-failed-read`, `ch-native-faults`, `ch-mv-history`,
`ch-restore-beside`, `pg-restore-beside`, `pg-partitions`,
`pg-generated`, `pg-fk-cycle` and `pg-row-security`. Fourteen cover a feature each:
`pg-password-file`, `pg-left-out`, `ch-writes-during-dump`,
`table-filter`, `pg-snapshot`, `manifest-verify`, `exit-codes`,
`dry-run`, `pg-objects`, `pg-load-order`, `load-limits`, `ch-encrypt`, `pg-encrypt`
and `pg-vector`. The two `encrypt` cases stop a running dump and look for
a marker value in every file it has on disk, then do the same after
killing it; the same look at a plain dump must find the marker, or the
check would prove nothing. `pg-objects`
compares the restored catalog with the source's, line by line
(`scripts/pg-catalog-listing.sql`). `dry-run` mounts a filesystem of a few MiB to
show a dump that would not fit; where it cannot (no `hdiutil`, no
passwordless `sudo`) it skips that one check, unless
`IT_REQUIRE_SMALL_DISK=1`, as CI sets. `pg-vector` needs pgvector in the Postgres image and is
skipped without it; CI runs the whole harness a second time on
`pgvector/pgvector:0.8.1-pg18` with `IT_REQUIRE_VECTOR=1`, which turns
the skip into a failure.

`scripts/ci-local.sh` runs all of CI on your machine before a push. The
harness runs in a Linux container there, as it does on GitHub: a check
that used macOS's `stat -f` once passed locally and failed after the
push.

Moving the harness into Go tests behind a build tag is still open.

## Testing the retry path

The retry loop is the hardest code to test, because the failures it
handles are timing accidents. Don't wait for an accident. Make one.
Write a TCP proxy that forwards bytes and drops the connection after
the Nth byte. (`scripts/faultproxy` is one: it cuts a load part-way,
drops a reply, or downgrades a request to HTTP/1.0, and two integration
cases are built on it.) Point `dbdr` at it, set `--fetch-batch-size` small so
there are many pieces, and check that the output is identical to a
dump taken without the proxy. Vary N, and the test covers every place a
connection can fail.

## Reading a dump

When something is wrong, start with the evidence the program already
leaves behind.

**The header.** Every SQL dump starts by saying what it is:

```sql
-- dbdr: ClickHouse dump of database "shop"
-- generated: 2026-11-27T08:45:41+05:30
-- entities: 5
-- mode: --rebuild-mv-data. Materialized view data is repopulated live via
-- triggers, not dumped ...
```

Before anything else, check the entity count, the modes, and any
`-- warning:` lines about cycles.

**The order.** `--only=schema` gives the order without the data in
the way. `grep -nE '^-- (Table|View|Materialized View|Sequence): ' file.sql`
lists one line per entity, in order.

**The types.** A `.dbschema` file is JSON. To see what `dbdr`
inferred, and where it gave up and used `string`, run:

```bash
jq '.Tables[].Columns[] | {Name, Type}' shop.dbschema
```

**The warnings.** Everything `dbdr` decides to leave out, such as an
unrecognized type, an untranslatable default, or a view with no
portable equivalent, is reported with a `warning:` line on standard
error. Keep standard error separate from the output and read it:

```bash
dbdr ... 2>dump.log
grep warning dump.log
```

**The files.** A native zip should have one entry per table that
stores data, and none of them should be empty:

```bash
unzip -l data.zip
```

A failed dump exits with status 1 and removes every file it created,
so an artifact that exists came from a dump that finished. One case
still deserves care. ClickHouse hides tables a user can't read from
`system.tables`, so a dump run as a user with too few privileges
*succeeds*, and leaves those tables out without a word. Check the
`-- entities:` count in a SQL dump, or the zip listing, against what
you expect, and dump as a user that can see everything.

## Debugging against a real server

The quickest loop is a local server and the example database. If you
can't use containers, the `clickhouse` binary can run a server from a
directory with a short XML config, and a Postgres `initdb` directory
works the same way. Use ports that don't clash with any server already
running. Every transcript in this book was made that way.

To see exactly what `dbdr` sends, turn on the server's query log
(`system.query_log` in ClickHouse, `log_statement = 'all'` in
Postgres) and read it after a run. The chunk queries in Chapter 5 were
written out from the code. The query log will show you the real thing.

## Exercises

**Exercise 8-1.** Build the integration harness described above, for
ClickHouse to ClickHouse only, with the `shop` fixture. Make it fail by
breaking `shouldDumpData` on purpose, and check that the failure
message says which total is wrong.

**Exercise 8-2.** Add the proxy test for the SQL path's retries. What
is the smallest N that still lets the connection handshake succeed?

**Exercise 8-3.** `internal/compress` has no tests. Write them,
including a gzip file closed after a failed write, and a zip opened
with `-o` already ending in `.zip`.

**Exercise 8-4.** A failed dump removes every file it created (see
`discardOnFailure` and `compress.Created`). Write an integration test
that proves it on a real server: give a user `SHOW TABLES` on a whole
database but `SELECT` on only one table, dump that database in every
format, and check for exit status 1 and an empty output directory.
