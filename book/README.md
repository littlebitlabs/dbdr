# Hacking dbdr

**`dbdr` dumps a database and restores it, into the same engine or a
different one.** It is a single static Go binary that connects to
ClickHouse or Postgres, works out what has to be created in what order,
and writes the schema and data to files you can move anywhere and load
back with one command.

```bash
# Connections use TLS and verify the server's certificate by default;
# add --tls-ca for an internal CA, or --tls=disable for a local test server.

# ClickHouse: structure as SQL, data in the engine's own binary format
dbdr -db=shop -un=default --only=schema -o=schema.sql
dbdr -db=shop -un=default --only=data -fmt=native -o=data.zip
dbdr restore -un=default -hn=target -s=schema.sql -d=data.zip

# ClickHouse to Postgres: dump once, pick the destination at restore time
dbdr -db=shop -un=default --only=schema -fmt=portable -o=shop.dbschema
dbdr -db=shop -un=default --only=data   -fmt=portable -o=shop.dbdata
dbdr restore -e=postgres -un=postgres -s=shop.dbschema -d=shop.dbdata
```

## Why dbdr

- **Dependency-ordered.** Tables come before the views that read them,
  and sequences before the columns that use them. Materialized views
  come after their source and target tables. The order is
  deterministic, so two dumps of the same database can be compared
  with `diff`.
- **Correct with materialized views.** By default, ClickHouse
  materialized views are rebuilt by their own triggers on restore
  rather than copied, so no row is counted twice. Postgres
  materialized views are refreshed after the data has loaded.
- **Three formats.**

  | Format | What it is | Restorable into |
  |---|---|---|
  | `sql` | plain `CREATE` and `INSERT` text | the same engine |
  | `native` | the engine's own binary bulk format (ClickHouse `Native`, Postgres binary `COPY`), copied without decoding | the same engine, fastest |
  | `portable` | an engine-neutral JSON schema and a compact binary row format | any supported engine |

- **Safe on big tables.** Large tables are read in bounded pieces, by
  precomputed key ranges. Network errors are retried
  with backoff, and no row is lost or written twice.
- **Lossless across engines.** Types that have no exact counterpart,
  such as a ClickHouse `UInt64` stored as a Postgres `numeric(20,0)`,
  carry a small marker in the column comment, so a dump in the other
  direction recovers the original type.
- **Secure by default.** Every connection uses TLS with the server's
  certificate verified, and plain text has to be asked for by name. Dump
  files are created owner-only. It never takes a password on the
  command line, and it emits no `DROP` statements unless you ask for
  them. If a dump fails, it doesn't leave behind files that look
  complete.

| Engine | Schema | SQL data | Native | Portable |
|---|---|---|---|---|
| ClickHouse | yes | yes | yes | yes |
| Postgres | yes | not yet | yes | yes |
| MySQL | registered stub only; see [Chapter 9](volume-1-inside-dbdr/09-adding-a-backend.md) | | | |

## The name

`dbdr` is short for **d**ata**b**ase **d**ump and **r**estore. Those two
verbs are the whole program: everything in the source tree exists to
serve one or the other. The tool's first name was `dbdump`, from when it
only dumped. Once it could restore as well, the command was renamed to
say both, and in time the repository followed: it is now
[`littlebitlabs/dbdr`](https://github.com/littlebitlabs/dbdr), and the
old `harishiyer89/dbdump` address redirects there.

## Install

```bash
go install github.com/littlebitlabs/dbdr/cmd/dbdr@latest
```

or build from a checkout with `make build`, which puts the binary in
`dist/`. `make build-all` cross-compiles for macOS, Linux and Windows on
amd64 and arm64. How to *use* the tool, flag by flag, is covered in the
top-level [README](../README.md).

---

## About this book

`dbdr` is not large. The whole of it is about six thousand lines of Go,
not counting tests, and one person can read it in an afternoon. But it
is not trivial either. To put things back you have to know what order to
create them in. You have to know which rows are real and which ones a
trigger will regenerate. You have to read a billion-row table without
the server giving up on you halfway, and you have to describe a column's
type in a way two different engines will both understand.

This book is for people who want to change `dbdr`. It is written in the
spirit of Kernighan and Ritchie's *The C Programming Language*: get
something working in the first chapter, then go back and explain each
piece properly, with real examples and real output. Every transcript in
these pages was produced by running the commands shown against the
example database in
[`shop-database.sql`](volume-1-inside-dbdr/shop-database.sql). If your
output differs, either something changed in the code or something is
wrong, and either one is worth knowing about.

The book assumes you can read Go. It does not assume you know
ClickHouse or Postgres well. Where an engine's behaviour matters, the
chapter says what it is and why it matters.

## Volume I — Inside dbdr

1. [A Tutorial Introduction](volume-1-inside-dbdr/01-a-tutorial-introduction.md)
2. [The Shape of the Program](volume-1-inside-dbdr/02-the-shape-of-the-program.md)
3. [The Dumper Interface](volume-1-inside-dbdr/03-the-dumper-interface.md)
4. [Entities and Dependency Order](volume-1-inside-dbdr/04-entities-and-dependency-order.md)
5. [Moving Rows](volume-1-inside-dbdr/05-moving-rows.md)
6. [The Portable Format](volume-1-inside-dbdr/06-the-portable-format.md)
7. [Restore](volume-1-inside-dbdr/07-restore.md)
8. [Testing and Debugging](volume-1-inside-dbdr/08-testing-and-debugging.md)
9. [Adding a Backend](volume-1-inside-dbdr/09-adding-a-backend.md)

- [Appendix A — Reference Manual](volume-1-inside-dbdr/appendix-a-reference-manual.md)
- [Appendix B — Package Reference](volume-1-inside-dbdr/appendix-b-package-reference.md)

## Volume II — dbdr in Production

For the people who run `dbdr` rather than change it: backups, restores,
moves between engines, and proving that a copy is right.

1. [Choosing a Format](volume-2-dbdr-in-production/01-choosing-a-format.md)
2. [Least Privilege](volume-2-dbdr-in-production/02-least-privilege.md)
3. [Protecting Dump Files](volume-2-dbdr-in-production/03-protecting-dump-files.md)
4. [Big Tables](volume-2-dbdr-in-production/04-big-tables.md)
5. [When a Dump Fails](volume-2-dbdr-in-production/05-when-a-dump-fails.md)
6. [Proving a Restore](volume-2-dbdr-in-production/06-proving-a-restore.md)
7. [Running Unattended](volume-2-dbdr-in-production/07-running-unattended.md), with [`dbdr-backup.sh`](volume-2-dbdr-in-production/dbdr-backup.sh)
8. [Moving Between Engines](volume-2-dbdr-in-production/08-moving-between-engines.md)

- [Appendix C — Runbooks](volume-2-dbdr-in-production/appendix-c-runbooks.md)

Each chapter ends with exercises. Some of them are a few minutes'
work. Others are real features the program doesn't have yet, and a good
answer to one of those would make a good pull request.

## License

This book and the `dbdr` source it describes are released under the BSD
3-Clause License. See [LICENSE](../LICENSE). Copyright (c) 2026, Littlebit
Labs.
