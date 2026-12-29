# 0034 — PostgreSQL: a table load that is cut off hangs, or doubles rows (design)

Research: [0034 research](0034-interrupted-table-load-research.md).
**Approved with changes by three reviews on 2026-12-30: decisions 1 (a), 2 (a) and
3 (b). Implemented for v0.25.1.** The last two sections hold where they differ from
the proposal.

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

## Changes the reviews require

1. **Decision 1: (a) and (b) both.** Ending the old session can miss it: a pooler may
   change the name, and `--resume` may run as another login. So the `TRUNCATE` or
   `DELETE` that empties a table waits a minute at most, and then says which process is
   in the way.
2. **Before that `DELETE`**, in its transaction, `LOCK TABLE ONLY ... IN SHARE ROW
   EXCLUSIVE MODE`. A plain `DELETE` removed no row while the old commit was going on.
3. **Names**: one for each run, with a number for each connection, under 64 bytes. A
   retry ends the lost connection's session only, `--resume` all of the old run's. A
   process ID that the client knows is not used: PgBouncer invents it.
4. **On `--resume` the old sessions are ended before the state gets the new name**, or a
   second kill would lose the old one.
5. **Decision 3**: only in the current database, only the tables this run loads, only
   other sessions or prepared transactions, only the locks of a writer or a waiting
   `AccessExclusive`, never autovacuum's. Before the look for rows, native loads too, not
   with `--append`. The message has the process ID and `pg_terminate_backend`.
6. **ClickHouse**: an `INSERT` that is still running passes the check for rows, and then
   the rows double. Look in `system.processes` first, for native and portable loads.
7. **Decision 2** goes by the tables this run loads: with `--include-table` and
   `--exclude-table`, also without `--schema`, and without those a view keeps out. The
   refusal tells apart a load that is repeated (`TRUNCATE`) and rows that are meant to be
   there (`--append`).
8. **A login without `SELECT`** is told which grant it needs, or `--append`.
9. **The help, README and book** say of `--append` that it is for portable loads too.
10. **Poolers**: the README names the session names and advises a direct connection.

## As implemented

- **The state keeps the names of all runs**, not of the last one. A run as another login
  cannot see the session of the first, so it does not end it; when the first login came
  back, its session's name was no longer in the state, and it waited in vain.
- **The tables of a portable load** are read from its data files, also with `--schema`:
  the schema can have tables that the files do not. The file of small tables is read one
  time more for this.
- **ClickHouse: `KILL QUERY` is not in the message.** It marks an `INSERT` whose client is
  gone, and does not end it: the server did after its `receive_timeout`, 300 seconds, as
  without it. So the message says to wait. `--resume` waits 30 seconds, as before, and
  then fails with the same text.
- **`system.processes`** shows a login its own statements, and those of the server it is
  connected to. If the login may not read it at all, dbdr says so and goes on.
- **A prepared transaction** has the number of the session that made it in `pg_locks`, or
  its own transaction's after a restart. It is found by the lock on its transaction.
- **Large objects** wait for a minute at most too. A session that has only created an
  object, and written nothing to it, has no lock that names it; then the message says to
  look in `pg_locks`.
- **`--append` without `SELECT`** loads, and is not repeated after a network error: the
  table may have held rows.
- **Not tested**: a real PgBouncer and PostgreSQL 12, for which there was no image. The
  test's proxy changes the session's name in its place. Nor a line that goes silent
  without closing, and more than one ClickHouse server.

Changed after the last review:

- The table lock before a `DELETE` is taken only where a load is repeated. For
  the table of an extension that this restore has just made nobody else can
  have rows, and a login with only `SELECT` and `INSERT` may not take the lock.
- The look for rows is at the table's own (`ONLY`), as the emptying is: a child
  that inherits is a load of its own.
- On ClickHouse a queue such as `Kafka` counts as a table without rows.
