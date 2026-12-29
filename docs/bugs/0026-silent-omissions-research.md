# 0026 — Dumps that leave something out, or change it, without a word (research)

Researched on 2026-12-29 with dbdr built from `8cde15d`, against ClickHouse
26.10.40.7 and PostgreSQL 17.10. Line numbers are of that commit. No issue
is open yet. The proposed fix is in the
[0026 design](0026-silent-omissions-design.md).

## Summary

Started from two entries of "Known limitations" in the README, a limit of
[bug 0021](0021-portable-schema-names-design.md) and a wrong sentence about
`checksums.txt`. Three of the four are worse than they are described.

| # | Fault | Confirmed | Severity |
|---|---|---|---|
| 1 | ClickHouse, `--format=sql`: values are written wrongly | yes, but not as the README says: named tuples do not swap, they **cannot be loaded**. Other types **are changed silently** | high |
| 2 | PostgreSQL: a schema dump leaves things out without saying so | yes, and the list is longer: also **large objects** and the **state of sequences** | high |
| 3 | PostgreSQL: `"a.b".c` and `a."b.c"` are taken for one table | yes, in the whole program and not only in `--resume`: **a native dump loses one of them and exits 0** | high if met, rare |
| 4 | `checksums.txt` cannot be checked after `build.sh --archive` | yes | low, documentation |
| 5 | Other findings | see the end | mixed |

## 1. ClickHouse, `--format=sql`: values

### Root cause

A row is scanned into Go values and written back as text from the Go type
alone (`formatValue`, `internal/dumper/clickhouse/format.go:19`, called at
`data.go:238` and `:395`). The ClickHouse type is not looked at, and a type
the function does not know is written with Go's `%v` (`:95`, `:100`).

- **Named tuple:** scanned as a Go map and written as a map,
  `{'a':20,'b':10}` (`:77`). The keys are sorted, so the text is the same
  on every run, but it is not a tuple.
- **Text:** `quoteString` goes through the string by character (`:107`).
  Every byte that is not valid UTF-8 becomes U+FFFD.

### Named tuples

`Tuple(b Int32, a Int32)` holding `(10,20)` was dumped as
`{'a':20,'b':10}`, exit 0. The server refuses it:

    Cannot parse expression of type Tuple(b Int32, a Int32) here: {'a':20,'b':10}

The same happened with elements in alphabetical order, one element, nested
tuples, tuples in `Array` and in `Map`, `Nullable` elements, and elements
named `` `z z` ``, `` `a'b` `` and `` `10` ``: 11 tables, 11 refusals. No
values were swapped. The dump is not lost, since the names are in the text,
but it has to be edited by hand. Unnamed tuples and `Nested` are correct.

| Format | Named tuple |
|---|---|
| `sql` | dump exits 0; the load is refused |
| `native` | correct, all 14 tables |
| `portable` | the dump fails, exit 1: `expected a string-like value, got map[string]interface {}`. Unnamed tuples too |

### Other types

One table for each of 48 types, dumped as SQL, loaded into a second server
and compared. **Changed, with exit 0 for the dump and the load:**

| Type | Source | After the load |
|---|---|---|
| `String` that is not UTF-8 (a hash, compressed data) | `FF00FE41C3` | each of `FF`, `FE`, `C3` is now `EFBFBD` |
| The same in `Array(String)` and `Map` | `FF41` | `EFBFBD41` |
| `Time`, `Time64(3)` | `12:34:56` | `999:59:59` |
| `Variant(Int32, String)`, also in `Array` | `5` | the text `{5 Int32}` |
| `Dynamic`, also in `Array` | `5` | the text `{5 String}` |
| `Map` with a key twice | `{'a':1,'a':2}` | `{'a':2}` |
| `Map`, order of keys | `{'b':1,'a':2}` | `{'a':2,'b':1}` |
| `DateTime('Europe/Berlin')` in the hour the clocks go back | 1761442200 | 1761438600, an hour earlier |
| `DateTime` without a zone, destination in another time zone (UTC to Asia/Kolkata) | 1767323045 | 1767303245, 5.5 hours earlier |

**Dump exits 0, load refused:** `Int128`, `UInt256`, `Array(Int128)`,
`Array(UInt8)`, `FixedString` that is not UTF-8, `Interval`, `JSON`, `Point`,
`Ring`, `Polygon`. A `JSON` column with an array is written with memory
addresses instead of values, so **that content is not in the dump at all.**

