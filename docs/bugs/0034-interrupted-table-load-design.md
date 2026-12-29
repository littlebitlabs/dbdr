# 0034 — PostgreSQL: a table load that is cut off hangs, or doubles rows (design)

Research: [0034 research](0034-interrupted-table-load-research.md).
**Waits for approval. Nothing is implemented.**

## Proposal

**1. End the old session first (A and C).** `endLargeSession`
(`internal/dumper/postgres/largeobjects.go:648`) does this for large objects. It ends the
sessions that have a random `application_name`, and waits until they are gone.

- A restore takes one such name per run, and each of its connections has it from the
  start (`ensureDB`). Large objects use the same name, so their own goes away.
- `RestoreNative` ends the sessions of that name, other than its open connections,
  before `emptyAgain`.
- The `--resume` state has the name before the first row is sent. The next run ends the
  sessions of the last one before `EmptyTable`, also a `TRUNCATE` that a killed dbdr left
  waiting.
- If a session does not end within a minute, the load fails and says which one it is.

A login may end its own sessions, so this needs no new right. An ended session has
either committed or not, so what `TRUNCATE` or `DELETE` then finds is final.

**2. A portable load refuses tables that hold rows (B).** It goes through
`checkTablesEmpty`, as `--dry-run` already does, for all engines. `--append` allows it.
With `--resume`, tables that an earlier run loaded or began are left out of the check, as
for native archives.

**3. A portable load that loses its connection says** that the table may or may not hold
the rows (on ClickHouse, part of them).

**4. ClickHouse**: `EmptyTable` looks for the `INSERT` under both spellings of the name.

## Decisions

1. **How the hang ends.**
   (a) End the old session, as above. Cures A and C. About 60 lines, most of them moved.
   (b) `lock_timeout` for `TRUNCATE`, and a message. About 10 lines. The restore fails
   where it could go on, and C stays.
   *Recommended: (a).* Both cases were tried by hand and came out right.
2. **A portable load into tables that hold rows.**
   (a) Refuse it unless `--append` is given. This changes what a script sees that adds
   to tables on purpose: it gets exit 4 and has to add `--append`.
   (b) Warn and go on. Nothing breaks, and an unattended run still doubles its rows.
   (c) Leave it and document it.
   *Recommended: (a).* Native loads have done so since 0015, and `--dry-run` already says
   that the restore would fail.
3. **D: a person repeats a load while the first commit is still going on.** Without
   `--resume` the second run does not know the first one's name.
   (a) Document it.
   (b) Before the check for rows, look in `pg_locks` for another session that is writing
   to the table, and refuse. One query per table. It also refuses if an application is
   writing there, which is worth knowing with an empty table.
   *Recommended: (b)*, if the reviews find no case in which it refuses wrongly; else (a).

## Tests

Each fails first.

- **Proxy**: `cut-client` also for `COPY`: after a number of bytes, and right after the end
  of the rows.
- **Integration**, `pg-load-cut`, on 17.10 and 18, with a login that is no superuser:
  - native, cut in the middle, with a key and without, with and without `--resume`:
    the right rows within a minute;
  - dbdr killed while its `TRUNCATE` waits, then `--resume`;
  - portable, cut, then `--resume`;
  - an extension's table, commit held up by a standby that is not there: 200,000 rows;
  - portable, reply lost, the data run again: exit 4; with `--append`: added;
  - decision 3 (b): the second load is refused while the first commit is held up.
- **Integration**, `ch-load-cut`, on ClickHouse: portable, cut, run again: exit 4; with
  `--resume`: right, also for a table with a `-` in its name.
- **Unit**: the state keeps the name; the check gets the tables of a portable load; both
  spellings of a name.
- **By hand**: start a large restore over a VPN, switch the network off for a minute, and
  watch `pg_stat_activity` and the terminal.

A line that goes silent without closing is not covered: the test's proxy cannot make
the system's own time limit short.

## Size

About 120 lines of Go, 80 of unit tests and 150 of the integration script. The README's
"What restore checks" has to speak of portable loads too.
