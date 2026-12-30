# Appendix A — Reference Manual

This appendix brings together, in one place, everything the chapters
introduce one piece at a time: the commands and their flags, the
artifacts and their formats, and the type mappings. Where it and the
code disagree, the code is right, and this appendix needs fixing.

## A.1 Commands

```
dbdr [dump flags]                       dump one or more databases
dbdr restore [restore flags]            load artifacts into a server
dbdr list-databases [connection flags]  print database names, one per line
dbdr verify <manifest> [flags]          check a dump, or a restored database, against its manifest
dbdr decrypt --decrypt-key=<file> <file.enc>
                                        write the plain content of an encrypted file
dbdr --version | -version | -v          print version, commit, build date
```

Running `dbdr`, `dbdr restore` or `dbdr list-databases` with no
arguments prints that command's full help.

## A.2 The password

There is no password flag. In order, `dbdr` uses:

1. the file named by `--password-file`, if the flag is given: its one
   line, without the trailing newline. The file must be readable by its
   owner only; a file that group or others can read, a missing or empty
   file, and a file with more than one line are refused. Giving the flag
   while `DBDR_PASSWORD` is set is refused too;
2. the `DBDR_PASSWORD` environment variable, if it is set and not empty;
3. a prompt with echo turned off, if standard input is a terminal;
4. one line read from standard input, without its trailing newline.

## A.2a Encryption in transit

Every command encrypts its connections by default.

| `--tls` | Encrypts | Verifies the certificate | Notes |
|---|---|---|---|
| `verify-full` (default) | yes | chain and host name (or `--tls-server-name`), against `--tls-ca` or the system store | |
| `require` | yes | no | defeats eavesdropping, not an attacker in the middle |
| `disable` | no | no | prints `warning: --tls=disable: ...` to standard error |

There is no fallback. A TLS client never retries in plain text, and a
server that doesn't offer TLS is an error. TLS 1.2 is the minimum.
Every output file is created with mode `0600`.

## A.2b Encryption at rest

| Flag | On | Meaning |
|---|---|---|
| `--encrypt-to` | dump | PEM file with a public key (EC P-256, or RSA of 2048 bits or more); repeatable. Every file is encrypted to all of the keys as it is written, the native spool file under a key held only in memory. A private key is refused |
| `--decrypt-key` | `restore`, `verify`, `decrypt` | PEM file with a private key, readable by its owner only, without a passphrase. Given, every file must be encrypted |
| `--output`, `-o` | `decrypt` | write to this file (mode `0600`) instead of standard output |

An encrypted file is recognised by its content; its name ends in `.enc`.
`restore` and `decrypt` authenticate all of every file before they
connect or write.

```
file   := "DBDRENC" byte:version(1) uint32be:len header{len} chunk+
header := JSON: cipher, dbdr_version,
          recipients: [{key_id, alg, ephemeral?, wrapped}]
chunk  := nonce{12} ciphertext tag{16}      AES-256-GCM, 64 KiB of content each;
                                            the last may be shorter
```

Each chunk's additional data is the SHA-256 of everything before the
first chunk, the chunk's number as 8 bytes big-endian, and one byte: 1
for the last chunk, 0 for the others. `alg` is `RSA-OAEP-SHA256` or
`ECDH-P256-HKDF-SHA256-A256GCM`. `key_id` is the SHA-256 of the public
key's SPKI DER form. The design note,
`docs/design/0028-encrypt-to-public-key.md`, has the reasons.

## A.2c Object storage

A path `s3://<bucket>/<key>` names an object wherever a dump file is
named: `--output` and `--schema-output` (both in one bucket), restore's
`--schema` and `--data`, and the file of `verify` and `decrypt`. No part
of the key may be empty, `.` or `..`, except that an `--output` ending in
`/` is a prefix for the default name.

| Flag | On | Meaning |
|---|---|---|
| `--s3-endpoint` | all four | URL of a service other than AWS; also `AWS_ENDPOINT_URL` |
| `--s3-region` | all four | also `AWS_REGION` |
| `--s3-path-style` | all four | `true` or `false`; default `true` if there is an endpoint |
| `--s3-allow-http` | all four | accept an `http://` endpoint |
| `--s3-part-size` | dump | `5MiB` to `5GiB`; default 32 MiB, or four times the data's size over 10,000 parts if that is more |

