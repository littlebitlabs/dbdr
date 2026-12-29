# Chapter 2 — Least Privilege

`dbdr` does whatever its database user is allowed to do. If you dump as
a superuser, a mistake on the command line has a superuser's reach. So
create one user for dumping, which can read and nothing else, and a
second for restoring, which can create and write to its target only.
Both engines make this easy. This chapter gives the smallest grants
that work. Every one of them was tested against ClickHouse 26.6 and
Postgres 16.

## A user for dumping

**ClickHouse.** One grant is enough for every dump format and for
`list-databases`:

```sql
CREATE USER dumper IDENTIFIED BY '...';
GRANT SELECT ON shop.* TO dumper;
```

`system.tables` and `system.columns`, which `dbdr` reads to find out
what's in the database, are readable by every user by default, filtered
down to what the user may see. A native dump uses the same user over
HTTPS.

For incremental backups ([Chapter 4](04-big-tables.md)) add
`GRANT SELECT ON system.parts TO dumper`, on the full dump's login too.
It shows the parts of the tables the user may see, and no others. Without
it `dbdr` cannot tell what changed, dumps every table whole, and warns.

**Postgres.** Use the built-in role that reads everything. It is
available from Postgres 14 onwards:

```sql
CREATE ROLE dumper LOGIN PASSWORD '...';
GRANT pg_read_all_data TO dumper;
```

With it, `dumper` can produce every format. That includes the
sequence values a schema dump records with `setval`, and the
`pg_stats` histograms a native dump uses to split large tables. A
schema dump taken as `dumper` is identical, byte for byte apart from
the timestamp, to one taken as `postgres`.

If you grant tables one by one instead, grant the sequences too: `GRANT
SELECT ON ALL SEQUENCES IN SCHEMA public TO dumper`. The dump doesn't fail
without it. It names each sequence it could not read and writes it without
its value, so after a restore it starts from the beginning.

## The trap: a user who can't see everything

This is the most important thing in the chapter. **ClickHouse doesn't
show a user the tables that user can't read.** A dump run as a user
with too few grants doesn't fail. It succeeds and leaves those tables
out, with no warning at all:

```
$ dbdr -db=shop_dates -un=partial --only=data -fmt=portable -o=p.dbdata
  shop_dates.events32: 250000 row(s) -> p_events32.dbdata
  1 file(s) in 171ms                      # exit status 0
```

`shop_dates` has two tables. The user `partial` had `SELECT` on only
one of them, so as far as `dbdr` could tell, the other didn't exist.

Three habits protect you:

1. **Grant on the whole database** (`ON shop.*`), not table by table.
   Then a table added next month is dumped too.
2. **Check the count.** Each SQL dump's header says
   `-- entities: N`, and a native zip has one entry per table that
   stores data. Compare these with what you expect. The checks in
   [Chapter 6](06-proving-a-restore.md) catch the rest.
3. **When a user *can* see a table but not read it, the dump fails,
   loudly:**

   ```
   dbdr: database "shop_dates": clickhouse: count rows for orders: code: 497,
   message: partial: Not enough privileges. ...
   ```

   That is the safe way to fail. It exits with status 1 and leaves no
   files behind.

   The unsafe case is the table the login has no grant on at all:
   ClickHouse does not show it, so the dump is smaller and exits 0. Name
   the tables a backup must hold with `--require-table=orders,...` and
   that dump stops with status 4 instead. `--dry-run` reports the same
   before anything is written.

Postgres doesn't hide tables like this. A role that can't read a table
still sees it in the catalog, and its dump fails with
`permission denied`.

**Row-level security.** A role with `SELECT` on a table whose policies
apply to it would read only the rows they allow. dbdr refuses such a
table by name before it writes anything (status 4). Give the backup role
`BYPASSRLS`, which only a superuser can grant and which lets it read
every row of every table it has `SELECT` on:

```sql
ALTER ROLE dumper BYPASSRLS;
```

Or dump as the tables' owner, or leave the table out with
`--exclude-table`.

## A user for restoring

**ClickHouse.** For a portable restore into a new database, grant on
the target database only:

```sql
CREATE USER restorer IDENTIFIED BY '...';
GRANT CREATE DATABASE, CREATE TABLE, INSERT, SELECT ON shop_r.* TO restorer;
```

```
$ dbdr restore -un=restorer -db=shop_r -s=p.dbschema -d=p.dbdata
...
done in 407ms
```

A same-engine restore from `schema.sql` creates objects with the names
stored in the file, so the grants must be on *that* database. Add
`CREATE VIEW` if the schema has views or materialized views.

