# Chapter 5 — When a Dump Fails

Every dump fails sooner or later. This chapter is about what a failure
looks like, what it leaves behind (nothing), and what the common error
messages mean.

## The rules

1. **The exit status tells you.** It is `0` for success and non-zero
   for any failure, with one line starting `dbdr:` on standard error.
   Check the status, not whether a file exists. The status also says
   what kind of failure it was:

   | Exit | Kind | What a wrapper does with it |
   |---|---|---|
   | `2` | the command line is wrong | fix the job; retrying is pointless |
   | `3` | could not connect or log in | retry later; page if it lasts |
   | `4` | dbdr declined before changing anything | read the message: a destination that holds rows, a required table the login cannot see |
   | `5` | the connection broke during the run | retry the whole run |
   | `6` | a dump file cannot be read | take the dump again, or fetch another copy |
   | `7` | `dbdr verify` found a difference | do not use this copy |
   | `1` | anything else | read the message |

   `--result-json=<file>` writes the same thing for a program to read:
   the class by name, the message, every table with its rows, bytes and
   duration, and the files written.
2. **A failed dump leaves no files.** Every file the failed run created
   is removed, whatever the format, and no manifest is written. A
   truncated archive that looks complete is worse than none, because a
   later restore would load it without complaint. With `--resume` they
   stay, named `<name>.partial`, which a restore refuses.
3. **Earlier databases are kept.** When several databases are dumped
   and one fails, the files of the databases that finished before it
   stay. They are complete.
4. **Progress goes to standard error.** Lines such as
   `shop.orders: range 1/2... done in 18ms` show how far a run got.
   Keep them with `2>dump.log`.

This was tested with a user who could see a table but not read it, in
every output mode (the server's refusal is an error of no more specific
class, so the status is 1):

```
== portable, large tables split:   exit=1  left: []
== portable, grouped:              exit=1  left: []
== sql:                            exit=1  left: []
== sql, gzip:                      exit=1  left: []
== native:                         exit=1  left: []
```

In the first two runs, one table had already been written in full
before the failure. Its file was removed as well.

## Reading the error

The line after `dbdr:` names the stage that failed. The same stages
appear on both engines:

| Message starts with | Stage | Usual cause |
|---|---|---|
| `clickhouse: ping host:port` or `postgres: connect to database` | connecting | the wrong host, port or password, or a missing database |
| `--format=... requires ...`, `invalid --only` | parsing flags | a flag combination that isn't allowed |
| `count rows for`, `fetch range`, `fetch data` | reading rows | privileges, or the network during the dump |
| `<file>: statement N/M` | restore, schema | an object already exists, or a privilege is missing |
| `load <db>.<table>` | restore, data | a type mismatch or the network |

## Common messages

These are real messages, from the scratch servers used to write this
book, with their port numbers changed to the defaults (those servers
listened on non-standard ports).

**Wrong password (ClickHouse):**
```
dbdr: clickhouse: ping localhost:9440: code: 516, message: default: Authentication
failed: password is incorrect, or there is no user with such name
```

**Wrong password (Postgres).** The real reason is on the last line, so
read to the end:
```
dbdr: postgres: connect to database "shop": failed to connect to `user=postgres database=shop`:
	[::1]:5432 (localhost): dial error: dial tcp [::1]:5432: connect: connection refused
	127.0.0.1:5432 (localhost): failed SASL auth: FATAL: password authentication failed for user "postgres" (SQLSTATE 28P01)
```
The `[::1]` line is the driver trying IPv6 first, on a server that only
listens on IPv4. It isn't the problem.

