# 0036: resume an interrupted dump or restore

Issue [#36](https://github.com/littlebitlabs/dbdr/issues/36). Decided:
both are resumable, and a resumed PostgreSQL dump is marked, in the
manifest and on the terminal, as not being of one moment, because the
snapshot of the run that ended cannot be opened again.

## Use

`--resume=FILE`, on `dbdr` and on `dbdr restore`. FILE is a small local
state file. If it is not there, the run starts from the beginning and
keeps it up to date. If it is there, the run goes on from what it says.
The same command line does both, and FILE is deleted when the run has
succeeded. Without the flag nothing changes: a dump that fails removes
what it wrote.

The state is deleted at the end, so FILE may not be the name of one of
the dump's own files.

It is one flag that names a file, not a switch, because the dump may be
in a bucket or on a read-only disk, and because the operator should know
that the file is there.

Only `--format=native` and the data of `--format=portable` can be
resumed. SQL text is refused: its schema comes first in the same file,
and could not be brought up to date with rows read later. So are
`--dry-run`, `--append` and portable data with `--compress`.

The unit is the table. A table that was under way is read again from its
start.

## What a dump keeps

After each table, dbdr makes the output durable up to there and then
replaces the state file (written beside it, synced, renamed). It holds:

- what the run was asked for: server, databases, format, paths, filters,
  key IDs, dbdr's version. A run that asks for something else is refused;
- the manifest so far, with the tables that are finished;
- for each finished table, a hash of its definition. If the table has
  changed or is gone, the resume is refused: its rows would no longer
  match the schema file, which is written anew;
- for each output, how far it is whole, and what is needed to go on.

It holds no row and no key. It names tables and columns, so it is
readable by its owner only. With `--encrypt-to`, table checksums in it
are encrypted, as they are in the manifest. A lock on `FILE.lock` keeps
two runs from using one state.

**Incomplete stays visible.** A local file is written as
`<name>.partial` and gets its name, like an object, only when the whole
run is finished; the manifest comes last. A run that fails while it gives
out the names may leave some files under theirs, without a manifest; the
next run gives the rest. `dbdr restore` and `dbdr
verify` refuse the name `.partial`.

**Native archives.** The file is cut back to the end of the last finished
entry. The archive's directory is built again from the entries' headers,
which the state holds.

**Object storage.** The multipart upload stays open. The state holds its
ID, the parts and the running SHA-256. A part must have 5 MiB, so dbdr
keeps that much more in memory than a part, and always has enough for one
when a table ends. Only the tables of the first 5 MiB are read again if
the dump is interrupted before it has that much. The service must accept parts of
different sizes (AWS, MinIO and Ceph do; Cloudflare R2 does not). An
upload the bucket's lifecycle rule has removed cannot be resumed.

**Encrypted files.** The key that encrypts a file is only in memory, and
putting it in the state would put it on the backup host. So a file of a
resumable dump is a series of containers, each with its own random key
wrapped to the public keys: a container ends where the state is saved,
and the next begins a new one. This is container version 2, which older
versions of dbdr refuse by its number. Each header has the file's random
ID and the container's number, and the last chunk says whether another
container follows; both are authenticated, so containers cannot be left
out, reordered or taken from another file unnoticed. A dump without
`--resume` still writes version 1.

**PostgreSQL.** Each resumed run opens a new snapshot. The schema file is
written again in it, so that sequences are not behind the rows. The
manifest gets `resumed` (when) and, for each database that was
interrupted, `not_one_moment: true`, and dbdr warns when it resumes and when it is done; so does `dbdr verify`. Rows of
two tables may then disagree, and a foreign key may refuse them at the
end of a restore. ClickHouse has no snapshot to lose; its manifest gets
`resumed` only.

`--manifest-checksums` is computed after each table instead of after each
database, so that it is of the moment the table was read.

## What a restore keeps

The state names the server (address and the server's own ID), the
database, the filters, and the dump's files with their sizes and a hash
of the first and last MiB. All must be the same on resume.

- **Schema statements** are counted as they are applied, before the rows
  and after. The first one after the count may have been applied just
  before the run was killed, so for that one "already exists" is success.
  Those that act on the session (which database, `SET`) are repeated.
- **A table** is recorded as begun before its first row is sent, and only
  if it was empty. When its load has succeeded its rows are counted on
  the server, compared with the number sent where dbdr knows that, and
  recorded.
- **On resume** a finished table is counted again. On PostgreSQL the
  count must be the same; on ClickHouse, where merges may remove rows, it
  must not have grown or fallen to zero. The table that was begun is
  emptied and loaded again. No other table is ever emptied: one that
  holds rows and is not in the state ends the run, as it does today.
- On ClickHouse an insert of the killed run may still be going on; dbdr
  waits for it to end first. If a materialized view that stays attached
  reads from the table, dbdr refuses to empty it, since the view may have
  written rows elsewhere already: the rule its retries have.
- Views that were detached for the load are recorded before they are, and
  attached again by the resumed run if the first one was killed.

A portable restore did not check that its tables are empty. With
`--resume` it does.

## Tests

- Unit: container version 2 (round trip, random access, a container
  removed, swapped, taken from another file, cut, and version 1
  unchanged); an archive cut at every checkpoint and resumed is byte for
  byte one that was not; staged local files; an upload suspended and
  reopened by a new client; the state's refusals; the lock; restore
  steps, with "already exists" accepted once only.
- Integration, `resume-dump` and `resume-restore`, both engines, native
  and portable, plain, encrypted and in a bucket: SIGKILL while a late
  table is under way (the harness waits until the state has the tables
  before it), then the same command. The server's query log must show no
  query on the finished tables; the result, restored, must equal the
  source by rows and checksum; the state and `.partial` must be gone. A
  restore is killed in the middle of a table, and ends with every table
  equal to the source.
- By a person: start a large dump with `--resume`, press Ctrl-C, look for
  `.partial`, run the command again.
