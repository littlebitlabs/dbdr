# 0032 — PostgreSQL: objects that belong to an extension (design)

Research: [0032 research](0032-extension-objects-research.md).
**Approved with changes** (three reviews, 2026-12-29). All six decisions are
(a). The next section has the changes; where they differ from the parts below,
they apply.

## Changes the reviews require

**Rows**

1. *The condition is the one in the archive.* The archive and the manifest store
   the text of each registered table's condition. A restore and `dbdr verify`
   compare it with the text that the destination's extension has. If the two
   differ (another version of the extension), the restore refuses. No SQL from
   the archive is run: what runs is the destination's own text, once it is known
   to be the same.
2. *Everything that looks at the table looks through the condition*: whether it
   holds rows, also in `RestoreNative` when a connection is lost; how it is
   emptied before a load is repeated; and the counts before and after a load
   with `--resume`.
3. *Rows that the extension ships and that the condition selects* (a registered
   table without a condition, for example) are in the dump as well. They are
   replaced, but only if this restore created the extension, and that has to
   hold across `--resume`.
4. *Rows are removed with the triggers off*, and not at all if a foreign key of
   another table would change or remove rows there (`CASCADE`, `SET NULL`,
   `SET DEFAULT`).
5. *Rows that the condition does not select* (a shipped row that was edited, a
   `NULL` in the condition) are counted and named per table.

**Schema file**

6. `setval` also for each sequence that a column of a registered table owns.
   `pg_dump` writes the rows and not the sequence.
7. `setval`, `GRANT` and `REVOKE` on a member do not stop the restore. The login
   may lack the right, or another version of the extension may not have the
   object. The statement and the error are shown, and the restore goes on.
8. Privileges are compared with `pg_init_privs`, or with `acldefault()` if the
   extension's script set none. They do not go through `grantStatements`, whose
   `REVOKE ALL` would remove what the extension granted. The member's owner is
   not among the roles that the restore needs.
9. A trigger is written only if its function is in a schema of the user *and*
   belongs to no extension.

**Messages and documents**

10. The line about unregistered tables says "not in this dump", and that a
    portable dump has them.
11. A refusal because of rows in an extension's table says to `TRUNCATE` it only
    if the archive has all its rows: an archive of an older dbdr, or a table
    registered without a condition. Never for one with a condition.
12. Documented: how to restore an older dump of such a database, without editing
    the file; objects that were added with `ALTER EXTENSION .. ADD` are the
    extension's, and are not in the dump.

**Tests**: also a login that is not a superuser, and another version of the
extension at the destination.

## The rule

`CREATE EXTENSION` makes the members of an extension. So the schema file has
none of them, and neither the file nor the list of what is left out names one.
The rows that a user put into a table that the extension registers
(`pg_extension_config_dump`) belong in the dump, as in `pg_dump`.

## Part 1. Schema file

- `introspectRelations` reads for each table and view the extension that it is a
  member of, and the condition it is registered with (`pg_extension.extconfig`
  and `extcondition`). The query was tried.
- Members are taken out after the dependencies are read. An object of the user
  that needs a member (a view over it, a foreign key to it) finds it at the
  restore, since extensions come first. `--include-table` and
  `--exclude-table` count a member as present and no longer refuse such an
  object.
- Triggers, policies, options, comments and owners go with their table, as they
  do for a table that is left out. For triggers see decision 5.
- `setval` for the sequences that the extension registers.
- The list of what is left out no longer has members: foreign table, rule,
  statistics object, index on a materialized view, tablespace.

An extension without tables, views and registered sequences gives the same file
as today.

## Part 2. Data, native

- A registered table is dumped with the rows for which its condition holds.
  `entity.dataSource()` is the one place that says where rows come from; it
  becomes `(SELECT * FROM ONLY tiny.config WHERE NOT builtin) AS config`. Tried
  with a range and with `COPY`. `ONLY` avoids the doubled rows of `pg_dump`.
