# 0026 — Dumps that leave something out, or change it, without a word (design)

Research: [0026 research](0026-silent-omissions-research.md).
**Approved on 2026-12-29** by three independent reviews, with the recommended
option of each of the five decisions marked below and the changes listed next,
and implemented the same day; see "As implemented" at the end.

## Changes the reviews require

1. **Values (part 1).** Every output setting that changes the text is set for
   the query, and a login's own setting cannot change it. A login with
   `readonly = 1` may not set one: only if it needs to, the dump is refused,
   exit 4, before anything is written, and `--dry-run` says it too. `Variant`,
   `Dynamic`, `JSON` and `Geometry` are refused in this format, since the
   text of a value does not say its type. `SET date_time_input_format` is in
   every file with rows and on dbdr's own connection.
2. **Names (part 3).** One function makes a table's key everywhere: the state
   file, `columns.json`, the increments and the restore. The names in an
   archive are unescaped from version 5 on only. A database's name can have a
   `/`. The state file gets a new version. An increment is refused if a schema
   has a `.` or `%` and the base was made before. The documentation says what
   the manifest and the result JSON show.
3. **PostgreSQL, written.** Also: `EXCLUDE` constraints, and unique indexes
   that a foreign key uses, both of which vanished; the name of an identity
   sequence and its grants; options of the TOAST table, of columns and of
   indexes; access methods of extensions; the names and `NO INHERIT` of `NOT
   NULL` in PostgreSQL 18; the comment on the database. Collations of every
   provider, with owner, drop and comment. `SET STORAGE` and `SET COMPRESSION`
   come before the rows. Comments that every database or extension starts with
   are not written.
4. **PostgreSQL, reported.** Also: foreign-data wrappers, user mappings by
   server and role, and the owner, privileges and connection limit of the
   database. Settings by name only. The locale and encoding are in the file,
   and a restore says if they differ. A line about a table follows
   `--include-table` and `--exclude-table`.
5. **Rights.** The right to read a sequence is looked at before it is read: an
   error would end the snapshot. A standby has no value of an unlogged one.
6. **Tests.** `pg_dump --schema-only` of source and restored database, on 17
   and 18, also after a restore by a login that is not a superuser; an archive
   made before; an older dbdr refuses version 5.

The rule behind all parts: a dump holds what the source has, or says by name
what it does not hold, or fails.

## Part 1. ClickHouse, `--format=sql`: let the server write the values

The dump asks for each row as text instead of building it in Go:

    SELECT formatRow('Values', `id`, `t`), <key columns> FROM ..
    SETTINGS date_time_output_format = 'iso'

The answer is the row as ClickHouse itself writes it, `(1,(10,20))`, and goes
into the `INSERT` as it is. Paging, retries and the layout of the file do not
change. The key columns are still read as values, for paging.

Tried by hand for 62 types: the 14 tuple tables and the 48 others of the
research, loaded with `dbdr restore` into a server in another time zone.
**All 62 were equal to the source**, `AggregateFunction` included, which
cannot be dumped today. Without the `iso` setting, 5 of 62 differed: dates.
The query alone took 0.4 s for a million rows, and today's whole dump 1.7 s,
so it is not expected to be slower; to be measured.

`formatValue` stays for the range boundaries of a native dump
(`native.go:388`) only.

Times change their look: `2026-01-02T03:04:05Z` instead of
`2026-01-02 03:04:05`. 26.10 reads that by default. A server or client with
`date_time_input_format = 'basic'` refuses it, with an error. So the file
starts its data with `SET date_time_input_format = 'best_effort'`. To check
while implementing: that `dbdr restore` applies it to every connection it
uses, and how 24.8 behaves.

**Decision 1. How to write the values.**

- (a) *Recommended:* as above. One change, complete, less code.
- (b) (a) without `iso`. Files look as today. Cost: the hour when clocks go
  back, and columns without a zone on a server in another zone, stay wrong.
- (c) Teach `formatValue` the ClickHouse type: tuples, wide integers,
  `Variant`, `Dynamic`, `JSON`, geometry, `Time`, bytes. Cost: the most code,
  and each new type of ClickHouse is wrong again until someone notices.
