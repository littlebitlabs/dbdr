# 0033 — PostgreSQL: large objects are in no dump (design)

Research: [0033 research](0033-large-objects-research.md).
**Waits for approval.** Nothing is implemented. Each decision has a
recommendation; where one was measured, the numbers are in the research.

## The rule

A native dump of the data holds every large object, with its number, content,
owner, privileges and comment, from the same snapshot as the rows. Where a dump
does not hold them, it says so. A restore creates each one whole or not at all,
and never changes one that is there.

## Overview

A native archive gets two entries per database, written after the tables:

| Entry | Content |
|---|---|
| `<db>/largeobjects.list` | a line of JSON for the whole (version, count, bytes, what an increment holds), then one per object, by oid: size, owner, privileges, comment |
| `<db>/largeobjects.data` | binary `COPY` rows of (oid, offset, bytes), by oid and offset |

The list alone is enough to check a restore before anything is changed. The
restore then reads the two side by side.

- **Dump:** two statements in the snapshot. Both are streamed from the server to
  the archive.
- **Restore:** transactions of at most 1,000 objects or 16 MiB, each with
  content, owner, privileges and comments. A larger object has a transaction of
  its own. Of objects that need an owner, a `GRANT` or a comment, at most 200 go
  into one: each takes up to 3 locks, and a small server has room for some
  2,000.
- One new flag, `--large-objects=all|none`, on `dbdr` and `dbdr restore`
  (decision 6).

A database that has large objects and no table gets an archive too, and such an
archive can be restored. Today it gets none and no message.

## Decisions

**1. Which formats hold them.**

- (a) *Recommended.* `native` only.
  - `--format=sql` has no rows of PostgreSQL. A schema file says that they are
    data and where they are (decision 13).
  - `portable` names them, as today. ClickHouse has nothing like them, and a
    restore into PostgreSQL has `native`. The message also names the columns of
    type `oid` and `lo` in the dump.
- (b) `portable` refuses a database that has them, unless `--large-objects=none`.
  Stricter, but it stops dumps that work today, for objects that are often left
  over from a deleted row.
- (c) `portable` holds them too, for a restore into PostgreSQL. A second format to
  write, read and test, about 400 lines more.

**2. How the content is stored.**

- (a) *Recommended.* The two entries above. The data is what `COPY` sends, as
  for tables, in pieces of at most 1 MiB.
  - **Memory** does not grow with the size or the number of objects: a dump holds
    one row, a restore one batch.
  - **No temporary file.** A table's range is spooled so that a failed fetch
    leaves nothing in the archive. Here a failure ends the snapshot, and with it
    the dump, or the run when `--resume` is used, which cuts the file back.
  - **Holes** in an object stay holes: a piece that is all zeros is left out,
    unless it is the last of its object. The content read back is the same.
- (b) One zip entry for each object. Easy to look at with `unzip`, but the zip
  directory is held in memory by the dump, its `--resume` state and the restore.
  With millions of objects that is gigabytes.
- (c) As (a), in several parts of some GB, so that `--resume` repeats less. See
  decision 9.

**3. How they are read.** No single way works for all logins that may read them.

- (a) *Recommended.* From `pg_largeobject` if the login may read it (superuser,
  `pg_read_all_data`), else with `lo_get`. The two differ in the text of the
  statement only and give the same rows to the rest of dbdr. The first is five
  times faster for small objects and slower for large ones. The statement runs
  with sorting off, so that the server uses the index and does not sort the
  content on its disk.
- (b) `lo_get` only. One statement, but a backup login with `pg_read_all_data` is
  refused, as in `pg_dump`.
- (c) `pg_largeobject` only. No managed service would work.

**4. Numbers.** They are kept: rows refer to them, also from `text` and `bigint`
columns, so nothing else is right. Any login may create an object with a given
number. If one is taken at the destination:

- (a) *Recommended.* The restore refuses before anything is loaded (exit 4), with
  the count and the first ten numbers. All numbers in the list are looked up,
  10,000 at a time. `--append` does not change this: it adds objects beside
  others, never onto one. If one is taken between the check and the load, the
  server refuses it, that transaction leaves nothing, and the restore stops.
- (b) Skip those with the same content, refuse the others. A second run would pass,
  but it has to read the destination, and it hides that the restore went into
  a database in use.
- (c) New numbers, and the columns changed. dbdr cannot know every column that
  holds one.

The server never gives out a number that is in use, so its counter needs no
change.

**5. Owner, privileges, comments.**

- (a) *Recommended.* In the archive, and applied by the restore in the
  transaction that creates the object. `pg_dump` has them with the data too.
  `--no-owner` and `--no-privileges` apply, and are then accepted without
  `--schema`. The roles are checked with those of the schema file before
  anything is changed, so a restore of the data alone can now be refused for a
  missing role; the message names the two flags. Security labels are named
  as left out, like those of other objects.
- (b) In the schema file, as `ALTER LARGE OBJECT`. It would name objects that are
  not there if the data is of another run, or is not restored.
