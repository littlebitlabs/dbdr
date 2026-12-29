# 0034 — PostgreSQL: a table load that is cut off hangs, or doubles rows (research)

Found on 2026-12-30 while [0033](0033-large-objects-design.md) was fixed, whose load
of large objects had the first of these faults. Reproduced the same day on
PostgreSQL 17.10, with the released v0.24.1 unless it says otherwise. Line numbers
are of the commit before this document. No issue is open yet. The fix is proposed in
the [0034 design](0034-interrupted-table-load-design.md).

## Symptoms

| | What happens | Severity |
|---|---|---|
| A | The line is cut in the middle of the rows, and the server does not notice. The restore **hangs**, and the table cannot be read by anybody | high |
| B | The reply that the rows are committed is lost, or the server crashes then. A **portable** load that is run again **doubles every row**, exit 0 | high |
| C | Not in a release: the rows of an extension's table. If the commit is still going on when the line is cut, dbdr's own retry **doubles every row**, exit 0 | high, rare |
| D | As C for any table, if a person repeats the load by hand within that time | medium, rare |

No case lost rows.

## What was tried

200,000 rows, 40 MB, through a proxy between dbdr and the server. "Cut" is after
10 MB of rows: the proxy closes dbdr's side and leaves the server's open, as when a
firewall or NAT forgets a connection, or a machine goes away.

**Cut in the middle of the rows, and the server keeps the session**

| Load | Primary key | Without `--resume` | With `--resume` |
|---|---|---|---|
| native | yes | hangs in its own retry | hangs in its own retry |
| native | no | hangs in its own retry | hangs in its own retry |
| native, `--fetch-retries=0`, run again | yes | hangs in `COPY` | hangs in `TRUNCATE` |
| native, `--fetch-retries=0`, run again | no | right | hangs in `TRUNCATE` |
| portable, run again | at the source only | exit 5; again: right | exit 5; again: hangs in `TRUNCATE` |

The portable schema makes an index and no primary key on PostgreSQL. Run again
without `--resume` means the data alone. "Hangs" was watched for 15 to 20 seconds;
the server's list of sessions shows what it waits for:

```
153 active Client/ClientRead blocked by {}    COPY "public"."t" ("id", "v") FROM STDIN (FORMAT binary)
154 active Lock/relation     blocked by {153} TRUNCATE TABLE "public"."t"
```

dbdr says nothing meanwhile: its last line is `loading d_pk.public.t...`. If it is
then killed, its `TRUNCATE` stays in the queue, and a `SELECT` on the table waits
behind it too.

**The reply is lost after the server has committed**

| Load | Result |
|---|---|
| native, with a key, without, and with a trigger (`COMMIT` on its own) | retried by itself, right |
| portable | exit 5, `load t: unexpected EOF`. All rows are there, and the message does not say that they may be |
| portable, the data run again without `--resume` | **400,000 rows for 200,000, exit 0** |
| portable, run again with `--resume` | right |

**The server is killed when the end of the rows was sent, and starts again**: the rows
are right in every case. v0.24.1 then ends with exit 5, `finalize: ... unexpected EOF`,
because of a stale connection; 76b5a3f has fixed that. The portable load behaves as
above.

**A transaction ID that is given again** (fault 2 of the reviews of 0033) cannot harm
a table load. Nothing in it uses `txid_status` or an ID: it empties the table and
loads it again.

**The commit is still going on when the line is cut.** This was made to last with
synchronous replication to a standby that is not there. A slow disk or a slow
standby does the same for a shorter time.

| Load | Result |
|---|---|
| ordinary table, `--resume` run again | right |
| ordinary table, the data run again by hand, native and portable | **400,000 rows, exit 0** (D) |
| extension's table without a key, dbdr's own retry (this branch) | **400,000 rows, exit 0** (C) |
| extension's table with a key, cut in the middle of the rows (this branch) | hangs in `COPY` |

## Cause

**A.** After a lost connection `RestoreNative` empties the table with `TRUNCATE`
(`internal/dumper/postgres/native.go:811` and `:820`), and so does `EmptyTable` for
`--resume` (`resume.go:22`). `TRUNCATE` waits for every transaction that has used the
table. The comment at `resume.go:14` counts on that: "It waits for that load's own
transaction, if the server has not given it up yet". A server that waits for more
rows does not give it up until its own keepalive finds the line dead. With the
settings of the image that is 2 hours and 11 minutes, and never if something on the
way still answers. Neither `lock_timeout` nor anything else ends the wait.

**B.** `checkTablesEmpty` (`cmd/dbdr/restore.go:741`) is asked for native archives only.
The design of [0015](0015-same-engine-restore-destination-design.md) says so under "Not
covered". The README describes the check for a native load, and does not say that a
portable one has none. `--dry-run` does check a portable load: it fails with "1
destination table(s) already hold rows", and the restore it is about then adds
200,000 rows with exit 0. A portable load is also never retried
(`internal/dumper/postgres/xportable.go:501`), so a person has to repeat it.

**C.** An extension's table is emptied with `DELETE`, because the extension's own rows
must stay (`extension.go:186`). `DELETE` neither sees rows whose commit is not done, nor
waits for them. It removes nothing, the rows are loaded again, and both commits
succeed. The README says that "a retry never doubles rows".

**D.** The check for existing rows does not see them either.

**One cause for A and C**: dbdr does not make sure that the session of the failed
attempt is over before it goes on. For ClickHouse it does.

## What cures A and C

Tried by hand on the server, with dbdr running: the old session was ended with
`pg_terminate_backend` while dbdr was in its pause before the retry.

- A, native, no key: the retry went on at once. 200,000 rows, exit 0.
- C: the server gave up the wait for the standby and kept the commit; `DELETE` then saw
  the rows. 200,000 rows, exit 0.

## ClickHouse, from the code only

Nothing here was run.

- **Native**: before a retry, `waitForInsertToStop` (`clickhouse/restore.go:265`) asks for
  the failed `INSERT` by its ID, for 30 seconds. If it is still there, the load fails
  and says that the table may hold part of it. `--resume` does the same by the
  statement's beginning (`:849`). So it does not hang, and does not double rows. The
  list is that of one server: behind a balancer the question can reach another one.
- **Portable**: as B, and worse. Rows are sent in blocks of 100,000 that are stored one
  by one (`clickhouse/xportable.go:821`), and there is no retry. After a cut the table can
  hold part of them, the message does not say so, and running the data again adds to
  them.
- **Portable with `--resume`**: the `INSERT` is looked for under the name as
  `quoteIdent` writes it, and is sent with the name as `driverIdent` writes it. For a
  name with other characters than letters, digits and `_` the two may differ, and then
  dbdr does not wait for it.
- Nothing uses transaction IDs.

## Not a fault

- **SQL**: v0.24.1 cannot dump PostgreSQL rows as SQL, and `dbdr restore` does not load
  SQL rows of any engine.

## Way out until it is fixed

- **A**: find the `COPY` in `pg_stat_activity` and end it with `pg_terminate_backend(pid)`;
  the waiting restore goes on by itself. Or set `tcp_keepalives_idle` on the server.
- **B, D**: use `--resume`, or `TRUNCATE` the table before the load is repeated. For D,
  first see that no `COPY` is left in `pg_stat_activity`.

## Not tried

PostgreSQL 18 or before 17, a connection pooler, ClickHouse, a line that swallows
everything without closing (dbdr then waits for its own system to give up).
