# Appendix C — Runbooks

Short checklists for the jobs in this volume, for printing or pasting
into a ticket. Each step points to the chapter that explains it.

## C.1 Set up backups for a new database

- [ ] Create a read-only dumping user: `GRANT SELECT ON <db>.*` on
      ClickHouse, or `pg_read_all_data` on Postgres. (Ch. 2)
- [ ] Store its password as a file with mode `0600`, or as a mounted
      secret. (Ch. 3)
- [ ] TLS on the server: ClickHouse `tcp_port_secure` and `https_port`,
      Postgres `ssl = on` plus `hostssl`-only lines for the role. Get the
      CA file. Never use `--tls=disable` across a network you don't
      control. (Ch. 3)
- [ ] Copy `dbdr-backup.sh`, set `DB_NAME`, `BACKUP_ROOT`, `KEEP_DAYS`,
      `DBDR_PASSWORD_FILE` and, for an internal CA, `TLS_CA`. (Ch. 7)
- [ ] Make two key pairs away from the backup host, one kept offline.
      Copy only the public keys there and set `ENCRYPT_TO`. (Ch. 3, Ch. 7)
- [ ] Schedule it with a timer or CronJob that doesn't allow overlapping
      runs. (Ch. 7)
- [ ] Alert on a nonzero exit, a missing backup, and a sharp drop in
      size. (Ch. 7)
- [ ] Restore the first backup into a scratch server and run the checks
      in C.3. (Ch. 6)

## C.2 Restore from a backup

- [ ] Check the files: `shasum -a 256 -c SHA256SUMS`. (Ch. 3)
- [ ] Choose a **fresh** destination database. Never restore over live
      data. (Ch. 5)
- [ ] Use the restoring user, not the dumping one. (Ch. 2)
- [ ] `dbdr restore -e=<engine> -un=restorer -s=schema.sql -d=data.zip`;
      for an encrypted backup, `--decrypt-key=<private key> -s=schema.sql.enc
      -d=data.zip.enc`. (Ch. 3)
- [ ] Exit status `0`? If not, drop the destination and start again.
      Don't try to continue. (Ch. 5)
- [ ] Run C.3.
- [ ] Postgres: `ANALYZE` before the database takes traffic. (Ch. 4)

With increments ([Chapter 4](04-big-tables.md)), also:

- [ ] Collect the full dump and every increment up to the day you want.
      `dbdr verify <manifest>` each: it names the base of an increment.
- [ ] Give the last increment's schema as `--schema`, the full dump as
      `--data`, and each increment in order with `--increment`.
- [ ] Read when `dbdr` says the last one was written. Is it the day you want?
- [ ] Verify with the last increment's manifest.

## C.3 Prove a copy

- [ ] Object count against the source, allowing for what the format
      leaves out. (Ch. 1, Ch. 6)
- [ ] Row count of every table.
- [ ] A column profile of every important table: NULLs, sums, min and
      max, distinct counts, text lengths, and **every date column**.
      (Ch. 6)
- [ ] Same engine: `sum(cityHash64(*))` (ClickHouse) or
      `sum(hashtext(t::text)::bigint)` (Postgres) on both sides. (Ch. 6)
- [ ] Postgres: one `INSERT` per sequence gets the next id. (Ch. 6)
- [ ] Materialized views: totals match the source. (Ch. 6)
- [ ] Record the date, the backup and the result.

## C.4 Move between engines

- [ ] List what the portable format won't carry, and write the
      `post-restore.sql` that recreates it. (Ch. 8)
- [ ] Review the type changes for each table. (Ch. 8)
- [ ] Use a current version (v0.5.1 or later). Don't restore old
      portable files from a ClickHouse server east of UTC; dump them
      again instead (issue #5). (Ch. 8)
- [ ] Decide each destination's sort key or index. (Ch. 8)
- [ ] Dump the schema and data as portable; read every warning.
- [ ] Restore into a fresh database; apply `post-restore.sql`.
- [ ] Run C.3, using profiles, since checksums don't work across
      engines.
- [ ] Keep the encrypted portable files until the old database is
      retired. (Ch. 8)

## C.5 A dump failed

- [ ] Read the `dbdr:` line, and the stage it names. (Ch. 5)
- [ ] Connecting or flags: fix the cause. Retrying won't help.
- [ ] Reading rows, from the network: run it again. Nothing from the
      failed run is left to clean up. (Ch. 5)
- [ ] Privileges: grant on the whole database, not the table.
      (Ch. 2)
- [ ] From the backup script: read `.partial/dbdr.log`, then delete the
      `.partial` directory. (Ch. 7)