- (c) All in one transaction at the end. It runs out of locks at about 13,000
  objects with default settings.

**6. Table filters, `--only`.** Which objects belong to which table is not
recorded, and guessing from `oid` columns misses those kept as `text`.

- (a) *Recommended.* As `pg_dump`:

  | | Large objects |
  |---|---|
  | `--only=data`, `--exclude-table` | in the dump |
  | `--include-table` | not in the dump, and named as left out, with the flag to have them |
  | `--only=schema` | not in the file, and named |

  `--large-objects=all` or `none` overrides the first two. The same holds for
  `dbdr restore`, which says when an archive has some that it does not load.
- (b) Always all of them. Simpler, but a dump of one small table could take
  terabytes.
- (c) Only those that a selected `oid` or `lo` column refers to. Smaller dumps, and
  the ones it misses are lost without a word.

**7. One moment with the rest.**

- (a) *Recommended.* Read on the connection that holds the snapshot, after the
  tables. In a dump that was resumed, which is not of one moment, a row written
  before the interruption may refer to an object that is deleted since; an
  object created later is there. The manifest marks such a dump already.
- (b) Before the tables. A resumed dump would then lack each object created in
  between.

**8. Increments.**

- (a) *Recommended.* As for tables of PostgreSQL: an increment holds all large
  objects, or none if nothing about them changed. A fingerprint in the manifest
  covers numbers, content, owners, privileges and comments. Of a chain, the last
  archive that holds them counts; if there are none any more, the increment
  says so. The cost: content is read once to compare, and one new object means
  all of them again.
- (b) Only new and changed objects. A real saving where documents are added daily.
  It needs a fingerprint for each object kept outside the manifest, and deletions
  in a chain. It can come later, with a format version of its own.
- (c) Always all. No fingerprint, about 60 lines less, but an increment is then
  never small.

If any archive of a chain holds large objects and a later one does not say what
became of them, the restore refuses.

**9. `--resume` and a lost connection.**

- (a) *Recommended.*
  - **Dump:** all large objects are one unit, like one table. One that was
    interrupted is read again from the start.
  - **Restore:** the state file says that the load has begun, which is only so
    after the check that none of the numbers was taken. From then on an object
    that is there is one that this restore has finished, since each comes whole
    or not at all. It is skipped if it has the size in the list; another size is
    a refusal. The rest is loaded.
  - **A connection lost** during a restore without `--resume` is handled the same
    way, `--fetch-retries` times. If the server was still storing the last
    transaction, creating its first object waits for that and then fails as
    taken; dbdr looks again and goes on.
  - Nothing is ever deleted at the destination.
- (b) Parts for the dump (decision 2 c). Worth it for terabytes over an unstable
  line. The state file and the archive both get more complicated.
- (c) All in one transaction. Nothing to resume, and terabytes to load again after
  a lost connection; and see 5 (c).

A restore without `--resume` that fails for another reason leaves the finished
objects, as it leaves finished tables. The next run refuses, and says to empty
the database.

**10. Manifest, checksums, `verify`.** The manifest gets, for each database,
`large_objects`: count, bytes, and with `--manifest-checksums` one checksum. It
does not have the numbers.

- (a) *Recommended.* dbdr computes the checksum: SHA-256 over number, size and
  content of each object, added up. During a dump that costs no second read.
  `dbdr verify` reads the content through the same code and compares, whatever
  way the login reads it. The cost: with checksums `verify` transfers all
  content. Without, it compares count and bytes. The counts of the two entries
  are compared at the end of a dump, and against the list after a restore.
- (b) By the server, as for tables. Little traffic, but the server has no
  function that hashes a value over 1 GB, so the sum would be over pages, with one
  statement for each way of reading, and a hole or a shorter page would have to
  count the same in both.

**11. `--dry-run`.**

- (a) *Recommended.* For a dump: count, size (`pg_table_size`, which every login
  may read), and that the login may read them all. For a restore: that no number
  is taken, and the roles.
- (b) Only name them. A dry run would pass and the dump be refused.

**12. Encryption and compression.**

- (a) *Recommended.* Nothing of their own: both entries go through the archive's
  writer as tables do. In an encrypted dump the checksum and the fingerprint are
  sealed or keyed by the rules for tables, and count and bytes are readable in
  the manifest, like row counts.
- (b) No compression for the content, since documents are often compressed already.
  Saves CPU time, but not all are.

**13. `--strict-schema`.**

- (a) *Recommended.* Large objects no longer fail it. They are data, and the native
  dump has them. A schema file alone still names them, as "rows, not in this
  file". The same was decided for rows of extensions (0032, decision 2).
- (b) They fail it as in v0.24.1. Then no database with one can use the flag,
  although nothing is lost.

**14. A login that may not do all of it.**

*Reading.*

- (a) *Recommended.* The dump refuses before it writes anything (exit 4): how
  many, the first ten numbers with their owners, and the ways out: a login with
  `pg_read_all_data` (PostgreSQL 14 and later), membership in the owners, or
  `--large-objects=none`. A table that cannot be read stops a dump too. **Some
  dumps that pass today will stop**, on managed services in particular; the
  release note has to say so. `lo_compat_privileges` counts as the right to
  read them.