**Dump refused:** `AggregateFunction`, exit 1. That one is safe.

All of these are correct with `--format=native`.

### Affected, and severity

Every `--format=sql` dump of ClickHouse with one of these types. `sql` is
the default format. The most common case is binary data in a `String`: it is
destroyed in the dump, and nothing says so. **High.** Existing dumps with
such columns should be taken again with `--format=native`.

### PostgreSQL composite types

No similar fault. `--format=sql` writes no PostgreSQL rows. `native` is the
server's own binary form. `portable` writes a composite as the server's
text, `(10,20)`, in order, into a `text` column, with a warning.

## 2. PostgreSQL: what a schema dump leaves out without saying so

### Root cause

What is left out is found by a fixed list of queries (`leftOutQuery`,
`internal/dumper/postgres/leftout.go:28`). A kind that is not in the list is
not mentioned. Properties of a table or column are written by
`createTableStatement` and `columnDDL` (`ddl.go`), and no code compares what
the catalog holds with what they write.

### Reproduction

A database with one of each was dumped, restored, and the catalogs compared.
The dump named a collation and a rule, and nothing else below.
`dbdr verify` of the restored database said `verified`.

| Kind | After the restore | Consequence |
|---|---|---|
| **Column collation** | `COLLATE "C"` and a case-insensitive collation are both `default` | sort order changes. A `UNIQUE` column that refused `ABC` beside `Abc` **accepts it** |
| `COMMENT ON`, 7 objects and the database | none | documentation lost. Comments on columns are read (`introspect.go:191`) and not written |
| `UNLOGGED` | an ordinary table | safe, but slower to write |
| Tablespace | the default one | disk layout |
| Subscription | none | replication has to be set up again |
| Security labels | not tried: needs a label provider | access rules of e.g. SELinux |
| **Large objects** | **none**; the column with their OIDs is kept | **data loss**. `pg_dump` includes them |
| **Counter of a sequence** never used since `RESTART` or `setval(.., false)` | starts again from the beginning | see below |
| **Options of an identity column** | `START 1000 INCREMENT 10 MAXVALUE 5000 CYCLE` became `1, 1, 2147483647, no cycle` | wrong numbers |
| Default of a view's column | none | an `INSERT` through the view stores NULL |
| `REPLICA IDENTITY` | `DEFAULT` | logical replication refuses updates |
| `CACHE` of a `serial`, `CLUSTER ON`, `SET STORAGE`, `SET COMPRESSION`, `SET STATISTICS` | defaults | performance |
| Text search configurations and dictionaries, operator classes, procedural languages | none | an index or function that needs one fails |
| Settings of the database (`ALTER DATABASE .. SET`) | none | `pg_dump` writes these only with `--create` |

### Sequences

dbdr reads `pg_sequences.last_value` (`introspect.go:390`, `:495`,
`objects.go:592`). That is NULL in two cases which it cannot tell apart from
"new":

- The sequence was set and not used since, as after `ALTER TABLE .. ALTER id
  RESTART WITH 101`, the usual step after a bulk load. A table with rows 1
  to 100 gave 101 as the next number at the source and **2** after the
  restore: every insert fails on the primary key until the counter has
  passed 100. On a table without a key it gives duplicates.
- **The login may not read the sequence.** With `SELECT` on the tables only,
  the dump of a `serial` at 50 wrote `setval(.., 1, true)`, exit 0, no note.

`ddl.go` and `introspect.go:522` write 1 or the start value in that case.

### `--strict-schema`

It passes today: a database with a large object, a tablespace, a
subscription, a comment, a column collation, a text search configuration and a
restarted sequence gave exit 0 and no note. Its promise is that such a run
fails. **High**, for large objects, sequences and collations.

## 3. PostgreSQL: `"a.b".c` and `a."b.c"`

### Root cause

A table is identified by `schema + "." + name` (`entity.key`,
`entity.go:128`, and `relRef.key`, `:206`) in every map of the introspection
and in the name of the archive entry (`native.go:141`). Both tables have the
key `a.b.c`. Going back, `splitTableName` (`native.go:596`) cuts at the
first dot. The state of `--resume` puts the database in front with a `/`
(`resume/dump.go:114`).

### Runs