The flags are refused when no path is an object. Credentials come from
the AWS SDK's usual places and never from a flag. Missing credentials or
settings are exit status 2; a service that cannot be reached or refuses
the first request is 3.

## A.3 Dump flags

| Flag | Alias | Default | Meaning |
|---|---|---|---|
| `--database` | `-db` | (required) | Database to dump. Several are comma-separated. `all` means every database `list-databases` would show, and can't be combined with names. |
| `--username` | `-un` | (required) | |
| `--hostname` | `-hn` | `localhost` | |
| `--port-number` | `-pn` | by engine and TLS: ClickHouse 9440 (9000 with `--tls=disable`), Postgres 5432, MySQL 3306 | |
| `--engine` | `-e` | `clickhouse` | `clickhouse`, `postgres` or `mysql` (a stub) |
| `--http-port` | | `8443` (`8123` with `--tls=disable`) | ClickHouse HTTP(S) port, used only for native data |
| `--tls` | | `verify-full` | `verify-full`, `require` or `disable` (A.2a) |
| `--tls-ca` | | system trust store | PEM file of CAs to trust |
| `--tls-server-name` | | `--hostname` | name to verify the certificate against |
| `--tls-cert`, `--tls-key` | | | PEM files of a certificate and its private key, to show a server that asks its clients for one; the key file must be readable by its owner only |
| `--only` | | both | `schema` or `data` |
| `--format` | `-fmt` | `sql` | `sql`, `native` or `portable` |
| `--output` | `-o` | see A.6 | |
| `--compress` | | `none` | `none`, `gzip` (also `gz`), or `zip` |
| `--encrypt-to` | | | encrypt every file to the public key in this file; repeatable (A.2b) |
| `--s3-...` | | | object storage (A.2c) |
| `--split-insert-size` | | single-row | rows per `INSERT` |
| `--data-compact` | | `true` | `false` puts one row per line, indented |
| `--rebuild-mv-data` | | `false` | leave out the rows of materialized views and their target tables; the views rebuild them on restore (A.8) |
| `--dump-mv-data` | | `true` | the default since v0.11, kept for older scripts; `=false` means `--rebuild-mv-data` |
| `--add-drop-statement` | | `false` | put `DROP ... IF EXISTS` before each `CREATE` |
| `--schema-output` | | | with `--only=data` and `-fmt=native` or `portable`: also write the schema to this path in the same run; on Postgres both come from one snapshot |
| `--require-table` | | | a table the dump must hold: name or shell pattern, repeatable or comma-separated; if the login cannot see it the dump stops before writing (exit 4) |
| `--manifest-checksums` | | off | record a server-computed checksum of every dumped table in the manifest |
| `--dry-run` | | off | connect, write nothing, report whether the dump could run (login, version, grants, size against free disk); exit 4 if a check fails; also on `restore` |
| `--result-json` | | | write one JSON result of the run to this file, `-` for stdout; on every command |
| `--include-table` | | | keep only the tables whose name matches this shell pattern; repeatable or comma-separated; a pattern that matches nothing is an error; also on `restore` |
| `--exclude-table` | | | leave out the tables whose name matches; what is left out is listed; also on `restore` |
| `--large-objects` | | `all`; `none` with `--include-table` | Postgres, `-fmt=native`: `all` or `none` of the database's large objects; a login that may not read every one is refused (exit 4); also on `restore` |
| `--strict-schema` | | `false` | Postgres: fail, before writing anything, if the database has objects a schema dump leaves out |
| `--password-file` | | | read the password from this file (A.2); also on `restore` and `list-databases` |
| `--fetch-batch-size` | | `100000` | rows per piece or range for large tables |
| `--fetch-retries` | | `5` | retries per piece on a network error; `0` means none |
| `--max-threads` | | server's | threads per query; on Postgres, processes counting parallel workers; also on `restore` and `verify` |
| `--max-memory` | | server's | ClickHouse: memory per query, e.g. `500MiB`; also on `restore` and `verify` |
| `--max-rate` | | none | bytes per second to and from the server, e.g. `20MB`, at least `256KiB`; also on `restore` and `verify` |
| `--resume` | | | state file of a dump that can be gone on with (A.3a) |
| `--base` | | | make an increment on top of the dump whose manifest this is (A.3b) |
| `--fingerprint-key` | | | Postgres with `--encrypt-to`: file with a secret of at least 32 characters, private to its owner (A.3b) |