- (b) Dump the readable ones and name the others. Dumps go on, with rows that
  point at nothing.

*Writing.* Creating needs no special right. An owner that the login is not a
member of is refused before anything is changed, with `--no-owner` as the way
out, as for the schema file.

**15. Format version.**

- (a) *Recommended.* An archive with large objects, and an increment on a base
  that had them, has **format version 7**. Any older dbdr refuses to restore it
  (tried). Its manifest has **`manifest_version` 2**, because older ones do not look at
  the format version in `verify` and `--base`: they said `verified`, and made an
  increment without the objects (tried). Dumps without large objects stay as they
  are, for every dbdr that reads them today. Version 7 implies the escaped names
  of version 5, so the test for these in `DumpNative` has to look at the names and
  no longer at the number.
- (b) Version 7 only. `verify` by an older dbdr says nothing about them.

**16. PostgreSQL 12 to 18.**

- (a) *Recommended.* Only functions that all of them have. The rights are worked
  out from the catalogs, not with `has_largeobject_privilege` (18). A number
  taken is known by its code, 23505. Tested on 17 and 18, as everything else;
  the older ones by hand if images are at hand.
- (b) Add 12 to CI for this. Good, but a decision about the whole suite.

## Also

- `dbdr restore` names what the manifest lists as left out,
  if it is there. Older dumps have no large objects, and the person who restores
  one should learn it then.
- README ("Known limitations", `--include-table`, `--strict-schema`, increments),
  Volume I appendix A, Volume II chapter 1, `--help`.
- Release note: who is affected, how to see it, that dumps have to be taken again,
  and that a dump may now be refused (14).
- If the design is approved and not in the next release: the two silent cases of
  the research (a database without tables, `--dry-run`) are about 20 lines and
  should not wait.

## Tests

They are written first.

**Unit**

- The list: written and read back, with a comment in several lines, a role name
  with quotes, an object without content; a truncated one and one of a newer
  version are refused.
- The rows: a piece cut anywhere, offsets that go back, an object that is not in
  the list, one shorter or longer than the list says.
- Batches: 1,000 objects, 200 with an owner, 16 MiB, one object over the limit, none at all.
- Pieces of zeros: in the middle, at the end, the whole object.
- The checksum is the same for pieces of 2 kB and of 1 MiB, and with a hole.
- Statements for owner, privileges, comment, with and without the two flags.
- Which objects a run takes, for each combination of decision 6.
- Versions: 7 and 2 only with large objects, 1 without; increments; escaped
  names together with 7; `Base.TakesEscapedNames`.
- Chains: held, unchanged, all gone, not said.

**Integration**, case `pg-large-objects`, on 17.10 and 18:

- The database of the research and an empty object, one of 5 MiB of random bytes,
  one with a hole. Dump, restore, compare number, SHA-256, owner, privileges,
  comment. `pg_dump` of both must be the same. `verify`.
- Plain, `--compress=zip`, `--encrypt-to`; to object storage.
- A database without tables.
- Another session overwrites one and deletes one while the dump runs.
- A number is taken: refused, with and without `--append`, nothing changed.
- Logins: `pg_read_all_data`; one that may read only some: exit 4 and no file;
  `lo_compat_privileges`; a restore by a login that is no superuser, with
  `--no-owner`; a missing role.
- `--include-table`, `--exclude-table`, `--large-objects`, on both commands.
- `--resume`: a dump killed in the objects; a restore killed between two batches
  and within one, with one object changed in between. Every object is there
  once.
- The fault proxy cuts the connection in a batch, and after its `COMMIT`.
- Increments: unchanged, one added, only an owner changed, all deleted.
- 20,000 objects with owner, privileges and comment, default
  `max_locks_per_transaction`.
- 200,000 small ones and one of 1 GiB with memory limited, as in
  `ch-native-memory`.
- `--dry-run` of dump and restore, `--strict-schema`, portable names them.
- A changed byte at the destination: `verify` exits 7.
- An older dbdr (`IT_OLD_DBDR`) refuses `restore`, `verify` and `--base`.

`pg-reported` changes: it expects `--strict-schema` to fail on a large object.

**By hand**

1. An application that stores documents as large objects: dump, restore, open
   some.
2. A managed service, as its administrator, both ways.
3. Kill a restore with Ctrl-C, run it again.
4. An object of 100 GiB or more: time, memory, disk.
5. PostgreSQL 12.

**Cannot be tested automatically**: 4 TB. The offset is a 64-bit number
everywhere, and an object with a byte near 4 TB and a hole before it checks the
arithmetic, not the time. By the speed measured, 4 TB takes about five hours to
load, and a lost connection starts that object again. A managed service has no
image; the logins above come close.

## Size

About 1,050 lines of Go, 450 of unit tests, 250 of the integration script and 120
of documentation. Most is in a new file for reading, writing and loading them;
the rest is in the restore, `verify`, the manifest, increments and the dry run.
