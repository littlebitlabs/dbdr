# 0020 — A portable restore does not notice a missing data file (research)

Issue: [#45](https://github.com/littlebitlabs/dbdr/issues/45). Found on
2026-12-29 by reading the code while encryption (#28) was added, and
reproduced the same day with dbdr built from `89341d3` against
ClickHouse 26.10.40.7 and PostgreSQL 17.10. Line numbers below are of
that commit.

## Symptom

A portable data dump can be several files: the grouped file
`<base>.dbdata`, and one `<base>_<table>.dbdata` for each table with more
rows than `--fetch-batch-size`. If one of them is lost, for example in a
copy that stopped early:

- `dbdr restore` creates every table, loads the files it finds, and
  exits 0. The table whose file is missing stays empty.
- If the grouped file is the missing one, every table in it stays empty.
- stderr says `loading portable data (2 file(s))`, which is true, and
  nothing else. `--result-json` has `"outcome": "ok"`; the table is not
  in its list.
- `--dry-run` passes.
- `dbdr verify` reports the file as missing and exits 7, before a restore
  from the files alone, and after one from the row counts too.

## Root cause

The restore finds the files by name and has no list to compare the
result with.

- `discoverPortableDataFiles` (`cmd/dbdr/restore.go:759`) keeps a path
  only if `os.Stat` succeeds, and drops it without a word otherwise: the
  grouped file at its first `os.Stat`, each table's own file at `:774`.
  Without `--schema` it takes whatever matches `<base>_*.dbdata`
  (`:781`), so a missing file is one match fewer.
- Its callers cannot tell. `restorePortableData` (`:716`) fails only when
  it got no file at all (`:720`). `checkFormatVersions` (`:644`) and the
  dry run (`cmd/dbdr/dryrun.go:212`) check the files they were given.
- After the load, nothing compares the tables that were loaded with the
  tables of the schema file.
- The manifest lists every file of the dump, but a restore never opens
  it. The one use of it is the source server's version in a dry run
  (`cmd/dbdr/dryrun.go:259`).

The information needed is there. The dump writes a section for every
table it holds, also for an empty one (`WriteTable`,
`internal/dumper/clickhouse/xportable.go:323` and
`internal/dumper/postgres/xportable.go:266`), so a table of the schema
with no section in any file is never "just an empty table". It is a table
whose file is missing, or one the data dump was told to leave out.

## Reproduction

`shop` holds `small` (10 rows), `nothing` (0), `orders` (3000) and
`events` (3000).

```
dbdr -db=shop --only=data -fmt=portable --fetch-batch-size=1000 \
  --schema-output=shop.dbschema -o=shop.dbdata ...
```

writes `shop.dbdata`, `shop_orders.dbdata`, `shop_events.dbdata`,
`shop.dbschema` and `shop.dbdata.manifest.json`. One file is removed and
the rest restored into a new database, with the manifest beside them.
"Without `--schema`" means the tables were created by an earlier
`restore --schema`.

| Missing file | `--schema` | Dry run | Restore | Rows: small, nothing, orders, events | `verify` (files) |
|---|---|---|---|---|---|
| none | with, without | 0 | 0 | 10, 0, 3000, 3000 | 0 |
| `shop_orders.dbdata` | with, without | 0 | **0** | 10, 0, **0**, 3000 | 7 |
| `shop.dbdata` | with, without | 0 | **0** | **0**, 0, 3000, 3000 | 7 |

The numbers in the exit columns are exit statuses. Each row gave the same
result for all of: ClickHouse to ClickHouse and PostgreSQL to PostgreSQL,
plain and encrypted (`.enc`). That is 24 runs.

Further cases, on ClickHouse unless noted:

| Case | Result |
|---|---|
| `shop_orders.dbdata` missing, no manifest beside the dump | exit 0, `orders` empty |
| The same, ClickHouse dump into PostgreSQL | exit 0, `orders` empty |
| Encrypted dump, `shop_orders.dbdata.enc` replaced by a plain `shop_orders.dbdata` | exit 0, `orders` empty; the plain file is not looked at and not mentioned |
| `--include-table=orders`, its file missing | exit 4: "no table in shop.dbdata matches orders". With `--schema` the empty table has been created by then |
| Every data file missing | exit 1, "no portable data file found", after the tables were created |
| `shop_orders.dbdata` cut short | exit 6, "unexpected EOF"; this is noticed |

## The same cause, the other way round

Finding files by name also takes files that are not part of the dump:

- **A file left from an earlier dump.** A first dump writes
  `shop_orders.dbdata`. A second one to the same `--output` puts `orders`
  in the grouped file (here because `--fetch-batch-size` was raised; a
  table that lost rows does the same). It does not remove the first
  one's file. The restore loads both: `orders` and `events` got 6000 rows
  each, exit 0. `dbdr verify` of the files says `verified`, because every
  file in the manifest is as recorded; only `verify` against the restored
  database finds it.
- **A neighbour's file**, without `--schema`. `shop_eu.dbdata`, a dump of
  the database `shop_eu` in the same directory, matches `shop_*.dbdata`.
  Its 5 `orders` rows were loaded into the copy of `shop`: 3005 rows,
  exit 0. One run of `-db=shop,shop_eu -o=d.dbdata` writes `d_shop.dbdata`
  and `d_shop_eu.dbdata`, so dbdr itself produces such neighbours. The
  book (Volume I, chapter 7) calls the search without a schema "a best
  guess".

## What is affected

- Restores of a portable dump, into either engine, in every release since
  v0.3.0, which introduced the per-table files. Only `89341d3` was run;
  the search is unchanged in kind since then.
- The tables at risk are the large ones, which have their own files, and
  all the small ones together if the grouped file is lost.
- Not affected: native archives, which are one file whose index is at its
  end, and SQL dumps, which `dbdr restore` does not load.
- For an encrypted dump, a restore promises that a file that was altered
  or cut short ends it. A file that was removed does not.

## Severity

High. A restore that lost a whole table reports success, by exit status
and in the JSON result, and the dry run meant to find problems first
passes. The cause is ordinary: a dump of many files that has to be moved
between networks, which is what the portable format is for. It is not
rated higher because the files that are left are intact, and because
`dbdr verify` finds the missing file if it is run. The manifest it needs
exists since v0.14.1; older dumps have none.

## Seen on the way, not part of this bug

A PostgreSQL portable dump names a table's section and file by the table
alone, without its schema (`internal/dumper/postgres/xportable.go:212`
and `:266`). With large tables `a.t` and `b.t`, both are written to
`two_t.dbdata`: the second overwrites the first, the dump exits 0, and
`verify` passes. And a table outside `public` cannot be restored at all:
its rows are loaded into `public.t`, which does not exist. Both were
reproduced on PostgreSQL 17.10. That is a separate bug, with its own
cause in the dump.