- (d) Refuse the types that `formatValue` gets wrong. Cost: small, honest,
  but binary data in a `String` is found only while it is being dumped.

## Part 2. PostgreSQL: write it or report it

**Written**, because it is one clause or one statement each:

| What | How |
|---|---|
| Collations of the database | `CREATE COLLATION`, before the types. Needed for the next line: a column may use one. Leaves the reported list |
| Column collation | `COLLATE` where it is not the type's own, as for composite types already (`objects.go:398`) |
| Comments | `COMMENT ON`, last in post-data, from `pg_identify_object`. Tried: the 7 statements it gave were accepted. Only for objects that are in the file, and not for members of an extension |
| `UNLOGGED` | in `CREATE TABLE` and `CREATE SEQUENCE` |
| Identity options, `CACHE` of a `serial` | `AS IDENTITY (START .. INCREMENT .. CYCLE ..)` |
| Sequence counters | `setval(seq, last_value, is_called)`, both read from the sequence itself |
| View column default, `REPLICA IDENTITY`, `CLUSTER ON`, `SET STORAGE`, `SET COMPRESSION`, `SET STATISTICS` | one `ALTER` each, after the indexes |

**Reported**, in the list that exists already (terminal, file header,
manifest, `--strict-schema`):

- large objects: their number, not each one;
- tablespaces, as "table in a tablespace" with table and tablespace. A
  tablespace is part of the server, and one that is missing would stop the
  restore;
- subscriptions, by name only. Their connection string can hold a password,
  which must not get into a dump;
- security labels: they need the same provider on the other server;
- text search objects, operator classes and families, languages,
  conversions, transforms and access methods made by users;
- settings of the database and of roles in it, and the database's own comment;
- "value of a sequence (no permission to read it)", and no `setval` for it.

Large objects are rows, not schema, so a data dump without a schema file
prints the same line and puts it in the manifest.

To keep the list complete, a unit test holds every catalog of PostgreSQL that
can hold a user's object, each marked "written", "reported" or "not part of a
database", and the integration case compares that with `pg_class` of the
server. A new PostgreSQL version with a new catalog then fails the test.

**Decision 2. Large objects.**

- (a) *Recommended for now:* report them. Cost: they are still not in the
  dump, but nobody is misled.
- (b) Dump and restore them in `native`. Complete. Cost: a new kind of entry,
  a format version, memory limits, owners and grants of each: a feature with
  a design of its own. It can follow (a).

**Decision 3. What this does to `--strict-schema`.** Databases that pass
today can fail afterwards, with exit status 4 and nothing written: those with
one of the reported kinds. For a nightly job that is a missing backup until
someone reads the message.

- (a) *Recommended:* accept that, and put it first in the release note. The
  flag promises exactly this, and what it missed includes lost data. Those
  who use only what is now written, collations for example, pass more often.
- (b) The new kinds are only reported for one release and fail from the next
  one. Cost: `--strict-schema` is knowingly untrue for a release.
- (c) A second flag for the new kinds. Cost: the same, for good.

Without the flag, nothing fails that did not fail before.

## Part 3. PostgreSQL: one name for one table

- `entity.key` and `relRef.key` write `%` and `.` in the **schema's** name as
  `%25` and `%2E`, with the functions of bug 0021. The first dot is then
  always the one between schema and table, and `splitTableName` is right as
  soon as it undoes this. `"a.b".c` is `a%2Eb.c`, and `a."b.c"` stays `a.b.c`.
- The queries that put `schema.table` together in SQL return two columns
  instead (`introspect.go:495`, `objects.go`).
- Patterns of `--include-table` and `--exclude-table` still match the plain
  name. Both tables match `a.b.c`.
- The `--resume` state writes `%` and `/` in the **database's** name as `%25`
  and `%2F`. No compatibility is needed: a state is only accepted by the
  version that wrote it.

**Decision 4. The native archive.** The entry's name changes for a schema
with a dot or `%`.

