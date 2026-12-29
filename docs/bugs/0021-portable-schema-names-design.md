# 0021 — A portable PostgreSQL dump leaves out the schema of a table's name (design)

Research: [0021 research](0021-portable-schema-names-research.md).
Issue: [#46](https://github.com/littlebitlabs/dbdr/issues/46).
**Approved on 2026-12-29** with the recommended option for each of the four
decisions below; see "As implemented" at the end.

## Fix, part 1: the dump writes the whole name

A dump that has a table outside `public` names every table by schema and
table, in the section and in the file:

| Table | Section | Own file |
|---|---|---|
| `a.t` | `a.t` | `two_a.t.dbdata` |
| `b.t` | `b.t` | `two_b.t.dbdata` |
| `public.t`, in the same dump | `public.t` | `two_public.t.dbdata` |
| `public."x.y"` | `public.x%2Ey` | `two_public.x%2Ey.dbdata` |

- In each part, `%`, `.`, `/` and `\` are written as `%25`, `%2E`, `%2F`
  and `%5C`. The dot between the parts is then the only one, so two
  different tables never get the same name. This also makes a large table
  named `"p/q"` dumpable.
- One pair of functions, in `internal/portable`, makes this name and takes
  it apart. The dump, the restore, the dry run and the search for files
  all use it, so they cannot disagree.
- `a_b.c` and `a.b_c` stay apart, which they would not with `_` between
  schema and table.
- Such files have **format version 3** (2 is taken by the archive of an
  increment), in the `.dbschema`, every `.dbdata` file and the manifest.
- A dump with tables in `public` only, and none of those four characters
  in a name, is written as today, version 1. So is a ClickHouse dump,
  unless a table's name has a `/` or `\`.

As a safety net, `RowFiles` refuses to open a file that this dump has
already written, whatever the reason. See decision 4.

## Fix, part 2: the restore does not guess

How a section's name is read depends on the version of its file:

- **Version 3:** schema and table, as written. A name without a dot is a
  ClickHouse table, which has no schema.
- **Version 1 and older:** the whole name is the table's, dots included,
  because no dbdr has written a schema there. The schema is looked up:
  in `--schema`, or else in the manifest. If exactly one table has the
  name, it is that one. If none has, or there is neither file, it is
  `public`, as today. If more than one has, see decision 3.

So **existing dumps become restorable** where the name is unique: the
`audit.log` case works without a new dump, and so does a table with a dot
in its name, also one from ClickHouse.

This is worked out before the server is connected to, and the load gets
the answer. `--include-table` and `--exclude-table` then match `audit.log`
and `log` on every restore, also into ClickHouse. `restore --resume`
records tables by the full name and no longer takes one for another.

## Fix, part 3: into ClickHouse

A table keeps its own name, without the schema, as today. If two tables
that are to be loaded would get the same name, the restore stops before
it connects (decision 2). `--dry-run` says the same.

## How this fits with bug 0020

[Bug 0020](0020-portable-restore-missing-file-design.md) makes the restore
compare the files with the manifest or the schema. It has to know the file
name each table should have.

- `locatePortableData` takes the names from the shared function above,
  not from the table's name alone. For each table it looks for the version
  3 name first and then for the version 1 name.
- A version 1 name counts only if one table of the dump has it. This is
  also what stops the same file from being loaded twice.
- Both are needed for the search in the manifest and for the check against
  `--schema`, which today looks for `<base>_<table>.dbdata` only.
- The `.dbschema` and the data may be of different versions, for example
  if the schema was dumped whole and the data with
  `--include-table=public.*`. That is why both names are tried and the
  version of one file is not taken for that of the other.
- The search order of 0020 (manifest, then schema, then neither) and its
  messages stay as they are. A table is named with its schema in them.

0020 can land first and unchanged. It does not catch this bug: the one
file that is there is the one that the manifest lists.

## Compatibility

| | dbdr with this fix | v0.13.1 to v0.20.2 | older |
|---|---|---|---|
| Existing dump, unique names | restores, now also outside `public` | as today | as today |
| Existing dump, a name twice | decision 3 | as today | as today |
| New dump, `public` only | restores | restores | as today |
| New dump, other schemas | restores | refused before connecting, exit 6 | fails on the file's header, as for any version 1 file |

The refusal in the third column was checked with v0.18.1 and `d11c7cb`, on
files whose version was changed to 3 by hand. The message names both
versions and says to use a newer dbdr.

What this takes away: a dump of `audit.log` could be restored into
ClickHouse by those versions, and a new one cannot.

`dump --resume` and `restore --resume` need nothing: a state file is only
accepted by the dbdr version that wrote it.

## Decisions for the reviewer

**1. When to write the new names.**

- (a) *Recommended:* only when the dump needs them, as above. Most dumps
  do not change, and older versions still read them. Cost: two forms of
  file name to document and to test.
- (b) Always. One form. Cost: every new portable dump, also of ClickHouse,
  needs a new dbdr to restore, for nothing in most cases.
- (c) New names, version 1 kept. Cost: an older dbdr does not find
  `two_a.t.dbdata`, leaves the table empty and exits 0, which is bug 0020.
  Not advisable.

**2. PostgreSQL to ClickHouse, two tables with the same name.** ClickHouse
has no schemas inside a database.

- (a) *Recommended:* refuse, before anything is changed, with exit status
  4, and name the tables and the way out: restore each schema into its own
  database, with `--include-table='a.*' -db=two_a`. One dump is enough for
  that once part 1 is in. No new name is invented. Cost: two commands
  instead of one.
- (b) Name the ones that clash `a_t` and `b_t`. One command. Cost: a
  table's name depends on what else is in the dump, so a later dump with
  one more table changes the name of an old one; and `a_t` may exist.
- (c) Name every table outside `public` `<schema>_<table>`. The same name
  each time. Cost: changes the names that work today, and breaks what
  reads those tables.
- (d) (a), and a flag that asks for (c). Cost: one more flag. It can be
  added later, if someone asks.

**3. An existing dump in which two tables have the same name.** Its
sections do not say which is which, and if both were large, one is lost.

- (a) *Recommended:* refuse, exit 6, say why, and advise a new dump. Cost:
  if the source is gone and both tables were small, their rows are in the
  file and dbdr does not restore them. They can be had by loading the data
  alone into a scratch database with one table `t`, which gets both.
- (b) If the grouped file has as many sections of that name as the schema
  has tables, assign them in the order of the schema, which is the order
  the dump wrote them in. Refuse otherwise. Restores more. Cost: right only
  if schema and data are of the same dump, which no file proves; a mistake
  puts rows into the wrong table, which is this bug.

**4. Two names that differ only in case, on a file system that ignores
case** (macOS, Windows). Both engines.

- (a) *Recommended:* the dump fails with exit status 5 and names both
  tables, and its files are removed, as for any failed dump. The way out:
  a larger `--fetch-batch-size`, which puts them in the grouped file, or
  one dump for each. Nothing changes where case counts. Cost: found when
  the second table begins, not at the start.
- (b) Write capital letters in an escaped form. Works everywhere. Cost: a
  new name, and version 3, for every table with a capital letter.
- (c) Leave it for another bug. Cost: the dump goes on losing a table
  without a word on those systems.

## Tests

Written first, and failing before the fix.

Unit tests, no server:

- The name functions: every example above, there and back; `a_b.c` and
  `a.b_c`; the four characters; an empty schema; and no two different
  tables with one name, over a list of awkward ones.
- Which version a dump gets: `public` only, one other schema, a dot, a
  ClickHouse database.
- Reading a version 1 name: unique in the schema file; only in the
  manifest; twice; in neither; with a dot.
- `RowFiles`: the same file a second time is an error, and the dump's
  files are removed, with and without `--resume`.
- `locatePortableData`: both name forms, with and without a manifest,
  plain and `.enc`; a schema of version 3 with data of version 1.

Integration case `portable-schemas`, on both engines as destination:

- `audit.t`, `public.t`, `audit.log`, `public."x.y"` and `x.y`, small and
  large, to PostgreSQL: every table equal to the source by count and
  checksum. Plain, encrypted, and with `--resume` for the dump and the
  restore, one of each interrupted between two tables of the same name.
- `--include-table=audit.*` and `--exclude-table=audit.*` on the restore.
- To ClickHouse: refused, and the database was not created; the dry run
  the same; each schema into its own database from the one dump.
- Files of version 1 in `testdata`, written by v0.20.2: `audit.log`
  restores; the one with a name twice is refused.
- A dump of `public` only is version 1.

The fixture `shop` and all existing portable cases must pass unchanged.

By a person, in about five minutes:

1. Dump a database with two schemas and `--fetch-batch-size=1000`. Are the
   file names clear?
2. Restore it into PostgreSQL and compare the counts with
   `dbdr verify <manifest> -un=...`.
3. Restore it into ClickHouse. Is the refusal enough to know what to do,
   without reading the documentation?
4. Restore it with the last release. Is it refused, with nothing created?

Not covered by a test: decision 4 on Windows. The CI machines that run the
integration suite use a file system on which case counts, so there only
the unit test of `RowFiles` covers it; on macOS it is step 1 with tables
`"T"` and `t`.

## Documentation

- README: the file names under "Large tables split into their own file";
  "Format versions" (version 3, and when it is written); the line on
  PostgreSQL schemas into ClickHouse, which promises a warning that does
  not exist.
- Book, Volume I: chapter 6, chapter 7 "Loading portable data", and
  appendix A.10 (the name of a section, the version). Volume II, chapter
  8, moving between engines.
- Release note: dumps with same-named large tables in two schemas, made
  by any earlier version, have lost rows and should be taken again; new
  dumps with a table outside `public` need this version to restore.

## As implemented

As designed, except:

- **Decision 4, the exit status.** The design says 5, but that is
  "the connection broke", on which a script would try again. The dump
  fails with status 1, an error of no more specific class.
- **The same guard covers several databases in one dump.** The table `b_c`
  of database `a` and the table `c` of database `a_b` have the same file
  name. The second no longer empties the first; the dump fails and says to
  dump the databases apart. So does a large table `eu` of `shop` beside a
  database `shop_eu`, whose grouped file would have that name. A dump with
  such a pair that an earlier version made is still restored wrongly: `eu`
  is left out of `shop`, or loaded into `shop_eu`.
- **A resumed dump keeps to one kind of name.** If a table was created or
  dropped in between that would change it, the dump is refused, exit 4.
- **Which table a file holds is read from the file**, not from its name:
  `d_x.y.dbdata` is the table `y` of schema `x` in version 3, and in version
  1 a table called `x.y`.
- **Files of both kinds, with neither a manifest nor `--schema`,** are two
  dumps, and are refused.
- **Where a version 1 name is looked up.** In the manifest first and then
  in `--schema`, not the other way round. The manifest lists the tables
  whose rows were dumped, so it can still decide if the schema file has a
  name twice and only one of the two was dumped. So a schema file edited to
  put a table elsewhere no longer moves its rows if the manifest is there:
  the load says that the table does not exist. Move the manifest away.
- **Into ClickHouse** the tables of the schema file, of the manifest and,
  without a manifest, of the data files are all compared. With the schema
  file alone, data of a second schema would have gone into the first
  one's table.
- **`--include-table='audit.*'` skipped a table with a `/` in its name**,
  in every command: the pattern's `*` did not match a slash, although it
  is documented to match any character. The way out in decision 2 needs
  it, so it does now.
- The double load that the integration run showed on the way is a bug of
  its own, [0024](0024-portable-file-loaded-twice-research.md).

Checked by the unit tests in `internal/portable/names_test.go`,
`cmd/dbdr/portablenames_test.go` and `internal/compress/archive_test.go`,
and by the integration case `portable-schemas`. The version 1 files in
`cmd/dbdr/testdata/v0.20.2` were written by that release. Decision 4 is
tested on macOS only and not on Windows; a resumed dump to `s3://` was not
tried with two schemas. Two tables such as `"a.b".c` and `a."b.c"` still
share one entry in a `--resume` state.