A native restore (`--data=<file>.zip`) needs these as well:

| Grant | Why |
|---|---|
| `SELECT` on the tables being loaded | restore refuses to load into a table that already holds rows, and has to look |
| `TRUNCATE` on the same tables | a load that ends in a network error is repeated only after the table has been emptied again ([Chapter 4](04-big-tables.md)) |
| `SELECT ON system.tables`, and `TABLE` rights to `DETACH`/`ATTACH` the database's materialized views (`SHOW`, `DROP VIEW` and `CREATE TABLE` in ClickHouse's grant model, the last also for a view) | a view is detached while the table it writes to is loaded from the archive, and attached again afterwards |
| the same rights in any other database that has a view which reads a loaded table, or that a view of this one writes on to | such a view is detached too, so that no loaded row reaches a database that is not in the archive |
| all of these on the whole database (`ON shop.*`), if a materialized view has no `TO` table | the view's rows are loaded into its hidden table, `.inner_id.<uuid>`, whose name is new after each restore; a grant on the view does not cover it |
| `SYSTEM VIEWS` on the same databases and `SELECT ON system.view_refreshes`, if a materialized view has `REFRESH` | such a view is stopped during the load and started again; without the grants nothing is loaded |
| `SELECT ON system.detached_tables` (optional, for a dump too) | names tables and views that are detached, and so in no dump; without it the output says that this was not checked |
| `ALTER DELETE` on the tables, only with `--increment` | the partitions an increment replaces are dropped before their new rows are loaded |

Without `TRUNCATE` a restore still works; it just cannot retry, and a
network error ends it. Without the right to detach or stop a view whose target
is in the archive, the restore stops before loading anything. If a grant
is missing, ClickHouse's error names the exact privilege:

```
dbdr: s.sql: statement 1/6: code: 497, message: restorer: Not enough privileges.
To execute this query, it's necessary to have the grant CREATE DATABASE ON shop
```

**Postgres.** A role that can create databases is enough. It owns what
it creates, so it needs nothing else:

```sql
CREATE ROLE restorer LOGIN CREATEDB PASSWORD '...';
```

```
$ dbdr restore -e=postgres -un=restorer -db=shop_from_ch -s=p.dbschema -d=p.dbdata
...
shop=# select pg_get_userbyid(datdba) from pg_database where datname = 'shop_from_ch';
 restorer
```

A Postgres schema file also sets owners and grants. Giving an object to
another role takes a superuser, or a login that is a member of that
role. A restorer that is neither uses `--no-owner --no-privileges` and
owns what it creates. Some extensions can only be created by a
superuser. If one did that beforehand, the login needs `SELECT` and `INSERT`
on the extension's tables that the dump has rows of. What it may not do to the
extension's sequences and privileges is a warning, and the restore goes on.

Rows loaded into a table that already has triggers need the login to own
that table, so that the triggers can be switched off for the load; see
`--fire-triggers` for the alternative.

Restoring *into an existing database* owned by someone else needs the
usual `CREATE` on its schemas and `INSERT` on its tables. Avoid it if
you can. Restoring into a fresh database and then renaming it is easier
to reason about, and easier to undo.

## A credential for the bucket

A dump that goes to `s3://` needs a second credential. Give the backup
host one that can add objects and do nothing else:

```json
{"Version": "2012-10-17", "Statement": [{
  "Effect": "Allow",
  "Action": ["s3:PutObject", "s3:AbortMultipartUpload"],
  "Resource": "arn:aws:s3:::backups/shop/*"}]}
```

Whoever takes over that host can then read no backup. They can still
write over one, so turn on the bucket's versioning, or Object Lock, and
add a lifecycle rule that aborts incomplete multipart uploads. The
machine that restores gets `s3:GetObject` and `s3:ListBucket`. Prefer a
role that the machine assumes to a key in a file: its credentials expire
by themselves.

## Never use the same user for both

A dumping user that can also write is one typo away from a restore into
the wrong place. Keep the two apart, store their passwords separately,
and give the dumping user's password to the backup job only.

## Exercises

**Exercise 2-1.** Create the `dumper` user on one of your ClickHouse
servers and dump as it. Then revoke its `SELECT` on one table, dump
again, and find the difference without reading the data.

**Exercise 2-2.** On Postgres 13 or older, `pg_read_all_data` doesn't
exist. Work out the grants a dumping role needs there: tables,
sequences, and future tables through `ALTER DEFAULT PRIVILEGES`.

**Exercise 2-3.** Write the restore grants for a ClickHouse schema that
includes a dictionary. Which privilege does `CREATE DICTIONARY` need?