| Source | native | portable |
|---|---|---|
| `"a.b".c` 10 rows **and** `a."b.c"` 15 rows | **dump exits 0 and holds one of the two**; the manifest lists one table, 10 rows. The restore fails, exit 1: the schema file has `"a.b"."c"` twice, with the columns of both | the dump fails, exit 1 |
| `"a.b".c` alone | dump exits 0, **restore fails**, exit 1: `relation "a.b.c" does not exist` | correct |
| `a."b.c"` alone | correct | correct |

Tables of 3,000 rows, and `--resume` for the dump and the restore, gave the
same results.

So the shared key in the `--resume` state is **confirmed in the code but
cannot be reached** by such a pair: the dump has gone wrong before. It
becomes reachable once the introspection is right, so both have to be fixed.

### The state's own separator can be reached

`--database=a,a/b` with the table `"b/c".t` in `a` and `c.t` in `a/b`: both
are `a/b/c.t` in the state.

| | without `--resume` | with `--resume` |
|---|---|---|
| native | 10 and 20 rows | **exit 0, the 20 rows of the second are missing**; `verify` says `verified` |
| portable | 10 and 20 rows | **exit 0, the same loss** |

No interruption is needed. It happens if the two tables have the same
columns. ClickHouse refuses in the same case, exit 4, because its record of
a table includes the statement that creates it.

**Severity:** rows are lost with exit 0, but such names are rare. A schema
with a dot in its name and `--format=native` is the likeliest case, and it
gives a dump that cannot be restored.

## 4. `checksums.txt`

The README says that every run of `scripts/build.sh` writes a
`dist/checksums.txt` that `shasum -a 256 -c` verifies. Run:

- `--local`: `OK`, exit 0.
- `--local --archive`: `No such file or directory`, exit 1. The script has
  packed and deleted the binary. After unpacking the archive: `OK`.

The script does what the release needs: `release.yml` uses the file for the
binaries inside the archives and makes `SHA256SUMS` for the archives.
"Releasing" in the same README has it right. **Only the sentence is wrong.**

## 5. Other findings

Seen on the way, not searched for to the end. None is part of the faults
above unless the design says so.

**Values changed with exit 0 and no warning, `--format=portable`:**

| Value | After the restore |
|---|---|
| PostgreSQL `date` **`9999-12-31`**, often used for "no end" | `1816-03-29` in PostgreSQL, `1995-09-04` in ClickHouse |
| `date` `0044-03-15 BC` | `1710-11-11` |
| `timestamp` `1500-01-02 03:04:05` | `2084-07-22 02:38:38.709551` |
| ClickHouse `Date32` `1925-05-06`, to ClickHouse | `2104-10-10`, in a `Date` |
| ClickHouse `DateTime64` `1925-05-06 01:02:03.004` | `2061-06-11 07:30:19` |
| `DateTime64(3)` and `(6)`, PostgreSQL `timestamp`, to ClickHouse | the fraction of the second is cut off |
| PostgreSQL `int[]` `{{1,2},{3,4}}` | `{1,2,3,4}` |

A date is stored as nanoseconds in 64 bits (`internal/portable/convert.go:92`
and `:111`), which holds the years 1678 to 2262 and wraps around outside
them; `Date` and `DateTime` at the destination are narrower still. **High:**
a dump with `9999-12-31` in it is wrong and cannot be repaired.

**Dumps that exit 0 and cannot be restored (the restore says so):**

- PostgreSQL to PostgreSQL, portable: any `bytea` column, `unable to encode
  .. into binary format for bytea`. Into ClickHouse it is correct.
- PostgreSQL, schema and native data: a `CHECK` constraint that is `NOT
  VALID` over rows that break it. It is written inside `CREATE TABLE`, so it
  applies to the rows that are loaded. `pg_dump` adds it afterwards.

**By nature, but not documented:** a ClickHouse `MATERIALIZED` column is not
in a `sql` or `native` dump and is computed again on the load. A column
`MATERIALIZED now64(6)` or `rand64()` had other values afterwards.

**Harmless:** a table created `OF` a type comes back as an ordinary table
with the same columns.

## What a user can do now

- ClickHouse: `--format=native`. It was correct for every type tried.
- PostgreSQL: keep a `pg_dump --schema-only` beside the dump, and dump large
  objects with `pg_dump`. After a restore, compare each sequence with the
  highest value in its column.
- Rename a schema that has a dot in its name, or use `--format=portable`.
- Portable: do not use it for dates outside 1970 to 2105.
