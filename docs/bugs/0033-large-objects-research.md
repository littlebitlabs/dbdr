# 0033 — PostgreSQL: large objects are in no dump (research)

Found on 2026-12-29 while [0026](0026-silent-omissions-research.md) was
researched. Since then dbdr names them; it still does not dump them. Reproduced
the same day with v0.23.2 and with the state of the coming v0.24.1 (`9172b04`),
against PostgreSQL 17.10 and 18. Line numbers are of that commit. No issue is
open yet. The fix is proposed in the [0033 design](0033-large-objects-design.md).

## Symptom

A large object is a file inside the database, up to 4 TB, stored in
`pg_largeobject` and found by its number (oid). An application keeps that
number in a column of its own table.

**A dump has the column and not the content.** After a restore every such number
points at nothing.

```
shop=# SELECT * FROM document;          -- after the restore
 1 | contract | 16401
 2 | scan     | 16402
shop=# SELECT count(*) FROM pg_largeobject_metadata;
 0
shop=# SELECT lo_get(body) FROM document WHERE id = 1;
ERROR:  large object 16401 does not exist
```

## Reproduction

A database with two tables. `document.body` is an `oid`; `note.body` holds the
number as `text`, as some libraries store it. Three large objects, one with an
owner, a `GRANT` and a comment. Dump with `--format=native --only=data
--schema-output=..  --manifest-checksums`, restore into an empty server, `dbdr
verify`.

| Step | v0.23.2 | v0.24.1 |
|---|---|---|
| Dump | exit 0, no word about them | exit 0, `large object (3)` on the terminal, in the schema file's header and in the manifest |
| `--only=schema --strict-schema` | exit 0, no word about them | exit 4, names them |
| Restore | exit 0 | exit 0, no word about them |
| `dbdr verify` with checksums | `verified`, exit 0 | `note shop: not in the dump: large object (3)`, then `verified`, exit 0 |
| Large objects at the destination | 0 of 3 | 0 of 3 |

`pg_dump` has all three, with owner, `GRANT` and comment, also with
`--data-only` and `-T`. It leaves them out with `--schema-only` and `-t`.

## Cause

No code reads them. A native dump goes through the tables that `introspect`
returns (`internal/dumper/postgres/native.go:84`), which has no system table. A
portable dump does the same (`xportable.go:144`). `largeObjects`
(`leftout.go:201`) counts them for the message, and that is all.

`--format=sql` has no rows of PostgreSQL at all, so there it is only a schema
file.

## Where it is still silent

v0.24.1 names them, with two gaps:

1. **A database that has large objects and no table.** `DumpNative` returns at
   `native.go:99`, before `reportLargeObjects` at `:108`. The dump says `0
   table(s)`, exits 0, writes no archive, and the manifest has no `left_out`.
2. **`--dry-run`.** `PreflightDump` (`preflight.go:51`) does not look at them. It
   says `dry run passed`.

A dump that is restored later does not remind of it: `dbdr restore` prints
nothing about what the manifest lists as left out.

## A dangling number may come to life

The server gives out oids from one counter. When it reaches a number that a
restored row holds, and an application creates a large object, the new object
gets that number, since it is free. Tried on both versions: with a "dangling" oid
20 above the counter, one of the next 40 calls of `lo_create(0)` returned it. The
old row then shows **another record's content**, without an error. How soon
depends on how far the two servers' counters are apart.

## Severity and who is affected

**High**: data loss, found when a document is opened after a restore. With v0.23.2
and older nothing says so. With v0.24.1 it is said at the dump.

Affected is every PostgreSQL database that uses large objects:

- applications that call `lo_import`, `lo_create`, `lo_from_bytea`, or the large
  object functions of a driver;
- Java applications whose `@Lob` fields are mapped to large objects;
- tables with the type `lo` of the extension of that name.

`bytea` columns are not affected.

To see whether a database has any:

```sql
SELECT count(*), pg_size_pretty(pg_table_size('pg_largeobject')) FROM pg_largeobject_metadata;
```