- (a) *Recommended:* such an archive, and only such, gets the next format
  version, 5. An older dbdr refuses it instead of looking for a schema called
  `a%2Eb`. All other archives stay as they are. An older archive is read as
  today.
- (b) Refuse to dump such a schema in `native`, exit 4, and point to
  `portable`. Less code, no new version. Cost: `portable` is not a full
  replacement, so such a database has no complete backup with dbdr.

## Part 4. `checksums.txt`

Correct the README. The script stays: `release.yml` and past releases depend
on what the file holds.

> Every run writes `dist/checksums.txt`, the sha256 of each binary. Check it
> with `shasum -a 256 -c checksums.txt`. With `--archive` the binaries are
> packed and removed, so unpack the archives beside it first.

## What stays out

**Decision 5. The findings under 5 in the research.** *Recommended:* two bugs
of their own, before the next release, since they are in other code:

- 0027, `portable` changes dates outside 1678 to 2262, fractions of a second
  and arrays of arrays. Needs a decision about the format. High.
- 0028, dumps that cannot be restored: `bytea` in `portable`, and `NOT VALID`
  constraints. Small.

The alternative is to add them here, and wait for the format question. The
`MATERIALIZED` columns get a sentence in "Known limitations" with this fix.

## Compatibility

- Existing dumps restore as before. What they lack or have wrong stays so.
- A new SQL dump of ClickHouse loads into any version that has the types,
  subject to the check on 24.8 above.
- A new PostgreSQL schema file needs nothing new, except collations: an ICU
  collation needs a server built with ICU, and fails with the server's
  message without. Before, the column was changed without a word.
- `COMMENT ON` needs the owner of the object, so comments come before the
  owners are set.

## Order of work

Four commits: part 1, part 3, part 2, part 4 with the documentation. Part 3
comes before part 2 because part 2 adds more queries that use the names.

## Tests

Written first, and failing before the fix.

Unit, no server:

- Part 1: the query built for a table, with odd column names, `MATERIALIZED`
  and `ALIAS` columns left out, with and without a key; the `INSERT` layouts
  from given row texts; `splitSQL` over rows with control characters and
  bytes that are not UTF-8.