Rules that `config.Parse` enforces:

- `--format=native` requires `--only=data` and refuses `--compress=gzip`.
- `--format=portable` requires `--only=schema` or `--only=data`.
- `--split-insert-size` and `--fetch-batch-size` must be positive when
  given. `--fetch-retries` must not be negative.
- For Postgres, `--format=sql` requires `--only=schema`. The SQL data
  path isn't implemented yet.
- `--max-memory` is refused for Postgres, which has no such limit.
- `--resume` requires `--output`, and `--only=data` with `native` or
  uncompressed `portable`; it is refused with `--dry-run`, and on a
  restore also with `--append`.
- `--base` requires `--only=data` and `--format=native`; for Postgres it
  implies `--manifest-checksums`, for ClickHouse it refuses
  `--rebuild-mv-data`. `--fingerprint-key` is refused where it
  would do nothing.

## A.3a The state file of `--resume`

JSON, mode `0600`, replaced as a whole after each finished table and
deleted at the end. `<file>.lock` beside it keeps a second run out. A run
is refused (exit 4) unless `state_version`, `command`, `dbdr_version` and every
entry of `settings` are its own.

| Key | In | Meaning |
|---|---|---|
| `settings` | both | what was asked for, and the server's ID; on a restore also each file's size and a hash of its first and last MiB |
| `runs` | both | when each run began |
| `finished_tables` | both | by `<database>/<table>`: a hash of the definition and the file it is in; on a restore the rows counted |
| `finished_databases`, `files`, `report`, `outputs`, `whole` | dump | the manifest so far, and how far each output is whole |
| `current` | restore | the table being loaded, which a later run empties |
| `steps`, `detached`, `stopped` | restore | how many schema statements were applied, by phase; ClickHouse views to attach again; those with `REFRESH`, to start again |

A file being written is `<name>.partial`. In an encrypted one, `version`
is 2: containers one after another, each with its own key and followed by
its length (8 bytes, big-endian, these included). The headers also have `file`, a random
ID that is the same in all, and `part`, counted from 0. The last byte of a
chunk's additional data is 1 at the end of the file, and 2 at the end of a
container that another follows.

## A.3b Increments

Every native dump has a random `dump_id`, in its manifest and in the
comment of each archive. With `--base`, the manifest and the comment also
name the base's (`base`, `base_id`), and the archive's format version is
2 or higher, so that a `dbdr` from before increments refuses it. The archive has one
more entry, `<db>/increment.json`:

```json
{"version": 1, "tables": [
  {"name": "events", "replaced": ["202612"], "gone": ["202511"]},
  {"name": "users", "whole": true},
  {"name": "countries"}
]}
```

Every table the database had is listed: with all its rows here (`whole`),
with some partitions here (`replaced`) or no longer there (`gone`), or
unchanged (neither). In the manifest, a table has:

| Key | Engine | Meaning |
|---|---|---|
| `definition` | ClickHouse | SHA-256 of the table's UUID and definition |
| `partitions` | ClickHouse | `id` and `fingerprint` of each: SHA-256 of the UUID and each active part's rows and checksum (`hash_of_all_files`). No fingerprint: it was written to during the dump, and the next increment dumps it |
| `fingerprint` | Postgres | HMAC-SHA-256 of the table's name, definition and checksum, under the key whose fingerprint is `fingerprint_key_id`; left out of an encrypted dump without a key |
| `held` | both | `none` or `partitions` if the increment does not hold all of the table. `rows` and `checksum` are of the whole table in any case |

A database that the base does not have gets a full archive.

## A.4 Restore flags