- The counts, checksums and fingerprints of the manifest are of those rows.
- `columns.json` in the archive marks such a table (`"extension_rows"`, the
  condition), and so does the manifest.
- For the rows of other members see decision 1.

**Restore.** The extension's own rows are there before the load. For a marked
table, these three look only at the rows for which the condition holds:

| Step | Today | Then |
|---|---|---|
| Does the table hold rows? | `SELECT .. LIMIT 1` | the same with the condition |
| Empty it after a load that was interrupted (`--resume`) | `TRUNCATE ONLY` | `DELETE FROM ONLY .. <condition>`: `TRUNCATE` would remove the extension's rows |
| `dbdr verify` | the whole table | the same with the condition |

See changes 1 to 5. If the destination does not register the table, it is
treated as any other.

**Compatibility.** No new format version is needed.

- An older dbdr with a new archive: it refuses, because the table holds rows,
  or loads it right if the extension ships none. Its `verify` counts the
  extension's rows too and reports a difference.
- A new dbdr with an older archive: the table is not marked, and the archive
  has the extension's rows as well. The whole table is looked at, so the
  restore refuses as today, instead of adding them twice.
- An increment holds the whole table or nothing, and the last archive that
  holds it counts. A base by an older dbdr needs no special case.

## Part 3. Portable

A portable dump does not carry extensions. See decision 3.

## Part 4. `--strict-schema` and "left out"

- An extension no longer makes `--strict-schema` fail by itself.
- What a user changed on a member and dbdr writes is not on the list.
- What cannot be told from the extension's own work is in the README under
  "Known limitations": an index, constraint, column, policy, comment, option or
  statistics target that a user added to an extension's table. A column that
  was added to a registered table does not get lost in silence: the load of its
  rows stops and names it. `pg_dump` has the same limits.
- A new line there too: `CREATE EXTENSION` names no version, as in `pg_dump`,
  so the destination gets its own default version.

## Part 5. Two small items

**`--add-drop-statement`: done (v0.24.1).** `writeDropPreamble` writes
`DROP MATERIALIZED VIEW` for a materialized view. A unit test and the
integration case `pg-schema-complete`, which applies such a file over itself,
check it. No `DROP EXTENSION` is added: with `CASCADE` it
would take columns of the user with it.

**`INHERITS`.** Not fixable in a few lines. `CREATE TABLE .. INHERITS` needs, for
each inherited column, its own default and `NOT NULL` if they differ from the
parent's, and the constraints without the inherited ones. It also changes the
order of the columns if one was added to the parent later, and with it the
checksum that `dbdr verify` compares. dbdr would have to compare the two orders
and keep today's way where they differ. No row is affected. It stays a
documented limit (decision 6).

## Tests

Unit: the source of the rows with and without a condition; the statements for
`setval`, privileges and triggers of members; a list of
what is left out without members.

Integration, on PostgreSQL 17.10 and 18, a new case `pg-extension`:

- `pg_stat_statements`: dump, restore, `--strict-schema` passes.
- The extension of the research, copied into the container: every kind of
  member, a table with a condition, one without, one not registered, a foreign
  key and a view of the user on it, a table of the user that inherits from it.
  `pg_dump` of source and restore must be the same.
- The next `INSERT` into the registered table with a `serial` key works.
- A restore that is killed and goes on with `--resume` keeps the extension's
  own rows; a second restore is refused; `verify` agrees, and finds a changed
  row.
- An increment on top. An archive by v0.23.1 is refused as today.
- Portable into PostgreSQL and ClickHouse.
- By hand: a schema with PostGIS, if an image of it is at hand.
- For a lost connection, the fault proxy has a new mode, `drop-copy`.

## Decisions

**1. Rows in an extension's table that the extension does not register.** They
are the extension's working data, or a user's, and the catalogs do not say
which.