- Part 2: each new clause and statement; quoting of a comment with `'`, `\`
  and a line break; an identity column with default options is written as
  today; the catalog list; a subscription's password in no output.
- Part 3: keys there and back over the awkward names of bug 0021, no two
  tables with one key; the state keys of `a` + `b/c.t` and `a/b` + `c.t`;
  which archives get version 5.

Integration, all with the source compared to the result:

- `ch-sql-types`: the 62 tables, as one row and as many, restored with `dbdr
  restore` and with `clickhouse client`, into a server in another time zone.
- `pg-left-out`, extended: one of every kind. What is written is equal in the
  catalog of the destination, what is reported is in the terminal, header and
  manifest, and `--strict-schema` fails for each reported kind alone.
- `pg-objects`, extended: `UNIQUE` with a case-insensitive collation still
  refuses `ABC`; the next number of eight sequences (new, used, restarted,
  `setval` with false, identity with options, `serial`, one at its maximum,
  one that may not be read) is that of the source.
- `pg-dotted-names`: the three sources of the research, native and portable,
  with and without `--resume`, one run interrupted between the two tables;
  the two databases `a` and `a/b`.

Existing cases pass unchanged, except that a collation is no longer reported.

By a person, about ten minutes:

1. Dump the `shop` fixture as SQL and read it. Is it still easy to edit?
2. Dump a database with a large object, a tablespace and a subscription. Does
   the note say enough to act on? Then with `--strict-schema`.
3. Compare `pg_dump --schema-only` of source and restored database.
4. Follow the new `checksums.txt` text after `build.sh --local --archive`.

Not covered by a test: security labels, since no test image has a label
provider. The query runs against an empty catalog.

## Documentation

- README: "Known limitations" (the tuple entry goes, the list of what is
  written and reported changes, "not reported" shrinks to the roles, the
  `MATERIALIZED` sentence comes in), `--strict-schema`, "Format versions",
  the look of times in SQL dumps, and `checksums.txt`.
- Book: Volume I, appendix A.7, A.8 and the exit codes; Volume II, chapter 1,
  "What each format leaves out" (comments, collations), and chapter 2, the
  rights a login needs to read sequences.
- `docs/bugs/README.md`: the entry for 0026.
- Release note, in this order: `--strict-schema` can fail where it passed;
  SQL dumps of ClickHouse with binary strings, `Time`, `Variant`, `Dynamic`,
  `JSON` or wide integers should be taken again; PostgreSQL dumps never held
  large objects; check sequences after restoring an older dump.

## As implemented

- A `NOT NULL` with a name of its own, the link of a typed table (`OF type`)
  and statistics targets of indexed expressions are written as well: `pg_dump`
  showed them as differences.
- **The owner of the database does not fail `--strict-schema`.** It is named,
  unless it is the server's first superuser. Every database has an owner, so
  with a failure the flag could not pass for most databases.
- Privileges given on an extension's own objects are reported. They were on no
  list. (Since [bug 0032](0032-extension-objects-design.md) they are written.)
- A sequence that the login may use but not read has its value from
  `pg_sequences`, if it was used. If not, it is reported.
- `--dry-run` no longer fails for a sequence that may not be read, since the
  dump does not either. It names it.
- The comment on the database is set with `current_database()`, so that a
  schema file edited for another name still applies.
- Two refusals of [bug 0029](0029-name-quoting-design.md) are gone, because
  the escaped names make them needless: two PostgreSQL tables that read the
  same as `schema.table`, and a native dump of a database with a `/` in its
  name. An archive by an older dbdr does not say where the schema's name ends.
  The restore asks the server, and refuses (exit 4) if two tables there read
  the same, as in v0.23.2.
- **Statements that may be refused.** The final review found that a restore
  which worked with v0.23.2 could stop at a statement that is new here. Such a
  statement now has the line `-- dbdr:optional` before it (see
  [bug 0032](0032-extension-objects-design.md)): the restore prints it with the
  server's error, and goes on.
  - A login that does not own the database, a schema or an extension may not
    comment on it.
  - An older server does not know `SET UNLOGGED` for a sequence, `SET
    COMPRESSION`, newer autovacuum options, `NO INHERIT` or `NOT VALID` of a
    `NOT NULL`, or a comment on a `NOT NULL`. These are statements of their own
    now, so the table or sequence is made in any case. PostgreSQL 18 sets `NO
    INHERIT` with `ALTER TABLE .. ALTER CONSTRAINT`.
  - A view with `security_invoker` and a collation still stop the restore where
    the server cannot make them. Without them the view would give other rights,
    and text would compare differently.
- `COMMENT ON AGGREGATE` needs `(*)` for an aggregate without arguments. `ALTER`,
  `GRANT` and `REVOKE` on a `ROUTINE`, and `DROP ROUTINE`, take `()`.
- A restore no longer needs `CREATEDB` if the database is there. The server looks
  at that right before it says that the database exists.
- `testdata/catalogs.txt` is the list of catalogs. A unit test compares it with
  the queries, and `pg-schema-complete` with the server.

Integration cases: `ch-sql-types`, `pg-dotted-names`, `pg-schema-complete`,
`pg-reported` and `pg-not-owner`. The last was also run from PostgreSQL 18 to
17 (`PG_DST_IMAGE`). A server older than 17 was not at hand.

ClickHouse 24.8 was tested after the merge: there `formatRowNoNewline` cuts off
the last character of a row, so `formatRow` is used, and dbdr checks that each
row is whole.

Not tested: security labels; a
standby.

Found on the way, and not part of this fix. All three are in
[bug 0032](0032-extension-objects-research.md):

- A view or table that belongs to an extension, such as that of
  `pg_stat_statements`, is written as well as `CREATE EXTENSION`, and the
  restore stops: "already exists".
- `--add-drop-statement` drops a materialized view with `DROP VIEW`, which the
  server refuses.
- The columns that a table made with `INHERITS` has from its parent become its
  own. This is in "Known limitations".