| Flag | Alias | Default | Meaning |
|---|---|---|---|
| `--username` | `-un` | (required) | |
| `--hostname` | `-hn` | `localhost` | |
| `--port-number` | `-pn` | by engine and TLS, as for a dump | the destination engine's port |
| `--http-port` | | `8443` (`8123` with `--tls=disable`) | ClickHouse HTTP(S) port, for native data |
| `--tls`, `--tls-ca`, `--tls-server-name`, `--tls-cert`, `--tls-key` | | `verify-full` | as for a dump (A.2a) |
| `--engine` | `-e` | `clickhouse` | the destination engine |
| `--schema` | `-s` | | a `.sql` or a `.dbschema` file |
| `--data` | `-d` | | a `.zip` or a `.dbdata` file |
| `--increment` | | | an increment to apply on top of `--data`; repeat it for each, in order; not with `--append` (A.3b) |
| `--database` | `-db` | the schema's name | destination database, created by a portable schema restore if it doesn't exist; required for a `.dbdata` given without a schema |
| `--fetch-retries` | | `5` | |
| `--max-threads`, `--max-memory`, `--max-rate` | | | as for a dump |
| `--append` | | off | add to tables that already hold rows, or that something else is writing to; native and portable. Not for repeating a load that failed: `TRUNCATE` the tables |
| `--resume` | | | state file of a restore that can be gone on with (A.3a) |
| `--section` | | all | Postgres: apply only `pre-data` or `post-data` of the schema file (`post-data` includes owners and grants; not with `--data`) |
| `--no-owner` | | off | Postgres: leave out `ALTER ... OWNER TO`; the restoring login owns everything, large objects too |
| `--no-privileges` | `--no-acl` | off | Postgres: leave out `GRANT` and `REVOKE`, and privileges on large objects |
| `--fire-triggers` | | off | Postgres: load rows with the destination's triggers firing; by default they are switched off for the load |
| `--include-table`, `--exclude-table` | | | as for a dump; on `--data` only |
| `--large-objects` | | as for a dump | Postgres: `all` or `none` of the large objects in `--data`; a number that is taken at the destination refuses the restore (exit 4) |
| `--dry-run` | | off | connect, change nothing, report whether the restore could run (login, version pair, grants, empty destination, ClickHouse free disk); exit 4 if a check fails |
| `--result-json` | | | as for a dump |
| `--password-file` | | | as for a dump (A.2) |
| `--decrypt-key` | | | private key for a dump made with `--encrypt-to` (A.2b) |

At least one of `--schema` and `--data` is required. If both are
given, both must be portable or both same-engine.

## A.5 list-databases flags

`--username`/`-un` (required), `--hostname`/`-hn`, `--port-number`/`-pn`
(default chosen by engine and TLS), `--engine`/`-e`, and the three TLS
flags (A.2a). It leaves out
`system`, `information_schema` and `default` on ClickHouse, and
`template0` and `template1` on Postgres.

## A.5a verify flags

`dbdr verify <manifest>` checks the dump's files: present, of the
recorded size, with the recorded SHA-256. It needs no server.

| Flag | Alias | Default | Meaning |
|---|---|---|---|
| `--username` | `-un` | | connect, and also check a database restored from the dump: each table present, with the recorded rows and (same engine, if recorded) checksum, and the large objects; not owners, privileges or comments |
| `--hostname`, `--port-number`, `--tls`..., `--password-file` | | as for a dump | |
| `--max-threads`, `--max-memory`, `--max-rate` | | | as for a dump |
| `--engine` | `-e` | the dump's own | the engine of that server |
| `--database` | `-db` | the dump's own | the name the dump's one database was restored under |
| `--decrypt-key` | | | also check that this key opens every encrypted file, and compare the encrypted checksums (A.2b) |
| `--strict` | | off | fail on a row count that differs from one the manifest marks `rows_exact: false` |
| `--result-json` | | | as for a dump; with `-`, the check lines go to standard error |

## A.6 Artifacts and their names

