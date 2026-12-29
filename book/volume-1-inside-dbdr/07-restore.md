# Chapter 7 — Restore

Everything so far has been about writing artifacts. `cmd/dbdr/restore.go`
reads them back, and it is the only code in the program that does. It
doesn't depend on any engine: it works out what kind of file it has
been given and calls the matching `Dumper` method.

## Choosing a path

```
dbdr restore -e=<engine> [-s <schema>] [-d <data>] [-db <name>]
```

The file extensions decide everything:

```go
portableSchema := strings.HasSuffix(rargs.SchemaPath, ".dbschema")
portableData := strings.HasSuffix(rargs.DataPath, ".dbdata")
if rargs.SchemaPath != "" && rargs.DataPath != "" && portableSchema != portableData {
    return fmt.Errorf("--schema and --data must both be portable (.dbschema/.dbdata) or both same-engine (schema.sql/.zip), not a mix")
}
```

```mermaid
graph TD
    S{"--schema"} -->|"*.sql"| E["splitSQL, then Exec each; Postgres post-data after the rows"]
    S -->|"*.dbschema"| A["ApplyPortableSchema"]
    D{"--data"} -->|"*.zip"| N["RestoreNative for each entry"]
    D -->|"*.dbdata"| L["LoadPortableData for each file"]
    E --> F["Finalize (only if --data was given)"]
    A --> F
    N --> F
    L --> F
```
*Schema first, then data, then Finalize. Either half can be left out,
but not both, and the two kinds can't be mixed.*

Both flags are optional, which allows the common two-step workflow:
load the structure now and the data later, or load the data again into
a structure that is already there.

## Replaying SQL

`splitSQL` (`cmd/dbdr/sqlsplit.go`) cuts a schema file into statements at
each semicolon that ends one. It knows what a semicolon can sit inside
without ending a statement: a string (with `''`, and with backslashes in
ClickHouse and in `E'...'`), a quoted identifier, a dollar-quoted body,
a comment, and the body of a `BEGIN ATOMIC` function. It is not a SQL
parser; it reads what `dbdr` writes.

It also reads three kinds of comment line that a Postgres schema file
carries. `-- dbdr:section <name>` opens a section: `pre-data`,
`post-data`, `owners` or `grants`. `-- dbdr:role <section> <name>` names
a role that section's statements mention. `-- dbdr:optional` says that the
restore goes on, with a warning, if the server refuses the next
statement: it is about something the restore may not have made (an
object of an extension, the comment on the database), or that an older
server does not know. `sqlFile.plan` turns the
sections into two lists: the statements to run before the rows are
loaded, and the ones to run after. A foreign key or a trigger that does
not exist yet cannot refuse a loaded row or fire for it. The roles are
looked up on the server before the first statement runs
(`dumper.RoleChecker`), because one that is missing would otherwise stop
the restore after the rows are in.

Each statement goes to `Exec`. For Postgres, `Exec` also follows the
`CREATE DATABASE` lines, as described in
[Chapter 3](03-the-dumper-interface.md).

## Loading native data

`nativeEntriesFromZip` turns every `<database>/<table>.native` entry
into a target. For Postgres the table part is `schema.table`. Then
each one is loaded with an opener:

```go
for _, e := range entries {
    if err := d.RestoreNative(ctx, cfg, e.Database, e.Table, e.file.Open); err != nil {
        return err
    }
}
```

Three things happen before that loop.

- If `--database` was given, every entry is pointed at it
  (`retargetEntries`). An archive of more than one database is refused.
- Unless `--append` was given, the backend looks whether something else is
  writing to one of the tables, and then whether any holds rows
  (`dumper.RowChecker`). If so, nothing is loaded. A portable load does the
  same for the tables in its files.
