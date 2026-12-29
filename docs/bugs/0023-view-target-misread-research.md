# 0023 — The table a materialized view writes to is misread: its rows are left out of the dump, or loaded twice (research)

Issue: [#48](https://github.com/littlebitlabs/dbdr/issues/48). Found while [bug 0022](0022-native-restore-inner-table-view-research.md)
was researched. Reproduced on 2026-12-29 with dbdr built from `4ef61b7`
against ClickHouse 26.10.40.7, and in part against 24.8.14.39 and
22.8.21.38. Line numbers below are of that commit.

The issue names one form, `TTL ... TO DISK`. The cause is wider: the word
"to" in a comment, or a column called `to`, does the same.

## Symptom

A ClickHouse materialized view without `TO` keeps its rows in a hidden
table of its own. For some of these views dbdr leaves the rows out of the
dump, exits 0 and says nothing. This is enough:

```sql
CREATE MATERIALIZED VIEW e.viewcomment
ENGINE = SummingMergeTree ORDER BY h
AS SELECT toStartOfHour(ts) AS h, sum(v) AS v FROM e.src GROUP BY h
COMMENT 'moved to cold storage'
```

The view is created again on restore. From a native dump it then holds
what its source still gives; from an SQL dump it is **empty**.

The same mistake with other names loads the rows of a view's target table
twice, also with exit 0.

## Root cause

dbdr takes the target of a view from the text of its `CREATE` statement,
with a pattern that does not know what the text around it is:

```
(?i)\bTO\s+(`[^`]+`|\w+)(?:\.(`[^`]+`|\w+))?
```

- `mvToClauseRe` (`internal/dumper/clickhouse/introspect.go:103`) takes the
  first "to" followed by a word: in the name of the view, in a string, in a
  key expression, in a TTL.
- `mvHeader` (`:143`) is meant to keep it out of the query, by cutting at
  `AS SELECT` (`asSelectRe`, `:105`). A query that starts with `WITH` has
  no `AS SELECT` there, so the whole query is searched too.
- `hasData` (`entity.go:71`) then says that a view with a target has no
  rows of its own, "which is dumped separately". Nothing checks that the
  target exists, and nothing is printed.
- `unquoteIdent` (`introspect.go:181`) undoes a doubled backtick. The
  server writes ``\` `` and `\\` instead, so names with a backtick or a
  backslash are read wrong.
- `resolveQualifiedName` (`:168`) returns "" for a target in another
  database, which is also the value for "no target". Such a view is taken
  for one with rows of its own.

The server hides none of this. `system.tables.create_table_query` is
written anew by the server on one line: keywords in capitals, names quoted
only where the server finds it necessary, SQL comments dropped, `SETTINGS`
added, parentheses around the query dropped. `COMMENT 'x'` of the view is
moved to before `AS`, where the pattern sees it. A column called `to` is
written without quotes in expressions.

### What the pattern gets wrong

One view of each form was created and dbdr's own functions were run on what
the server returned. 26.10.40.7 had 46 views, and 21 were misjudged. Of the
39 accepted by 24.8 and the 37 accepted by 22.8, 18 each.

| In the statement | Read as target | Rows |
|---|---|---|
| `TTL h + INTERVAL 1 DAY TO DISK 'default'` | `DISK` | left out |
| `TTL ... TO VOLUME 'default'` | `VOLUME` | left out |
| Column `COMMENT 'rounded to hour'` | `hour` | left out |
| View `COMMENT 'moved to cold'` (26.10; the older two refused the statement) | `cold` | left out |
| Column `DEFAULT 'go to x'`, `ALIAS concat('from a to b', ...)` | `x`, `b` | left out |
| `PARTITION BY to`, with a column `to` or `TO` | `ORDER` | left out |
| `ORDER BY to` (the server adds `SETTINGS`) | `SETTINGS` | left out |
| Column named `a to b`; view named `from a to b` | `b` | left out |
| ``DEFINER = `ann to bob` `` | `bob` | left out |
| `AS WITH 'x to y' AS s SELECT ...` | `y` | left out |
| `AS WITH 1 AS one SELECT ..., to + one AS to FROM ...` | `FROM` | left out |
| Any view without `TO`, if the login has the setting `show_table_uuid_in_table_create_query_if_not_nil` (the server then writes `TO INNER UUID '...'`; not for a refreshable view) | `INNER` | left out |
| View named `copy to disk`, with `TO tgt` | `disk` | target misread |
| ``TO `a\`b` ``, ``TO `a\\b` `` | `a\`, `a\\b` | target misread |
| `REFRESH ... DEPENDS ON z.to TO tgt2` | `TO` | target misread |
| `TO other_db.tgt` | none | dumped a second time |

Read correctly: target names with a dot, a hyphen, a space, a double
quote, a letter outside ASCII, a leading digit, or a keyword; TTL with
`DELETE`; `REFRESH ... SETTINGS`; `SQL SECURITY` and a plain `DEFINER`;
engine settings, indexes and constraints; `EMPTY`, which the server does
not keep; `WITH`, parentheses, `UNION ALL` and `DISTINCT`
without a "to" in the query; "to" in a query that starts with `SELECT`;
column comments behind a real `TO`.

## Who uses it, and what goes wrong

| Where | Effect |
|---|---|
| Native, SQL and portable dump (`native.go:114`, `clickhouse.go:305`, `:323`, `:345`, `xportable.go:90`) | Rows left out. Only the portable dump says something, and it is untrue: the data "already transfers via its own target table" |
| `--include-table=<view>` | An archive with 0 tables, exit 0 |
| `--require-table=<view>` | Passes: it looks at the list of tables, not at the rows |
| `--dry-run` (`preflight.go:98`) | Passes, no mention; the rows are missing from the size |
| Manifest, `--result-json`, `left_out` | The view is not named anywhere |
| `dbdr verify` | "verified": it compares the tables in the manifest |
| Increments (`--base`) | The view is never in one. If partitions of its source changed, the restore of the chain is refused, exit 4 |
| `--rebuild-mv-data` (`entity.go:96`, `:111`) | No "data not dumped" line for the view. A real table that has the misread name (`hour`) is left out, although no view fills it |
| Order of the schema (`introspect.go:128`) | A view may come before its target, and the server refuses the schema: `Table f.tgt does not exist` |
| `--exclude-table` (`filter.go:52`) | Refused with "mv depends on hour" where it does not |
| Restore (`newViewInfo`, `restore.go:283`) | The wrong views are detached, or the right ones are not: see below |

`fromJoinRefRe` (`introspect.go:104`) feeds only the order and the table
filter. It misses names with an escaped backtick and the second table of
`FROM a, b`. A schema in which a plain view came before its table for this
reason was replayed on 26.10 without an error. No loss of rows was found.

## Reproduction

`e.src` holds 2880 rows and feeds six views without `TO`, each a
`SummingMergeTree` by hour with `sum(v)` 2880. Then half of `src` is
deleted, as a TTL would. Every command exited 0.

| View | In the native archive | Restored, native | Restored, SQL |
|---|---|---|---|
| Plain, for comparison | yes | (bug 0022) | 2880 |
| `TTL ... TO DISK` | no | 1440 | 0 |
| `TTL ... TO VOLUME` | no | 1440 | 0 |
| Column comment "rounded to hour" | no | 1440 | 0 |
| View comment "moved to cold storage" | no | 1440 | 0 |
| `PARTITION BY to` | no | 1440 | 0 |

The SQL file creates each view after the rows of its source are in, so the
view never sees them. `dbdr verify` of the native restore said "verified".

Misread targets, each from a full dump and restore:

| Case | Exit | Result |
|---|---|---|
| View `z copy to disk`, target `a0`; targets ``a1`y`` and `a2\z` | 0 | 4320 instead of 2880: the view was not detached |
| The same with `--rebuild-mv-data` | 0 | 4320: the target's rows are in the dump, and the view adds its own |
| The same, view name sorts before the target | 1 | the schema is refused |
| View in `g` with `TO fo.tgt`, only `g` restored | 0 | `fo.tgt` 4320 instead of 2880 |
| The same, `fo` restored first, then `g` | 4 | refused, `g.mv` "already holds rows"; `g` stays empty |
| View comment "rounded to hour" and a table `hour` | 0 | the view is detached while `hour` is loaded, and is **empty** afterwards, though its source is complete |
| The same with `--rebuild-mv-data` | 0 | `hour` is empty; its rows are not in the dump |

**Other versions.** On 24.8.14.39 and 22.8.21.38 a native dump of the same
database (without the view comment) left out the same views.

## What is affected

- Dumps, in every format, of ClickHouse databases with a view of the first
  table. A comment with the word "to" is enough.
- Native restores of databases with a misread `TO`.
- The pattern has been in dbdr since v0.1.0, and in the restore since
  v0.11.1. v0.21.1 was run and leaves out the same views. Up to v0.10.1 a
  dump had no view rows unless `--dump-mv-data` was given (bug 0013).
- Not affected: PostgreSQL.

## Can the server be asked instead?

| Source | Finding |
|---|---|
| `system.tables.target_database`, `target_table` | Exact for all 46 views, also in an `Ordinary` database, and for a login with grants on single tables only. In 26.6.8.7 and 26.10.40.7; **not** in 26.3.87.14, 25.8.33.6, 24.8 or 22.8 |
| The hidden table, `.inner_id.<uuid>` or `.inner.<name>` | Right on 26.10, 24.8 and 22.8 for a login that sees everything. A login with grants on single tables does not see it, so "not there" does not mean "has a `TO`" |
| `has_own_data` | 0 for every view, with or without `TO` |
| `as_select` | In all three versions, and always the end of the statement, so it could replace `asSelectRe`. Does not help with comments or a TTL |
| Reading the statement word by word | `TO` comes before the first parenthesis, and a view of its own table has `ENGINE` and no `TO` but `TO INNER UUID`. A scratch version that skips strings and quoted names was right for all views on all three versions |

## What a user can do now

**Find the views.** For a login that sees all tables; checked on 26.10,
24.8 and 22.8:

```sql
SELECT database, name FROM system.tables
WHERE engine = 'MaterializedView'
  AND ((database, concat('.inner_id.', toString(uuid))) IN (SELECT database, name FROM system.tables)
    OR (database, concat('.inner.', name)) IN (SELECT database, name FROM system.tables))
```

**Compare with the dump.** Each of them must be in the manifest. One that
is not there has no rows in the dump:

```
jq -r '.databases[].tables[].name' n.zip.manifest.json
```

A dump made with `--rebuild-mv-data` has none of them, on purpose. Without
the source server, the schema file gives the same list: a view with
`ENGINE =` before its `AS` has its own table.

```
grep '^CREATE MATERIALIZED VIEW ' n.sql | grep ' ENGINE = '
```

**The rows cannot be got out of such a dump.** If the source server still
has them, save them beside the dump, and load them after the restore. The
view must be emptied first, because it holds what the restore made. This
was run for three views, and gave 2880 each. For the view with
`TTL ... TO DISK` the content was compared by checksum as well:

```
clickhouse-client --query "SELECT * FROM e.ttl_disk FORMAT Native" > ttl_disk.native
clickhouse-client --query "TRUNCATE TABLE e.ttl_disk"          # at the destination
clickhouse-client --query "INSERT INTO e.ttl_disk FORMAT Native" < ttl_disk.native
```

If the source server is gone, only what the source tables still hold can be
made again.

**Avoid it until it is fixed.** Reword the comment. For a TTL or a column
called `to`, use the commands above with every dump.

**Loaded twice.** The dump itself is complete. `dbdr verify` can show the
difference if the dump was made with `--manifest-checksums`; row counts
alone may not, because a `SummingMergeTree` merges the doubled rows into
one. Detach the view by hand for the load, as before the fix of bug 0013.

## Severity

Critical. A default backup leaves out rows that may exist nowhere else, for
an ordinary kind of view, and every check that dbdr offers passes: the exit
status, the dry run, `--require-table` and `verify`. It is noticed when the
backup is needed.

## Not tested

- `Replicated` databases and clusters.
- TTL moves to a second disk or volume; only the `default` one was used.
- `dbdr verify` on a table that was loaded twice, and a load with the view
  detached by hand.
- Whether a schema written with `TO INNER UUID` in it can be restored.
- Whether a fixed dump of these views restores natively. It needs the fix of
  bug 0022, like any view without `TO`.

## Seen on the way, not part of this bug

A table whose name has a backslash followed by certain letters cannot be
dumped: on 24.8, a dump with a table `a\b` stopped with `Unknown table
expression identifier`. `quoteIdent` (`schema.go:87`) does not escape the
backslash. The failure is loud.