**TLS problems** have their own messages. The common ones, with their
causes, are listed in [Chapter 3](03-protecting-dump-files.md): an
untrusted certificate (`--tls-ca` is missing or wrong), a name mismatch
(`--tls-server-name`), and `server refused TLS connection` or
`first record does not look like a TLS handshake` (the server or port
doesn't speak TLS).

**Nothing listening:**
```
dbdr: clickhouse: ping localhost:19999: dial tcp [::1]:19999: connect: connection refused
```

**No such host:**
```
dbdr: clickhouse: ping no-such-host.invalid:9440: dial tcp: lookup no-such-host.invalid: no such host
```

**No such database:**
```
dbdr: clickhouse: ping localhost:9440: code: 81, message: Database nosuch does not exist
...: server error: FATAL: database "nosuch" does not exist (SQLSTATE 3D000)
```

**A native dump that can't reach the HTTPS port.** Introspection uses
the native port, and data uses `--http-port`, so this fails only once
it starts reading data:
```
dbdr: database "shop": shop.orders: fetch range (attempt 2/2): Post
"https://localhost:8443/?database=shop": dial tcp [::1]:8443: connect: connection refused
```
Open port 8443 (or the one you set) between `dbdr` and the server, or
tunnel it as well. With `--tls=disable` the URL is `http://` on 8123.

**Native without `--only=data`:**
```
dbdr: --format=native requires --only=data (Native-format files carry data only,
no schema; pair with a separate --only=schema SQL dump)
```

**Postgres SQL data:**
```
dbdr: postgres: --format=sql data dump is not implemented yet; use --format=native
(paired with --schema-only) instead
```

**Restoring over an existing object:**
```
dbdr: s.sql: statement 2/6: code: 57, message: Table shop.daily_units already exists
```
This is deliberate. Without `--add-drop-statement`, a schema never
replaces what is already there. Restore into a fresh database, or drop
the old one yourself, on purpose.

**No password available.** With no `DBDR_PASSWORD`, and standard input
neither a terminal nor a pipe with a line in it, `dbdr` tries an empty
password, and the server's error says the login failed. Set the
variable in scheduled jobs.

**`the upload has used all 10000 parts S3 allows`.** The data was much
larger than the server's figures suggested. Run the dump again with a
larger `--s3-part-size`; twice that much is held in memory.

**`warning: left behind: s3://...`** The run failed while it was turning
its uploads into objects, and the credential may not delete. No manifest
was written. Delete the objects named before someone takes them for a
backup.

## Retrying

- A network failure *during* reading is already retried by `dbdr`
  ([Chapter 4](04-big-tables.md)). If it still fails, run the dump
  again. Nothing from the failed run remains to clean up.
- If the dump takes hours, give it `--resume=<file>` from the start. The
  same command then goes on after the last finished table. On Postgres
  the result is not of one moment, and the manifest says so: use it to
  move data or to have some backup tonight, and take a whole one next.
  For a scheduled job, decide after how long an old state file is worth
  less than a new dump, and delete it, with the `.partial` files, then.
- A failure before reading (connecting, flags, privileges) won't go
  away by trying again. Fix the cause.
- A restore that failed partway has *already written* some objects and
  rows. Drop the destination database and restore again. Don't try to
  carry on from where it stopped. `dbdr` will refuse to anyway: it does
  not load data into tables that already hold rows, or that the failed
  restore is still writing to, unless you pass `--append`. That flag is not
  for this: it would double the rows. The exception is a restore begun with
  `--resume=<file>`: run the same command again and it goes on, because
  its state file says which tables are whole.
- If a restore's last lines say that materialized views are *still off*,
  run the statements it prints (`ATTACH TABLE`, `SYSTEM START VIEW`) before
  anything else. A view that is off does not see new rows. After a restore
  that was killed, run it again with `--resume`; if it had none, the next
  dump or restore of the database names what is off.

## One failure dbdr cannot see

A proxy between `dbdr` and ClickHouse that cuts a response short on its
own, for example on its own timeout, and then ends the response cleanly,
leaves nothing for `dbdr` to detect: there is no error from the server
and the HTTP exchange looks complete. The archive is short and looks
whole. Dump over a direct connection where you can, and always compare
row counts after a restore ([Chapter 6](06-proving-a-restore.md)).

## Exercises

**Exercise 5-1.** Make each of the failures above happen on purpose,
on a test server. Write down the first line of each message next to
its cause, as a crib sheet for whoever is on call.

**Exercise 5-2.** Kill `dbdr` with `SIGKILL` in the middle of a native
dump. What does it leave behind, and why is this the one failure the
cleanup in this chapter can't handle? (Chapter 7's backup script has an
answer.)

**Exercise 5-3.** A restore failed at statement 4 of 6. Write the
commands that put the destination back to how it was before the
restore.
