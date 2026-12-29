# 0035: incremental backups

Issue [#35](https://github.com/littlebitlabs/dbdr/issues/35). Decided:
ClickHouse by partition; PostgreSQL dumps again only the tables that
changed.

## Use

```sh
dbdr ... --only=data -fmt=native -o=full.zip --schema-output=full.sql
dbdr ... --only=data -fmt=native -o=mon.zip  --schema-output=mon.sql --base=full.zip.manifest.json
dbdr ... --only=data -fmt=native -o=tue.zip  --schema-output=tue.sql --base=mon.zip.manifest.json

dbdr restore ... -s=tue.sql -d=full.zip --increment=mon.zip --increment=tue.zip
```

`--base` names the manifest of the dump before, full or increment. It
needs `--format=native`: the portable format goes to engines that have no
partitions. The schema is dumped whole each time, and a restore uses the
last one.

## How a change is found

The rule for both engines: if it is not certain that a piece is
unchanged, it is dumped again. The base's manifest holds a fingerprint of
each piece; nothing is kept on the server.

**ClickHouse.** The pieces are the partitions of a MergeTree table. A part
never changes once it is written; an insert, merge or mutation makes new
parts. So a partition's fingerprint is a SHA-256 of the table's UUID and,
for each active part, its rows and `hash_of_all_files`, the server's own
128-bit checksum of the part's content. A part's name and time would not do: a
mutation gives every part of the table a new name, also those it leaves
as they were. Patch parts (lightweight updates) count towards every partition of the table.

- A merge changes the fingerprint and not the rows: the partition is
  dumped once more than needed. Old partitions settle.
- The parts are listed before the table is read and again after. A
  partition that differs has no fingerprint in the manifest, so the next
  increment dumps it. What an increment reads is limited to the
  partitions listed (`_partition_id IN (...)`).
- A table whose definition changed is dumped whole, as is one that is not
  a MergeTree table, or is in a database without UUIDs (`Ordinary`). A
  materialized view with a table of its own is one piece.
- The login needs `SELECT` on `system.parts`, which many servers do not give
  by default. Without it every table is dumped whole, with a warning.
- It costs one query of `system.parts` per table, so every native
  ClickHouse dump records it and can be a base.

**PostgreSQL.** The piece is the table, and the fingerprint is made of its
definition and the content checksum of `--manifest-checksums`, computed
in the dump's snapshot. Nothing cheaper is certain: the statistics
counters are lost in a crash, and transaction IDs repeat after a server is
set back to a snapshot of its disk. So the server reads every table, but
sends only those that changed. A base must have been dumped with
`--manifest-checksums`; `--base` implies it. An increment is of one moment
like any dump.

**In an encrypted dump** the manifest stays readable, and must not let a
reader test a guess at a table's content.

- ClickHouse's are mixed with the table's UUID. It is random and not in the
  manifest, so a reader cannot test a guess at the definition or the
  content. Only a login of that server that may see the table can know the
  UUID, and the same login can read the parts' checksums there anyway.
- PostgreSQL's are of the content. They are HMAC-SHA-256 under a secret
  that stays on the backup host, `--fingerprint-key=FILE` (private to its
  owner, at least 32 characters: `openssl rand -hex 32`). Without it an
  encrypted PostgreSQL dump cannot be a base, and dbdr says so. The key
  opens no dump; who has it and the manifest can test guesses, but that
  host can read the database anyway. If it is lost, take a full dump. The
  manifest has the key's own fingerprint, so that another key is refused
  and does not pass for "everything changed".

## The files

Every native dump has a random ID, in the manifest (`dump_id`) and in the
archive's comment. An increment has its base's ID in both places as well.
The archive of an increment has format version 2, which older versions of
dbdr refuse: they would load it as if it were whole. Full dumps keep
version 1.

An increment's archive has an entry `<db>/increment.json` with every table
the database had: `whole` (its rows are all in this archive), or the
partitions `replaced` (their rows are here) and `gone`; neither means
unchanged. The restore needs the archives only, not the manifests, so it
also works for one database of a dump of several, and in an encrypted dump
all of it is authenticated.

A database that the base does not have gets a full archive.

## The restore

All archives are opened, and the chain checked, before the server is
connected to: the first must be a full dump, each next one must name the
one before it as its base, and all must hold the same database. A missing
increment, a wrong order, one given twice, one of another chain, an
increment given as `--data`: all are refused, exit 4, nothing changed.
The files left out at the end of a chain cannot be noticed; the restore
says when the last one was written.

The tables are those of the last archive. For each one, dbdr finds the
last archive that has it whole, loads that, and then for each later one
drops the partitions replaced or gone and loads the new rows. So a table
that was dropped and one that was altered need nothing special. A
partition is only ever dropped from a table that this restore found empty
and filled. PostgreSQL loads each table once.

On ClickHouse this needs `ALTER DELETE`; `--dry-run` checks it.

It works with `--resume` (the unit is the table, through the whole chain),
`--include-table`, `--dry-run`, `s3://` and encrypted files; not with
`--append`.

## Limits

- An unpartitioned ClickHouse table is one piece: one insert and it is
  dumped whole. So is a PostgreSQL table; partition large ones.
- A database with a materialized view that has a table of its own (no
  `TO`) cannot be restored from any native dump yet, full or increment:
  the restore takes the view off and then does not find it. Found while
  this was tested, present in v0.18.1, to be handled as a bug of its own.
- All dumps of a chain are needed. Take a full one regularly, and delete a
  chain only as a whole.
- A materialized view that stays attached during the load would count the
  replaced rows twice in its target. So `--base` refuses
  `--rebuild-mv-data`, and a restore is refused before the first row if a
  view reads from a table with replaced partitions and its target's rows
  are not in the last archive.
- A ClickHouse mutation counts once the server has carried it out. One that
  is still waiting is in the next increment, as it is for a full dump
  (unless the server is set to `apply_mutations_on_the_fly`: a full dump
  then has it at once, and an increment only when it is done).
- On a replicated ClickHouse table, take the chain from one replica: parts
  differ between them, and the increment would be a full dump.
- A load into a table that already has the base's rows is not retried
  after a lost connection. `--resume` goes on.

## Tests

- Unit: the comparison of partitions (new, changed, gone, unsettled,
  definition changed, no UUID); fingerprints with and without a key; the
  chain's refusals; the plan of a restore (whole in the middle, table
  gone, table new); an older dbdr's refusal of version 2.
- Integration, `ch-incremental` and `pg-incremental`: a full dump and two
  increments, with inserts, deletes, an update, a dropped partition, an
  altered, a new and a dropped table in between; restored, every table's
  rows and checksum equal the source at the last increment, and `dbdr
  verify` agrees. With one small change, the increment is under a tenth
  of the full dump. Each broken chain is refused and leaves the
  destination without the database. Encrypted, in a bucket, and with
  `--resume`, killed in the middle of the chain.
- By a person: the four commands above, with a change in between.