- A backend that implements `dumper.LoadGuard` prepares the destination
  and returns the function that undoes it; restore defers that function,
  so it runs however the load ends. ClickHouse uses this to keep views from
  writing: those whose rows would reach a table in the archive, and those
  that would write loaded rows to a database that is not in it
  (`viewsToDetach`, a pure function of the server's views and the
  archive's entries). A portable load is guarded the same way.

Where a view's rows end is not always its target. `serverViews.follow`
(`rowflow.go`) goes on through `Distributed`, `Buffer` and `Alias` to the
table that keeps them, or says that they leave the server.

A view with `REFRESH` is stopped and not detached (`refresh.go`), because
`ATTACH` would run it at once. `SYSTEM STOP VIEW` only asks, so the loader
waits until `system.view_refreshes` says `Disabled`. It starts only what it
stopped, and looks first whether the view is still stopped: a server that
restarted has forgotten it, and then the restore must not end as a success.

These interfaces are optional, checked with a type assertion. A backend
that has no need of them implements none.

Postgres does its own preparation per table, inside `RestoreNative`
(`internal/dumper/postgres/load.go`). `copyFromQueryFor` names the
columns from the archive's `columns.json`, so a value goes to the column
of its name and not of its position. `withTriggersOff` switches the
table's user triggers off, loads, and switches them back on in one
transaction. PostgreSQL's DDL is transactional, so there is no moment at
which a crash would leave a trigger off.

`e.file` is a `*zip.File`, and its `Open` method is already an opener
of the right type.

ClickHouse posts the stream to `INSERT INTO ... FORMAT Native` over
HTTP. Postgres passes it to `CopyFrom`. If an attempt fails, the
backend calls `open` again and starts over from byte zero. This is why
the interface takes a function and not a reader.

Starting over is only safe if the table is first put back as it was.
An `INSERT` that ends in a network error may have stored none of its
rows, some, or all of them. So both backends note whether the table was
empty before the first attempt, repeat a load only after a network
error, and empty the table before they do. ClickHouse also gives each
`INSERT` a `query_id` and waits until `system.processes` no longer
lists it. A table that was not empty, or (ClickHouse) one an attached
materialized view reads from, gets one attempt.

## Loading portable data

A portable data dump may be several files: the base `.dbdata`, plus one
`<base>_<table>.dbdata` for every table that was too big to group. `<table>`
is a section's name, with the schema or without (Chapter 6).
`discoverPortableDataFiles` finds them:

1. If the base file exists, it comes first.
2. If a `.dbschema` was given, it looks for `<base>_<table>.dbdata` for
   each table the schema names, in both spellings. This is exact.
3. Otherwise it globs `<base>_*.dbdata`. This is a best guess.

Names say what is there, not what should be. A file lost on the way
would be one match fewer, and a file left from an earlier dump one more.
So `locatePortableData` compares the result with a list, before the
server is connected to:

1. The manifest beside the dump. A file it lists that holds a table to be
   loaded must be there, or the restore ends with exit status 6. A file
   it does not list is left alone, with a note.
2. Without a manifest, the schema. Each of its tables must have its own
   file or a section in the grouped one. The dump writes a section for an
   empty table too, so a table with neither has lost its data.
3. With neither, there is nothing to compare with, and a note says so.

The check, the dry run and the load all use this one result. It also says
which schema each section is of, and `checkNamesFor` uses that to refuse a
restore into ClickHouse in which two tables would become one.

Each file goes to `LoadPortableData`, which reads table headers and
rows from the stream and streams them into the destination's bulk
loader.

`-db` names the destination database. It is required when a `.dbdata`
file is restored on its own, because nothing else names the database.
When a `.dbschema` is given, the schema's `Name` is used unless `-db`
overrides it. That override is applied in both backends by
`portableSchemaDatabaseName`, a function that exists because the
override was once ignored. The target may not exist yet, so `restore`
connects *without* it. ClickHouse then uses `default` and Postgres uses
`postgres`, and `ApplyPortableSchema` creates the target before
anything is written to it.

## Finalize

```go
if rargs.DataPath != "" {
    if err := d.Finalize(ctx, connCfg); err != nil {
        return fmt.Errorf("finalize: %w", err)
    }
}
```

ClickHouse has nothing to do here. Postgres refreshes every
materialized view that `pg_matviews` still reports as unpopulated.
Here is the end of a Postgres native restore of `shop`:

```
loading shop.public.customers... done in 3ms
loading shop.public.products... done in 0s
loading shop.public.orders... done in 2.152s
done in 2.155s
refreshing materialized view shop."public"."daily_units"... done
```

The `if` matters. Run `Finalize` after a schema-only restore, and each
materialized view is refreshed against empty tables. It is then marked
as populated, so a later data-only restore skips it, and the view stays
empty for good. This was found by testing the two-step workflow, not
the one-step one. When you change `restore.go`, test both.

## Sequences after a restore

`COPY` doesn't advance sequences. If nothing were done, the first
ordinary `INSERT` after a restore would try `id = 1` and collide with a
restored row. The schema dump deals with this ahead of time by storing
each sequence's value at dump time:

```sql
SELECT setval('"public"."orders_id_seq"', 250000, true);
...
SELECT setval('"public"."customers_id_seq"', 500, true);
```

The first form handles `SERIAL` sequences, which are entities of their
own. The second handles the sequences behind `GENERATED AS IDENTITY`
columns, which Postgres creates implicitly with the table. After the
restore above:

```
shop=# insert into orders (customer_id, product_id, qty) values (1,1,2) returning id;
 250001
shop=# insert into customers (email) values ('new@example.com') returning id;
 501
```

## Safety defaults

Several defaults exist to protect the destination. Keep them unless you
have a very good reason:

- **No `DROP` unless asked.** Without `--add-drop-statement`, a
  `CREATE` that conflicts with an existing object fails loudly. A dump
  replayed against the wrong server stops at its first statement
  instead of replacing that server's tables.
- **`CREATE DATABASE IF NOT EXISTS`** (ClickHouse), or its `Exec`
  equivalent (Postgres), so a schema file contains everything it needs.
- **No load into a table that holds rows** unless `--append` is given.
  A load adds to a table; run twice, it doubles it. Nor into one that
  another session is writing to, such as a restore that was cut off.
- **Only its own rows are ever removed.** `--resume` empties one table: the
  one its state file says it had begun to load, and which was empty then.
- **A chain is checked before the server is touched.** With `--increment`,
  the archives must be a full dump and its increments in order, none
  missing. The partitions an increment replaces are dropped only from
  tables this restore has filled itself.
- **`--database` is honoured or refused.** It redirects a native archive
  and is checked against a same-engine schema file, which names its own
  database. It is never ignored.
- **No password in argv**, on restore as much as on dump.

## Exercises

**Exercise 7-1.** Read the cases in `sqlsplit_test.go`, then find a
statement PostgreSQL accepts that `splitSQL` cuts in the wrong place.
Write the failing test first.

**Exercise 7-2.** Add `--dry-run` to `restore`. It should print what
would be executed and loaded (statements, entries, files and row
counts) without connecting to a server for anything but the
connection check.

**Exercise 7-3.** `runRestore` connects with the `Database` field
cleared, then passes the real target to every later call. Find the
line, and list what would break, on each engine, if `Connect` were
given the target database instead. (Hint: the target may not exist
yet.)

**Exercise 7-4.** A data-only restore of a `.dbdata` file with no
paired schema falls back to globbing. Construct two dumps in the same
directory whose files the glob would mix up, then design a fix.
