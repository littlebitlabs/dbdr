# Chapter 1 — Choosing a Format

Volume I was written for people who change `dbdr`. This volume is for
the people who run it: the ones who are paged when the nightly backup
fails, who move a production database to a new cluster, and who have to
prove to an auditor that the copy is the same as the original. It
assumes you have read Chapter 1 of Volume I, or at least run its
commands. Everything else it explains as it goes.

Every run starts with one decision: which format to use. It decides how
fast the dump is, where the result can be restored, and what gets left
behind.

## Three formats, three jobs

```mermaid
graph TD
    Q1{"Restoring into the<br/>same engine?"} -->|no| P["portable<br/>.dbschema + .dbdata"]
    Q1 -->|yes| Q2{"Need to read or<br/>edit the output?"}
    Q2 -->|yes| S["sql<br/>CREATE + INSERT text"]
    Q2 -->|no| N["sql schema<br/>+ native data .zip"]
```
*Native is for speed, SQL for something you can read, and portable for
crossing engines. Native and portable both keep schema and data in
separate files.*

| | `sql` | `native` | `portable` |
|---|---|---|---|
| Speed | slowest; every value is formatted as text | fastest; bytes are copied without decoding | close to native; values are decoded once into a compact form |
| Readable | yes | no | the schema is JSON, the rows are binary |
| Restore into | the same engine | the same engine | any supported engine |
| Data from Postgres | not yet | yes | yes |
| Files | one `.sql` per database | `schema.sql` plus one `.zip` per database | one `.dbschema`, plus a `.dbdata` and one file per large table |

The README reports the native format finishing a real production
ClickHouse dump in 2 minutes 41 seconds, against 26 minutes for the SQL
path. The gap grows with table size, because the SQL path's cost per
row is fixed and the native path's is close to zero.

## What each format leaves out

This is the half of the decision people forget. Each format leaves
something behind, and you should know what before the restore, not
after it.

| Object | `sql` (ClickHouse) | `sql` (Postgres) | `native` | `portable` |
|---|---|---|---|---|
| Tables and their rows | yes | schema only | rows only (pair with a schema dump) | yes |
| Views | yes | yes | n/a | **left out** |
| Materialized views | yes | `WITH NO DATA`, refreshed after load | n/a | **left out** |
| A materialized view's target table | schema and rows (rows rebuilt by trigger with `--rebuild-mv-data`) | n/a | rows (left out with `--rebuild-mv-data`) | schema and rows |
| Sequences and their values | n/a | yes, with `setval` | n/a | **left out** |
| Postgres extensions, collations, functions, triggers, enum/domain/range/composite types, row-level policies, grants, owners | n/a | yes (create the roles they name at the destination first) | n/a | **left out** |
| Rows in the tables of a Postgres extension | n/a | n/a | those the extension marks as yours; the dump names tables with others | all, in ordinary tables |
| Postgres rules, casts, operators and their classes, statistics, event triggers, publications, subscriptions, text search objects, foreign tables, default privileges, tablespaces, settings of the database, indexes on materialized views | n/a | **left out**; the dump lists the ones the source has, by name, on the terminal and in the file's header, and `--strict-schema` fails instead | n/a | **left out** |
| Constraints and indexes | as declared | as declared | n/a | sort key only, as a plain index |
| Column defaults | as declared | as declared | n/a | only `now()`, `true`, `false`, `0`, `1`; the rest are dropped with a warning |
| Postgres large objects | n/a | **left out**; the dump says how many there are | yes; each keeps its number | **left out**, and said |
| Comments | as declared | as declared | n/a | of columns |

The portable format moves *tables and their data*. If the destination
needs views, sequences or constraints, you recreate them there, by hand
or with migration scripts you already keep. [Chapter 8](08-moving-between-engines.md)
works through what that means.

## The usual pairings

**Backups of one engine.** Dump the schema as SQL and the data as
native, with zip compression:

```bash
dbdr -db=shop -un=dumper --only=schema -o=schema.sql
dbdr -db=shop -un=dumper --only=data -fmt=native --compress=zip -o=data.zip
```

On the example `shop` database, `--compress=zip` brought the native
archive from 5.3 MB down to 365 KB. Compression costs some CPU on the
machine running `dbdr`, not on the database server.

**A copy you can read or edit.** Use SQL, with batched inserts:

```bash
dbdr -db=shop -un=dumper --split-insert-size=10000 --compress=gzip -o=shop.sql
```

Always pass `--split-insert-size`. Without it every row is its own
`INSERT`, and on ClickHouse each `INSERT` becomes a separate part on
disk. In Volume I's test, single-row statements replayed more than a
thousand times slower than batches of 10,000. A dump that writes
100,000 rows or more of one table as single-row statements prints a
warning that names the table.

SQL is for small dumps and for dumps you will edit by hand. As a rule of
thumb, stay under about a million rows in a database; above that, use
native or portable. `dbdr restore` does not load SQL data at all: its
`--data` takes a native `.zip` or a portable `.dbdata`, and a SQL data
dump is replayed with `clickhouse client`.

**A move between engines.** Use portable, in two files:

```bash
dbdr -db=shop -un=dumper --only=schema -fmt=portable -o=shop.dbschema
dbdr -db=shop -un=dumper --only=data   -fmt=portable -o=shop.dbdata
```

**All databases on a server.** `-db=all` dumps every database that
`dbdr list-databases` shows, one file (or archive) per database. Check
the list first, because ClickHouse leaves out `system`,
`information_schema` and `default`, and Postgres leaves out
`template0` and `template1`. If you keep real tables in ClickHouse's
`default` database, name it explicitly.

## Exercises

**Exercise 1-1.** Dump `shop` in all three formats, compressed and not,
and make a table of file size against time taken. Where does
compression pay for itself, and where doesn't it?

**Exercise 1-2.** List everything in one of your own databases that
the portable format would leave out. For each item, write down how you
would recreate it at the destination.

**Exercise 1-3.** Find out what `-db=all` would dump on one of your
servers, without dumping anything.