- (a) *Recommended.* Not in the dump. The table is named on the terminal and in
  the manifest if it holds rows, and so is a sequence that was used. `pg_dump`
  leaves them out too, and an extension may not work with another server's
  internal state.
- (b) In the dump, all of them. The restore then refuses, because
  `CREATE EXTENSION` has put rows there: the user has to use
  `--exclude-table`.
- (c) Not in the dump, and nothing said, as `pg_dump`. This is what 0026 ended
  for everything else.

**2. Does decision 1 fail `--strict-schema`?**

- (a) *Recommended.* No. It is about rows, and an extension that keeps internal
  tables would make the flag useless.
- (b) Yes. Stricter, but nobody can do anything about it.

**3. Portable dumps.**

- (a) *Recommended.* Every table stays, registered or not, with all rows, as
  today, and a line says that it is an extension's. The destination has no
  other source for the extension's rows, and nothing is lost. If the
  destination has the extension, the restore refuses before any row, as today;
  the message gets the hint to use `--exclude-table`.
- (b) Only the registered tables, with all rows. Less clutter in ClickHouse, but
  dumps lose tables that they have today.
- (c) As native. Rows that refer to the extension's own would point nowhere.

**4. Privileges that a user changed on a member.** Since 0026 those on tables,
views, sequences, functions and types are reported, and not written. Those on
its schema, its columns and its wrapper are not even reported.

- (a) *Recommended.* Write them, as `pg_dump`: the difference between the
  privileges now and those the extension set (`pg_init_privs`), as `GRANT` and
  `REVOKE`. This is what most users change on an extension
  (`GRANT USAGE ON SCHEMA cron`), and without it an application stops after the
  restore. `--no-privileges` leaves them out. The line in the list goes away.
- (b) Report them, with the three missing kinds. Smaller, and `--strict-schema`
  keeps failing for such databases.

**5. A trigger of the user on an extension's table.** It is certain only if its
function is not a member.

- (a) *Recommended.* Write such a trigger, after the rows, with the others.
  `pg_dump` loses it.
- (b) Report it.
- (c) Nothing, a documented limit.

**6. `INHERITS`.**

- (a) *Recommended.* It stays a documented limit.
- (b) Write `INHERITS` where the order of the columns is the same, and today's
  way elsewhere. The two ways need tests of their own, for a difference that
  shows only when a column of the parent is dropped later.

## As implemented

- **Nothing to remember for `--resume` (change 3).** The rows that the extension
  ships and the dump holds too are removed in the transaction that runs `CREATE
  EXTENSION`. A restore that is killed leaves either no extension, or one
  without those rows, so the state file needs no entry, and rows that somebody
  adds in between are never taken for the extension's. If the condition differs
  or a foreign key is in the way, the extension is not created either.
- **A foreign key with `CASCADE`, `SET NULL` or `SET DEFAULT` (change 4)** stops the
  restore only if the other table still has rows. Tables are emptied children
  first, so two registered tables of one extension that refer to each other
  this way are restored.
- **Statements that may fail (change 7)** have the line `-- dbdr:optional` before
  them. An older dbdr and `psql` take it as a comment. For a `GRANT` that a login
  may not give, the server often reports no error, only "no privileges were
  granted"; dbdr now prints that as a warning for every object.
- `REVOKE` and `GRANT` on a language (`plpgsql` belongs to an extension) and on a
  foreign server of an extension are written as well.
- **The roles in privileges on members (change 8)** are not among the roles that
  the restore needs either. A managed service grants its own roles privileges on
  the objects of extensions, and the restore to another server would be refused.
  A `GRANT` to a role that is not there is a warning.
- A sequence that a user added to an extension's table is written, without the
  link to its column.
- Rows that a policy, `ONLY` or an unreadable table hides are treated as anywhere
  else: a registered table that the login may not read stops the dump; one that
  is not registered is named.
- The dump by the older dbdr in the test needed 13 runs with `--resume`, one of
  them after `TRUNCATE`.
- Not tried: PostGIS. The images at hand do not have it.
