# Chapter 8 — Moving Between Engines

The portable format is what lets `dbdr` move a database from ClickHouse
to Postgres or back. The move itself is two commands. Doing it safely
takes a plan, because the two engines don't mean the same things by
their schemas. This chapter is that plan.

## Before you start

Read the source schema and answer five questions:

1. **Which objects won't come across?** Views, materialized views,
   sequences, constraints other than the sort key, and most defaults
   ([Chapter 1](01-choosing-a-format.md)). Make a list, and decide how
   each will be recreated.
2. **Which types will change?** Look them up in the mapping table in
   Volume I, Appendix A.11. The ones to watch:

   | From | To | What changes |
   |---|---|---|
   | ClickHouse `UInt64` | Postgres `numeric(20,0)` | arithmetic is slower; the type comes back as `UInt64` on a later dump, through the origin marker |
   | ClickHouse `UInt32` | Postgres `bigint` | wider |
   | ClickHouse `Enum8/16` | `text` | the labels survive, the codes and the allowed-value check don't |
   | ClickHouse `IPv4/6`, `JSON` | `text`, then `String` on the way back | the value survives, the type doesn't |
   | Postgres `numeric` with no precision | ClickHouse `String` | every digit is kept, but it is text; choose a `Decimal` afterwards if you know the range |
   | Postgres `json`/`jsonb`, `inet` | ClickHouse `String` | the value survives, the type doesn't |
   | Postgres `date`, `timestamp`, `timestamptz` | ClickHouse `Date32`, `DateTime64(6, 'UTC')` | the instant is kept and displayed in UTC. A time outside 1677 to 2262, or `infinity`, **ends the load**: see below |
   | ClickHouse `DateTime64(7)` to `(9)` | Postgres `timestamp` | the digits after the 6th are cut off, with a warning |
   | Postgres array that is NULL | ClickHouse empty array | with a warning and the number of rows |
   | Postgres `serial` default | none | `nextval(...)` is dropped with a warning |
   | anything unrecognized | `string` | with a warning; read the warnings |

3. **Was a portable file written by a version older than v0.5.1, from a
   ClickHouse server east of UTC?** Those versions shifted every `Date`
   back one day (issue #5, fixed in v0.5.1). New dumps are correct on
   any server timezone, but an old `.dbdata` file still holds the
   shifted dates, and nothing in the file says so. Check
   `SELECT timezone()` on the source. If it is east of UTC, dump again
   with a current version rather than restoring an old file, and check
   every date column afterwards ([Chapter 6](06-proving-a-restore.md)).
   Versions up to v0.23.1 also changed `timestamp`s outside 1677 to 2262,
   and made PostgreSQL arrays of arrays flat. If you have such values, dump
   again. (Dates outside that range are restored right, from old files too.)
4. **What will the destination's sort key or index be?** From
   ClickHouse, the `ORDER BY` becomes a plain index on Postgres, never a
   primary key, because ClickHouse doesn't guarantee uniqueness. From
   Postgres, the primary key becomes ClickHouse's `ORDER BY`. A
   Postgres table with no primary key gets `ORDER BY` its first column,
   which is rarely what you want. Decide beforehand.
5. **Are there tables with the same name in two Postgres schemas?**
   ClickHouse has no schemas, and a table keeps only its own name there,
   so `dbdr` refuses such a restore with exit status 4. Give each schema a
   database of its own, from the one dump:
   `dbdr restore ... --include-table='audit.*' -db=shop_audit`.

## The move

```bash
# 1. Dump, as the read-only user
dbdr -db=shop -un=dumper --only=schema -fmt=portable -o=shop.dbschema
dbdr -db=shop -un=dumper --only=data   -fmt=portable -o=shop.dbdata

# 2. Read the warnings in what was printed, and the schema you're about to apply
jq '.Tables[] | {Name, OrderKey, cols: [.Columns[] | "\(.Name):\(.Type.Kind)"]}' shop.dbschema

# 3. Restore, as the restoring user, into a fresh database
dbdr restore -e=postgres -un=restorer -db=shop_new -s=shop.dbschema -d=shop.dbdata

# 4. Recreate what the portable format doesn't carry (views, constraints, sequences)
psql -d shop_new -f post-restore.sql

# 5. Prove it (Chapter 6), then switch traffic
```

Step 2 is where you can still change your mind cheaply. The `.dbschema`
file is plain JSON. You *can* edit a type or a key there before
restoring, but if you do, keep the edit in version control next to the
`post-restore.sql`, so the move can be repeated.

**If the load stops at a date or time,** ClickHouse has no value for it, or
`dbdr` cannot send it. `9999-12-31 23:59:59` is a common one, for "no end".
The message has the column, the value and a statement. Restore the schema
alone into a new database, run the statement there, and load the rows:

```bash
dbdr restore -un=restorer -db=shop_new -s=shop.dbschema
clickhouse-client -q 'ALTER TABLE `shop_new`.`price` MODIFY COLUMN `until` Nullable(String)'
dbdr restore -un=restorer -db=shop_new -d=shop.dbdata
```

The column then holds text, as Postgres writes it. A column of the sorting
key cannot be altered; create that table by hand before the load.

## After the move

- **Postgres destination:** run `ANALYZE`, recreate foreign keys and
  unique constraints, and if ids will keep growing, create sequences
  and `setval` them past the restored maximum. The portable format
  restores rows, not sequences.
- **ClickHouse destination:** check every table's `ORDER BY` with
  `SHOW CREATE TABLE`, and look for `SETTINGS allow_nullable_key = 1`,
  which `dbdr` adds when a key column had to become nullable. Such a
  key works, but it usually means a default was dropped and the column
  should be fixed.
- **Both:** keep the `.dbschema` and `.dbdata` files, encrypted
  ([Chapter 3](03-protecting-dump-files.md)), until the old database is
  retired. They are your way back.

## Round trips

A table that goes ClickHouse → Postgres → ClickHouse comes back with
its original types, thanks to the origin markers `dbdr` writes into
column comments: `dbdr:origin={"Kind":"uint","Width":64}`. Don't strip
those comments from the intermediate database if you might ever move
back. They are also harmless to leave in place for good.

## Exercises

**Exercise 8-1.** Plan the move of one real database from one engine to
the other. Write the four answers from "Before you start" and the
`post-restore.sql`, without running anything.

**Exercise 8-2.** Move `shop` from Postgres to ClickHouse. Which
warnings does `dbdr` print, and what does the ClickHouse `orders` table
use as its `ORDER BY`?

**Exercise 8-3.** Take `shop` from ClickHouse to Postgres and back to
ClickHouse. Compare the final `SHOW CREATE TABLE shop.orders` with the
original, and explain every difference.
