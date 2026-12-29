# 0032 — PostgreSQL: objects that belong to an extension (research)

Found on 2026-12-29 while [0026](0026-silent-omissions-research.md) was fixed,
and reproduced the same day by a dbdr that has that fix,
against PostgreSQL 17.10. v0.23.1 does the same. Line numbers are of the commit
before this document. No issue is open yet. The fix is proposed in the
[0032 design](0032-extension-objects-design.md).

## Symptom

**A database with an extension that has a view or a table cannot be restored
from its schema file.** The dump exits 0, also with `--strict-schema`. The
restore stops:

```
statement 6/9 (CREATE VIEW "public"."pg_stat_statements" AS): ERROR:
relation "pg_stat_statements" already exists (SQLSTATE 42P07)
```

The file has `CREATE EXTENSION`, which makes the view, and then `CREATE VIEW`
for the same view. `pg_stat_statements` is in many production databases.
Others with views or tables are PostGIS, pg_cron, pg_partman, `pg_buffercache`
and TimescaleDB.

It is found only when the restore is tried. The rows are in the archive.

Way out until it is fixed, tried: `--exclude-table='pg_stat_statements*'` when
the schema is dumped. It does not work if an object of your own needs the
extension's table: dbdr then refuses, because that object depends on something
that is left out.

## Cause

`introspectRelations` (`internal/dumper/postgres/introspect.go`) takes every
table, view and materialized view outside the system schemas. It does not look
at `pg_depend` for a row with `deptype = 'e'`, which marks a member of an
extension. All other objects that dbdr writes are asked for with
`notExtensionMember` (`objects.go:27`). The comment at `objects.go:18` says
that a member "is never written by itself", and this is not so for these three.

## How it was tried

`pg_stat_statements`, and an extension `tinyext` of a few lines that has one
member of each kind. Two of its tables and two sequences are registered with
`pg_extension_config_dump`: `tiny.config` with the condition
`WHERE NOT builtin`, `tiny.allcfg` without one. `tiny.plain` is not registered.
Each table has rows of the extension's own and rows added by a user.

`pg_dump` 17.10 is the comparison. It writes `CREATE EXTENSION`, the rows of
the registered tables for which the condition holds, the values of the
registered sequences, and changed privileges. It writes nothing else of a
member and does not say so.

## Kind by kind

| Kind | Schema file | Data, native | Data, portable | Result |
|---|---|---|---|---|
| Table | written | all rows, also those of the extension | the same | **schema not restorable** |
| View, materialized view | written | - | "has no portable equivalent" | **schema not restorable** |
| Trigger, policy, index of such a table | written | - | - | would fail too, after the table |
| Sequence, also of a `serial` column | not written | - | - | right, but **the value of a registered one is lost** without a word |
| Function, aggregate, type, domain, collation, schema | not written | - | - | right |
| Foreign table, rule, statistics object, index on a materialized view | **reported as left out** | - | - | wrong: `CREATE EXTENSION` makes them. `--strict-schema` then fails for good |
| Operator, cast, language, text search object, wrapper, server and the rest | not reported | - | - | right |

If the schema is not in question, as when the database was prepared by hand
with `CREATE EXTENSION`:

- **Native.** The archive holds every row, also those that the extension puts
  there itself. The restore refuses: `2 destination table(s) already hold rows:
  tiny.tiny.config, tiny.tiny.plain`. With `--append` it would add the
  extension's own rows a second time: an error if the table has a key, and
  doubled rows if not.
- **Portable** into PostgreSQL without the extension: all six tables arrive,
  with all rows. With the extension there: `relation "allcfg" already exists`,
  exit 1, before any row.

## What is lost without a word

| Lost | `pg_dump` |
|---|---|
| The value of a sequence that the extension registers. After the restore it starts at 1, and the next `INSERT` into its table breaks the key | writes it |
| Privileges on an extension's schema (`GRANT USAGE ON SCHEMA`), on one of its columns, and on its foreign-data wrapper | writes them |
| An index, constraint, column, policy, comment, option or statistics target that a user added to an extension's table | loses them too |
| A trigger that a user added to such a table | loses it too |

Privileges on the extension's tables, views, sequences, functions and types are
reported since 0026, and not written.

The catalogs do not say who added an index, a policy or a trigger: none of
them is recorded as a member, not even those that the extension's own script
makes (tried). One case is certain: a trigger whose function is not a member is
the user's.

`pg_dump` has a fault of its own here. The rows of a registered table are read
with those of the tables that inherit from it, which then come twice. dbdr
reads with `ONLY` and does not have it.

## Severity

High. The dump is reported as good and is not restorable, for one of the most
common extensions. Nothing in the archive is wrong or missing, apart from the
sequence values and the privileges above.

## Two more, found on the way

**`--add-drop-statement` and materialized views.** `writeDropPreamble`
(`internal/dumper/postgres/schema.go:46`) writes `DROP VIEW IF EXISTS` for both
kinds of view. If the materialized view is there, the restore stops: `"mv" is
not a view (SQLSTATE 42809)`. So the option fails in the very case that it is
for. With `DROP MATERIALIZED VIEW` the same file was applied twice without an
error.

**Columns inherited through `INHERITS`.** A child table is created whole and
then attached with `ALTER TABLE .. INHERIT`. Its columns and constraints become
its own (`attislocal`). After the restore, `ALTER TABLE par DROP COLUMN b` on
the parent leaves `b` in the child; at the source it goes. No row is affected.
`CREATE TABLE .. INHERITS` would keep it, but puts the parent's columns first.
If a column was added to the parent later, the order in the child changes:

| | Columns of the child |
|---|---|
| Source | `a, b, c, d` |
| Restored with dbdr | `a, b, c, d` |
| Restored with `pg_dump` | `a, b, d, c` |

The checksum in the manifest is taken over the text of the whole row, so
`dbdr verify` would then report a difference (tried: the hashes differ). This is
in "Known limitations" of the README.
