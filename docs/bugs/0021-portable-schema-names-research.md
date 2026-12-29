# 0021 — A portable PostgreSQL dump leaves out the schema of a table's name (research)

Issue: [#46](https://github.com/littlebitlabs/dbdr/issues/46). Found on 2026-12-29 while
[bug 0020](0020-portable-restore-missing-file-research.md) was
researched, and reproduced the same day with dbdr built from `d11c7cb`
against PostgreSQL 17.10 and ClickHouse 26.10.40.7. Line numbers below
are of that commit.

## Symptom

A portable dump of a PostgreSQL database names each table by its own name
only. `audit.t` and `public.t` are both `t`. So:

- **Rows are lost in the dump.** Two large tables with the same name in
  different schemas are written to the same file. The second overwrites
  the first. The dump exits 0, and `dbdr verify` of the files says
  `verified`.
- **Rows are loaded into the wrong table.** If one of the two is in
  `public`, a restore into PostgreSQL loads both into `public.t`, leaves
  the other table empty, and exits 0.
- **A table outside `public` cannot be restored into PostgreSQL**, even
  if its name is unique. The restore creates it, then fails with
  `relation "public.log" does not exist`, exit 1.

## Root cause

The dump writes a name that is not unique, and the restore guesses the
missing part.

- The file: `files.Large(tables[l.index].Name)`
  (`internal/dumper/postgres/xportable.go:214`). `RowFiles.Large` opens
  `<base>_<table>.dbdata` (`internal/compress/rows.go:131`) and truncates
  what is there. It does not notice that the same dump wrote it a moment
  ago.
- The section: `pw.WriteTable(e.Name, cols)` (`xportable.go:235`). The
  schema is in the `.dbschema` and the manifest, but in no `.dbdata` file.
- The restore: `strings.Cut(name, ".")` (`xportable.go:488`) expects
  `schema.table`, which no dbdr has ever written, and falls back to
  `public` (`:490`).
- `discoverPortableDataFiles` (`cmd/dbdr/restore.go:874`) looks for one
  file per table of the schema. For two tables of the same name it finds
  the same file twice, and the restore loads it twice.
- `dbdr verify` compares the files with the manifest. The manifest has the
  right row counts for both tables, and one file. Nothing compares the
  two.

## Reproduction: PostgreSQL to PostgreSQL

`--fetch-batch-size=1000` puts a table of more than 1000 rows in its own
file. "Small" means that all tables are in the grouped file. Each dump was
made with `--schema-output` and restored with `--schema` and `--data` into
a new database. Every dump exited 0.

| Source | In the dump | Restore | Rows after the restore |
|---|---|---|---|
| `a.t` 3000, `b.t` 2000, large | one file, `two_t.dbdata`, with only the 2000 of `b.t`; `verify` passes | 1 | `a.t` 0, `b.t` 0 |
| The same, small | both | 1 | `a.t` 0, `b.t` 0 |
| `audit.log` 10, `public.p` 5, small | both | 1 | `audit.log` 0, `public.p` 0 |
| `audit.t` 20, `public.t` 30, small | both | **0** | `audit.t` **0**, `public.t` **50** |
| The same with `restore --resume` | both | **0** | `audit.t` **0**, `public.t` **20**, which are the rows of `audit.t` |
| `audit.t` 2000, `public.t` 3000, large | only the 3000 of `public.t`; `verify` passes | **0** | `audit.t` **0**, `public.t` **6000**, each row twice |
| `audit.t` 2000 small, `public.t` 3000 large | both | **0** | `audit.t` **0**, `public.t` **8000** |

After the fourth case, `dbdr verify` against the restored database found
both tables wrong (exit 7). The dry run of the third case passed.

With `restore --resume`, the second section named `t` is taken for the
table that was just finished and is skipped (`cmd/dbdr/resume.go:311`).

## Reproduction: other cases

| Case | Result |
|---|---|
| **`dump --resume`**, two large tables of one name | exit 5 at the very end: `rename x_t.dbdata.partial x_t.dbdata: no such file or directory`. The same command again exits 0, with one table's rows missing. A run interrupted between the two tables was not tested |
| **`--include-table=audit.*`** or `public.*` on a restore | exit 4, "no table in one.dbdata matches audit.*", after the table was created. `--include-table=log` finds it |
| `--exclude-table=audit.*` on a restore | does not leave the rows out; fails as without it |
| `--include-table=audit.*` on a dump | works |
| **PostgreSQL to ClickHouse**, `audit.log` and `public.p` | correct: both become tables of the one database |
| PostgreSQL to ClickHouse, `a.t` and `b.t`, with `--schema` | exit 1, `Table two_c.t already exists`, after the first was created. The dry run passes |
| The same with `--data` alone, `t` already there, small | exit 0, 5000 rows of both tables in one |
| **A dot in a name**: `public."x.y"` | exit 1, `relation "x.y" does not exist`: read as schema `x`, table `y` |
| `public."x.y"` 10 rows and `x.y` 7 rows | the 10 rows are loaded into `x.y`, then exit 1 |
| A ClickHouse table `` `x.y` `` into PostgreSQL | exit 1, the same error. Into ClickHouse it is correct |
| **Names that differ only in case**, `"T"` 3000 and `t` 2000, large, dumped to a macOS disk | `t7_T.dbdata` and `t7_t.dbdata` are one file there. The dump exits 0 and `verify` passes. Restored: `"T"` 0, `t` 4000, exit 0. A ClickHouse dump does the same |
| `public."p/q"`, large | the dump exits 5: no such directory |
| Schema `a_b`, table `c`, and schema `a`, table `b_c` | no clash today (`t8_c`, `t8_b_c`). It would be one if the schema were joined to the table with `_` |

README line 1268 says that a restore into ClickHouse warns "if two
same-named tables from different schemas would collide". There is no such
warning in the code.

## What is affected

- Portable dumps of PostgreSQL databases with a table outside `public`,
  in every release since v0.3.0, which introduced the format: the lines
  above are in v0.3.0, v0.10.1 and v0.14.1 too. The overwritten file was
  reproduced with v0.10.1 and v0.18.1.
- A dump that is already made with two large tables of one name has lost
  all but the last of them. The manifest shows it: more than one table with
  that name and more than `--fetch-batch-size` rows, and one file.
- The clash of names that differ only in case also affects ClickHouse
  dumps, on file systems that ignore case.
- Not affected: databases with tables in `public` only and names without a
  dot; the native and SQL formats, which write the schema. A native round
  trip of `a.t` and `b.t` was correct.

## What a user can do now

All of these were run and gave the right rows.

- **PostgreSQL to PostgreSQL:** use `--format=native`.
- **To ClickHouse, with names that clash:** one dump for each schema, with
  `--include-table='a.*'` and its own `--output`, each restored into its
  own database with `-db`.
- **An existing dump with one schema other than `public`, to PostgreSQL:**
  restore `--schema` alone, `ALTER TABLE audit.log SET SCHEMA public`,
  restore `--data` alone, and set the schema back.
- **A dump with two large tables of one name** cannot be repaired. Take a
  new one.

## Severity

High. A dump that has lost a table reports success, and so does the
command meant to check it; the loss is found when the backup is needed.
A restore can also put one table's rows into another and exit 0. It is
not rated critical because it needs same-named tables in two schemas for
that; the more common case, any table outside `public`, fails with an
error.

## Seen on the way, not part of this bug

The native format has a smaller form of the dot problem. A PostgreSQL
schema with a dot in its name, `"s.t".u`, is dumped, and the restore ends
with `relation "s.t.u" does not exist`, exit 1, before a row is loaded.
