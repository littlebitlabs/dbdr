# 0022 — A native restore fails if a materialized view has a table of its own (research)

Issue: [#47](https://github.com/littlebitlabs/dbdr/issues/47). Found while incremental backups
([design 0035](../design/0035-incremental.md), "Limits") were tested.
Reproduced on 2026-12-29 with dbdr built from `d11c7cb` against ClickHouse
26.10.40.7. Line numbers below are of that commit.

## Symptom

A ClickHouse materialized view without `TO` keeps its rows in a hidden
table of its own, `.inner_id.<uuid>`. If a database has one, its native
dump is fine, and `dbdr restore` of it fails:

```
detached materialized view n1.mv while n1.mv is loaded from the archive
loading n1.src... done in 70ms
loading n1.mv...
attached materialized view n1.mv again
dbdr: load n1.mv: check for existing rows: clickhouse http 404: Code: 60. DB::Exception: Unknown table expression identifier 'n1.mv' ... (UNKNOWN_TABLE)
```

The exit status is 1. The tables before the view are loaded, the view is
there and empty, and the tables after it are not loaded. `--dry-run`
passes.

## Root cause

The restore takes the view off the server and then loads rows through it.

- The dump stores the rows of such a view under the view's name,
  `n1/mv.native`. The hidden table is left out on purpose, because its name
  changes when the view is created again
  (`internal/dumper/clickhouse/entity.go:86`).
- Since [bug 0013](0013-materialized-view-targets-lost-or-doubled-design.md),
  a view is detached while the table it writes to is loaded from the
  archive. For a view without `TO`, `newViewInfo` gives the view itself as
  that table (`internal/dumper/clickhouse/restore.go:283`), so
  `viewsToDetach` picks it (`:306`) and `DETACH TABLE` runs (`:475`).
- The load then addresses the view by name. A detached view does not
  exist for the server. The first statement, the count of existing rows
  (`load`, `:155`), fails. With `--resume` it is the count in `beginTable`
  (`cmd/dbdr/resume.go:307`).

The rule of bug 0013 is right for this view: left attached, it would add
the rows it makes from `src` to those of the archive. v0.10.1, which did
not detach, gave exactly that: 4320 instead of 2880 (with
`--dump-mv-data`). What was missed is that the view is also the only name
the load has for the table. The design of 0013 lists "view with no `TO`
table" as a unit test of the rule; no test loads one.

Detaching the view does not touch the hidden table. It stays, under its
own name, and takes rows.

## Reproduction

`src` holds 2880 rows and feeds `mv`, a `SummingMergeTree` by hour, with
`sum(v)` 2880. Then half of `src` is deleted, as a TTL would, so that 1440
of the view's 2880 are nowhere else. The dump is
`--only=data -fmt=native --schema-output=n1.sql -o=n1.zip`; it holds
`src.native` and `mv.native`.

| Restore | Exit | Afterwards |
|---|---|---|
| `--schema` and `--data`, new database | 1 | `src` complete, `mv` empty and attached |
| The same command again, or `--data` alone | 4 | refused: tables already hold rows |
| `--append` | 1 | the same error; `src` was loaded a second time |
| `--resume`, and `--resume` again | 1, 1 | the same error; never gets past the view |
| `--include-table=mv` | 1 | the same error |
| `--include-table=src` or `--exclude-table=mv` | 0 | `src` complete, `mv` empty and attached |
| A dump made with `--rebuild-mv-data` | 0 | `mv` is 1440, made from `src`: the history is not in it, as documented |
| Full dump and one `--increment` | 1 | the same error |

Kinds of view and database, each with a full dump and restore:

| Variant | Result |
|---|---|
| `Atomic` database, `.inner_id.<uuid>` | fails |
| `Ordinary` database, `.inner.<name>`, into a new (`Atomic`) and into an existing `Ordinary` database | fails, both |
| Created with `POPULATE` (the server does not keep the word in the view's definition) | fails |
| The view holds no rows | fails |
| A view that reads from another such view | fails at the first |
| Refreshable view (`REFRESH EVERY`) | fails |
| A table whose place in the archive is after the view | not loaded |
| View with `TO`, for comparison | correct |

**Is the view left detached?** Not after this failure: it was attached
again in every case above, and takes new rows. It is if dbdr is killed
(`kill -9`) during the load, which 0013 lists under "Not covered". For a
view with a table of its own there is one thing more: `restore --resume`
after that fails with `check k1.mv for existing rows ... UNKNOWN_TABLE` and
does not attach it, because the check for existing rows
(`cmd/dbdr/restore.go:549`) runs before the step that attaches what the
killed run had detached (`:559`).

## What is affected

- `dbdr restore` of a native archive that holds the rows of a view without
  `TO`. That is every native dump of such a database, unless it was made
  with `--rebuild-mv-data`.
- v0.11.1, the first release with the fix of 0013, to v0.20.2. v0.11.1 and
  v0.18.1 were run and fail the same way.
- Not affected: the dump. It is complete, and existing ones can be used
  (below).
- Not affected: the SQL format, which restored the same database exactly.
- Not tested: `Replicated` databases, and server versions other than
  26.10.40.7.

## What a user with such a dump can do now

This was run, and gave the same counts and checksums as the source for
`src` and `mv`; `dbdr verify` of the restored database passed, and a new
row reached the view once.

```
dbdr restore --schema=n1.sql ...
dbdr restore --data=n1.zip --exclude-table=mv ...
unzip n1.zip n1/mv.native
clickhouse-client --query "INSERT INTO n1.mv FORMAT Native" < n1/mv.native
```

Name every view without `TO` in `--exclude-table`, and repeat the last two
lines for each. An encrypted archive has to be opened with `dbdr decrypt`
first (not run here).

With increments, load the full dump and all increments in the second line.
A view of this kind is dumped whole or not at all, so its rows are in the
last archive that has its `.native` file (not run here).

If the views hold nothing that their sources do not, a dump made with
`--rebuild-mv-data` restores with one command.

## Severity

High. A backup of an ordinary kind of database cannot be restored with the
documented command, and the dry run says that it can. It is not rated
critical: the failure is loud, the dump holds everything, and there is a
way to load it.

## Seen on the way, not part of this bug

**A view whose own table has `TTL ... TO DISK` or `TO VOLUME` is taken for
one with a `TO` table, and its rows are left out of the dump.** dbdr finds
the target with the pattern `TO <name>` in the part of the statement before
`AS SELECT` (`internal/dumper/clickhouse/introspect.go:103`), and finds
`TO DISK`. With `TTL h + INTERVAL 1 DAY TO DISK 'default'`, the archive had
no `l1/mv.native`, and the SQL dump no `INSERT` for it, with exit 0 and no
message. After half the source was deleted, the restored view held 1440 of
2880, exit 0. This loses data without a word and
has an issue of its own, [#48](https://github.com/littlebitlabs/dbdr/issues/48).

**A refreshable view with `TO`** runs again when it is attached after the
load, and replaces the restored rows: 1440 instead of 2880, exit 0, once
its source had lost half of its rows.