| Artifact | Contents | Default name |
|---|---|---|
| `.sql` | `CREATE` and/or `INSERT` text | `<db>_<ts>.sql` (one database), `dbdr_<ts>_<db>.sql` (several) |
| `.sql.gz`, `.sql.zip` | the same, compressed as written | the extension is added to whatever name is used |
| `.zip` (native) | one `<db>/<table>.native` entry per table with data; for Postgres the table part is `<schema>.<table>`; `<db>/largeobjects.list` and `<db>/largeobjects.data` if the database has large objects | `dbdr_native_<ts>.zip` |
| `.zip` (increment) | as above, for the tables and partitions that changed, and `<db>/increment.json` (A.3b) | the same |
| `.dbschema` | the schema IR as JSON (A.9) | `dbdr_portable_<ts>.dbschema` |
| `.dbdata` | portable rows (A.10); small tables grouped | `dbdr_portable_<ts>.dbdata` |
| `<base>_<table>.dbdata` | one large table's rows; `<table>` is the section's name (A.10) | next to the base file |
| `<name>.enc` | any of the above, encrypted (A.2b) | added to the file's name after every other extension |
| `<output>.manifest.json` | the record of the dump: versions, tables with rows, bytes and duration, what was left out, files with size and SHA-256; mode 0600 | beside the output, written last; never encrypted, but in an encrypted dump its table checksums are (`sealed_checksums`), and `encryption` lists the key ids. A dump that was resumed has `resumed`, and on Postgres `not_one_moment` for each database read in several snapshots |

`<ts>` is `yyyymmdd_hhmmss` in local time. When several databases are
dumped, `_<db>` is inserted before the extension of every per-database
file.

## A.7 What each format includes

| | `sql` (CH) | `sql` (PG) | `native` | `portable` |
|---|---|---|---|---|
| Tables | yes | yes | data only | yes |
| Views | yes | yes | no data | **omitted** |
| Materialized views | yes | `WITH NO DATA` | no data | **omitted** |
| MV target tables' rows | yes, unless `--rebuild-mv-data` | n/a | yes, unless `--rebuild-mv-data` | yes |
| Partitioned tables (PG) | n/a | parent with `PARTITION BY`, partitions attached | rows under the partitions only | one table, every row; partitions omitted |
| Sequences, owned and standalone | n/a | `CREATE` + `setval` | n/a | omitted |
| Constraints, indexes | in DDL | yes; those that are `NOT VALID` after the rows | n/a | `OrderKey` only, as a plain index |
| `MATERIALIZED` columns (CH) | in DDL, with their values | n/a | their values | ordinary columns with their values |
| `ALIAS`, `EPHEMERAL` columns (CH) | in DDL | n/a | no data | omitted, with a note |
| Comments | in DDL | yes, on every object that is written | n/a | of columns, plus origin marker |
| Extensions, collations, functions, triggers, enum/domain/range/composite types, row-level policies, grants, owners (PG) | n/a | yes; roles themselves are not | n/a | **omitted** |
| Objects of an extension (PG) | n/a | not written, `CREATE EXTENSION` makes them; privileges, sequence values and your own triggers on them are | the rows the extension marks as yours; tables with others are named | every table, as any other |
| Rules, casts, operators and their classes, statistics, event triggers, publications, subscriptions, text search objects, foreign tables, default privileges, tablespaces, settings of the database, indexes on materialized views (PG) | n/a | **not written**; listed by name at dump time and in the file's header; `--strict-schema` fails instead | n/a | **omitted** |
| Large objects (PG) | n/a | **not written**; the file says how many there are | yes, with number, owner, privileges and comment | **not written**; the dump says how many |
| Restorable into | same engine | same engine | same engine | any engine |

## A.8 SQL dump layout (ClickHouse)

| Mode | Order of statements |
|---|---|
| `--only=schema` | `CREATE DATABASE`, then every `CREATE` in dependency order |
| `--only=data` | every `INSERT` in dependency order; no DDL |
| default | for each entity in order: its `CREATE`, then its `INSERT`s |
| `--rebuild-mv-data` | `CREATE DATABASE`, every `CREATE`, a `-- Data` banner, every `INSERT`; MVs and their targets have no rows |