## What the server allows

Tried on 17.10 and 18, for the design. Both behaved the same except where
noted.

**Reading**

| Login | `lo_get` | `SELECT` on `pg_largeobject` |
|---|---|---|
| superuser | all | all |
| member of `pg_read_all_data`, as backup logins often are | **refused** | all |
| owner of the object, member of the owner, or `SELECT` granted | that object | refused |
| any, with `lo_compat_privileges = on` for the database (only a superuser can set it) | all | refused |

- `pg_dump` 17 as a member of `pg_read_all_data` fails: `could not open large
  object 100: permission denied`.
- `pg_largeobject_metadata` (oid, owner, privileges) and
  `pg_table_size('pg_largeobject')` can be read by every login.
- The rights can be worked out from `aclexplode` and `pg_has_role`. For four
  logins and 100,057 objects the result was that of `has_largeobject_privilege`,
  which only 18 has.
- In a `REPEATABLE READ, READ ONLY` transaction `lo_get`, `lo_open` and
  `lo_lseek64` work, and show the snapshot: content that was overwritten and an
  object that was deleted by another session were read as before, and so was
  the old owner.

**Writing**

- **Any login may create a large object with a number of its choice**, by
  `lo_create(oid)` or `lo_from_bytea(oid, bytea)`; also numbers below 16384.
- If the number is taken: SQLSTATE 23505, for both.
- If another open transaction has just created it, the call waits, and then fails
  or succeeds by how that transaction ends.
- `ALTER LARGE OBJECT .. OWNER TO` needs membership in the new owner.
- A connection cut in the middle of a transaction leaves nothing behind.

**Locks**

Creating 5,000 objects in one transaction took 3 locks. Changing the owner takes
one lock for each object, a comment one more, and on 18 a `GRANT` one more.
With the default settings **one transaction ran out of shared memory after 12,955
owner changes (17.10) and 14,907 (18)**.

**Speed and size**

Containers with 1.5 CPUs, on a machine that was also running other tests, with
content that compresses well. These are for comparing the ways, not a promise.

| | 100,000 of 1 kB | one of 512 MiB |
|---|---|---|
| read with `lo_get`, 1 MiB at a time, by `COPY` | 0.27 to 0.29 s | 0.12 to 0.13 s |
| read from `pg_largeobject`, by `COPY` | 0.05 to 0.06 s | 0.32 to 0.33 s |
| write, 1,000 objects per transaction | 1.6 s | 2.1 to 2.2 s |
| the same, with owner, `GRANT` and comment for each | 4.1 s | |
| write, 100 objects per transaction | 3.2 s | |

The program that wrote them, a prototype, used 25 MiB of memory for the small
ones and 109 MiB for the large one, which it sent 16 MiB at a time.

An object may have holes. One with 5 bytes at the start and 3 at 1 TiB is two
rows of `pg_largeobject`. Read with `lo_get` it is 1 TiB of zeros: 4 GiB took
0.6 s.

**Older versions of dbdr**

| File | v0.23.2 and v0.24.1 |
|---|---|
| Archive with format version 7 | restore refuses, "Nothing was changed" |
| Archive with an entry they do not know, version 1 | restored, exit 0, **nothing said about the entry** |
| Manifest with a field they do not know, format version 7 | `verify`: `verified`. `--base`: an increment is made |
| The same with `manifest_version` 2 | both refuse, exit 6 |

So the format version alone does not stop `verify` and `--base`.

## Not tried

- PostgreSQL 12 to 16: no image at hand. `lo_get`, `lo_put` and `lo_from_bytea`
  are documented since 9.4, `sha256` since 11.
- A managed service.
- An object of several TB.

## What a user can do now

Take the large objects with `pg_dump`, beside the dump of dbdr (tried on 17.10).
The two are of different moments unless nothing writes in between.

```
pg_dump -Fc --data-only --large-objects --exclude-table='*.*' -f lo.dump shop
pg_restore -d shop lo.dump
```

(`--blobs` before version 16. The login has to be able to read each of them.)