With `--add-drop-statement`, a full dump also begins with a block that
drops the views first, and each `CREATE` is preceded by its `DROP`.

A file with rows begins its data with `SET date_time_input_format =
'best_effort'`. The values are the text the server itself writes for them,
with times as `2026-01-02T03:04:05Z`, which does not depend on a time zone.

## A.9 The .dbschema format

JSON for `schema.Database`:

```json
{
  "format_version": 1,
  "dbdr_version": "v0.13.1",
  "Name": "shop",
  "Tables": [
    {
      "Schema": "public",
      "Name": "orders",
      "Columns": [
        { "Name": "id",
          "Type": { "Kind": "int", "Width": 64 },
          "Nullable": false,
          "Default": { "SourceDialect": "postgres",
                       "Text": "nextval('orders_id_seq'::regclass)" } }
      ],
      "OrderKey": ["id"]
    }
  ]
}
```

`Schema`, `Width`, `Precision`, `Scale`, `Elem`, `Default`, `Comment`
and `OrderKey` are left out when they are empty. `format_version` and
`dbdr_version` are absent from a file written by v0.12 or earlier, which
is read as version 0.

## A.10 The .dbdata format

```
stream := [header] table* 0x00
header := "DBDR" uvarint:format_version str:dbdr_version
table  := 0x01 str:name uvarint:ncols column{ncols} row* 0x00
column := str:name str:kind uvarint:width uvarint:prec uvarint:scale
          byte:hasElem [column:elem] byte:nullable
row    := 0x01 value{ncols}
value  := 0x00 | 0x01 payload
str    := uvarint:len byte{len}
```

| Kind | Payload |
|---|---|
| `int`, `uint` | 8 bytes, big-endian |
| `float` | 8 bytes, big-endian IEEE 754 |
| `bool` | 1 byte |
| `datetime` | 8 bytes, big-endian Unix nanoseconds. Version 6: 8 bytes, big-endian Unix seconds, then 4 bytes, nanoseconds; the largest and smallest number of seconds are `infinity` and `-infinity` |
| `date` | the same, of midnight UTC of the calendar date |
| `string`, `bytes`, `uuid`, `inet`, `json`, `decimal` | `str` |
| `array` | `uvarint:count`, then `count` payloads of the element kind. Version 6: `count` values, each with its NULL flag |

A stream written by v0.12 or earlier has no header and starts with a
table's `0x01` or the final `0x00`; neither is `D`, so one byte tells a
reader which it has. `dbdr restore` refuses a `format_version` greater
than the newest it knows (6) before it connects to the server. The native
archive carries the same two values as its zip comment, and the
`.dbschema` as two JSON fields.

| `format_version` | Written for |
|---|---|
| 1 | every file that needs no higher one |
| 2 | a native archive that is an increment (A.3b) |
| 3 | a portable dump with names as in the next table |
| 4 | a native ClickHouse archive, also an increment, with the rows of a materialized view that has no `TO` table |
| 5 | a native archive with a PostgreSQL schema that has a `.` or `%` in its name, or of a database whose name has a `/` or `%`. In the names of its entries, and in the tables of `columns.json` and `increment.json`, a schema's `%` and `.` are `%25` and `%2E`, and a database's `%` and `/` are `%25` and `%2F` |
| 6 | a portable dump with a date or time outside 1677-09-22 to 2262-04-11, an array of arrays from PostgreSQL, a NULL inside an array, or a `numeric` without a precision |

A file has the highest version it needs. The manifest has the highest of
the run; one of several archives beside it can have a lower one.
The comment of a ClickHouse archive made with `--rebuild-mv-data` has
`"rebuild_mv_data":true` as well: restore then lets views fire into
databases that the archive does not hold.

The `name` of a table is, by format version:

| `format_version` | `name` | Written for |
|---|---|---|
| none, 1 | the table's name, as it is | ClickHouse, and PostgreSQL if every table is in `public` |
| 3, 6 | `schema.table`, or `table` from ClickHouse, with `%` `.` `/` `\` and NUL inside a part written `%25` `%2E` `%2F` `%5C` `%00` | PostgreSQL if a table is elsewhere or its name has one of these; ClickHouse if a table's name has a `/`, `\` or NUL; every dump of version 6 |

Version 2 is the native archive of an increment, never a `.dbdata` file.

## A.11 Type mapping

| Kind | from ClickHouse | to ClickHouse | from Postgres | to Postgres |
|---|---|---|---|---|
| `int` 8/16/32/64 | `Int8`…`Int64` | `Int<w>` | `smallint`, `integer`, `bigint` | `smallint`, `integer`, `bigint` |
| `uint` 8/16/32/64 | `UInt8`…`UInt64` | `UInt<w>` | (only via origin marker) | `smallint`, `integer`, `bigint`, `numeric(20,0)` |
| `float` 32/64 | `Float32`, `Float64` | `Float<w>` | `real`, `double precision` | `real`, `double precision` |
| `decimal` | `Decimal(p,s)` | `Decimal(p,s)`; `Decimal(p-s,0)` for a negative scale; `String` without a precision | `numeric(p,s)`, `numeric` | `numeric(p,s)`, `numeric` |
| `string` | `String`, `Enum8/16` | `String` | `text`, `character varying`, `character` | `text` |
| `bytes` | `FixedString(n)` | `String` | `bytea` | `bytea` |
| `bool` | `Bool` | `Bool` | `boolean` | `boolean` |
| `date` | `Date`, `Date32` | the same; `Date32` from Postgres | `date` | `date` |
| `datetime` | `DateTime`, `DateTime64(p)` | the same; `DateTime64(p, 'UTC')` from Postgres, where `p` is 6 if the column has none | `timestamp…` (with or without zone) | `timestamp` |
| `uuid` | `UUID` | `UUID` | `uuid` | `uuid` |
| `inet` | `IPv4`, `IPv6` | `String` | `inet`, `cidr` | `inet` |
| `json` | — | `String` | `json`, `jsonb` | `jsonb` |
| `array` | `Array(T)` | `Array(T)`, `Array(Nullable(T))`, `Array(Array(T))`; never `Nullable(Array(T))` | `T[]` | `T[]` |

`Nullable(T)` and `LowCardinality(T)` are unwrapped. Anything not
listed becomes `string`, with a warning, and its values are the server's
own text. In the `.dbschema`, `Width` of a `date` is 16 or 32, of a
`datetime` 32 (`DateTime`) or 64, with `Precision` its digits of a second,
and of an `inet` 32 or 128. `Nullable` of an `Elem` says that it may be
NULL. A file by v0.23.1 or earlier has none of these; if it is from
Postgres, its dates and times become `Date32` and `DateTime64(6, 'UTC')`,
and if not, `Date` and `DateTime`.

## A.12 Portable defaults

Recognized, ignoring case and surrounding spaces: `now()`,
`current_timestamp` (rendered as `now()`), `true`, `false`, `1`, `0`.
Every other default is dropped with a warning. On Postgres, a column
whose default was dropped also becomes nullable.

## A.13 Exit status

An error prints `dbdr: <error>` on standard error and exits with the
status of its class. The numbers are stable: a class keeps its number
across releases.

| Exit | Class | Meaning |
|---|---|---|
| `0` | `ok` | success, or help was printed |
| `1` | `error` | an error of no more specific class |
| `2` | `usage` | the command line cannot be run; also an encrypted file without `--decrypt-key` |
| `3` | `connect` | the server could not be reached or refused the login |
| `4` | `refused` | declined before changing anything: a destination that holds rows, a `--require-table` table not visible, `--strict-schema`, a table pattern that matches nothing, a failed `--dry-run` check |
| `5` | `connection_lost` | an open connection broke during the run, beyond the retries |
| `6` | `archive` | a dump file cannot be read: truncated, corrupt, not a dbdr file, a newer format version, encrypted to another key |
| `7` | `verify_failed` | `dbdr verify` found a difference |

`--result-json` writes the class by name, with the message, the
tables handled and the files written (the layout is in the README,
"Result JSON and exit status").

A dump that fails has removed every file it created and writes no
manifest. Files that belong to databases which finished earlier in a
multi-database run are kept, without a manifest.
