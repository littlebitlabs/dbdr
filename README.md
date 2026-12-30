# dbdr

A dependency-ordered database dump utility. Connects to a database, introspects
its schema, and writes a single `.sql` file containing `CREATE` statements
(and, unless `--only=schema` is set, `INSERT` statements) ordered so
that every table is created before any view or materialized view that
depends on it. Every dump (other than `--only=data`, which assumes the
destination already has one) opens with `CREATE DATABASE IF NOT EXISTS`,
so replaying it works against a destination that doesn't have the
database at all yet, not just one that's merely missing tables.

Currently implemented: **ClickHouse** (native TCP protocol, full
`--format=sql` and `--format=native`) and **Postgres** (via
[`pgx`](https://github.com/jackc/pgx) -- schema dump and `--format=native`
are implemented; `--format=sql`'s data path is not yet). MySQL is wired
into the CLI and backend registry but not yet implemented.

## The book: *Hacking dbdr*

The full guide to `dbdr` is a two-volume book, best read on the Littlebit
Labs website:

- **[Volume I, Inside dbdr](https://littlebitlabs.com/docs/dbdr/vol-1)**:
  how the program works, for people who want to change it.
- **[Volume II, dbdr in Production](https://littlebitlabs.com/docs/dbdr/vol-2)**:
  backups, restores, moves between engines, and proving that a copy is
  right, for people who run it.

The Markdown source of the book lives in [`book/`](book/README.md).

## Install

Prefer the binaries on the
[releases page](https://github.com/littlebitlabs/dbdr/releases). Each
release is built with a supported Go and scanned with `govulncheck`
before it's published, and every asset carries signed build provenance:

```
gh attestation verify dbdr_<version>_<os>_<arch>.tar.gz --repo littlebitlabs/dbdr
```

To check it on a machine without a network, take two more files there:
the release's `dbdr_<version>_provenance.sigstore.json` (since v0.21.1),
and the keys GitHub and Sigstore sign with, which any machine with a
network can fetch:

```
gh attestation trusted-root > trusted_root.jsonl      # with a network

gh attestation verify dbdr_<version>_<os>_<arch>.tar.gz --repo littlebitlabs/dbdr \
  --bundle dbdr_<version>_provenance.sigstore.json --custom-trusted-root trusted_root.jsonl
```

The second command needs the `gh` tool, but no login and no network. Get
`trusted_root.jsonl` from GitHub yourself, not from whoever gave you the
archive: everything rests on it. Fetch it again now and then; the keys
change, and an old file does not know the new ones.

`go install github.com/littlebitlabs/dbdr/cmd/dbdr@latest` also works,
but it builds with your own Go, so your Go decides which standard-library
fixes the binary gets. Use a supported Go release (one of the two newest).
`dbdr --version` on such a binary reports the module version it was
installed at and the Go release that built it; a plain `go build` in a
checkout reports the commit, and `-dirty` if the tree had uncommitted
changes.

## Usage

```
dbdr -db=<database> -un=<username> [options]
```

Long-form flags take two dashes (`--database`); short aliases take one
(`-db`). Both `-flag` and `--flag` work for any flag in Go's `flag`
package -- the single/double distinction here is just the documented style,
matching the convention most CLIs use to visually separate long names from
short aliases. Frequently-used flags have a short alias; advanced/rare ones
only have the long form, so you type a descriptive name instead of
memorizing a code.

**Password:** never a flag, never visible in `ps` or shell history. Checked
in order -- the file named by `--password-file`, the `DBDR_PASSWORD`
environment variable, an interactive prompt with echo off (if stdin is a
terminal), or a line read from stdin (if piped, e.g. `echo "$SECRET" |
dbdr ...`).

`--password-file=<path>` works on a dump, `restore` and `list-databases`.
The file holds the password on one line; its trailing newline is removed
and nothing else is. It must be readable by its owner only (`chmod 600`,
or `defaultMode: 0400` on a mounted Kubernetes secret): a file that group
or others can read is refused, as are a missing or empty file and a file
with more than one line. `--password-file` together with `DBDR_PASSWORD`
is refused. Unlike the environment variable, a password read from a file
is not in the process environment (`/proc/<pid>/environ`, a container's
inspect output).

## Flags

| Flag | Alias | Description |
|---|---|---|
| `--database` | `-db` | Name of the database to dump; comma-separated for multiple (`-db=a,b,c`), or `all` to dump every database on the server |
| `--username` | `-un` | Username to connect with (required) |
| `--hostname` | `-hn` | Host/IP of the database server (default `localhost`) |
| `--port-number` | `-pn` | Port to connect on (default `9440` for ClickHouse with TLS, `9000` with `--tls=disable`; `5432` for Postgres; `3306` for MySQL) |
| `--tls` | | `verify-full` (default: encrypt and verify the server certificate) \| `require` (encrypt, don't verify) \| `disable` (plain text, with a warning) -- see [Encryption in transit](#encryption-in-transit---tls) |
| `--tls-ca` | | PEM file of CA certificates to trust (default: the system trust store) |
| `--tls-server-name` | | Name to verify the server certificate against, when it differs from `--hostname` (e.g. through a tunnel) |
| `--tls-cert`, `--tls-key` | | PEM files of a certificate and its private key, to show a server that asks its clients for one. The key file must be readable by its owner only |
| `--engine` | `-e` | `clickhouse` \| `postgres` \| `mysql` (default `clickhouse`) |
| `--only` | | `schema` (`CREATE` statements, no data) or `data` (`INSERT`/native-format data, no `CREATE`/`DROP`; assumes schema already exists at the destination); unset dumps both |
| `--format` | `-fmt` | `sql` (portable `INSERT` statements, default; ClickHouse only for now -- see below) \| `native` (the database's own binary wire format -- ClickHouse's `Native` format or Postgres's binary `COPY` format -- fastest, but tied to that engine; requires `--only=data` -- see below) \| `portable` (engine-neutral IR + binary rows; the only format restorable into a *different* engine than it was dumped from; requires `--only=schema` or `--only=data` -- see [Cross-engine dumps](#cross-engine-dumps---formatportable) below) |
| `--output` | `-o` | Output file path (default `<database>_<timestamp>.sql`, with `.gz`/`.zip` appended automatically when `--compress` is set, and `_<database>` inserted per file when dumping multiple databases) |

Advanced (long form only -- these have sensible defaults, most runs never
need to touch them):

| Flag | Description |
|---|---|
| `--http-port` | HTTP(S) port for ClickHouse's `--format=native` raw data streaming (default `8443` with TLS, `8123` with `--tls=disable`); unused for Postgres, which streams over the same connection as everything else |
| `--add-drop-statement` | Precede each `CREATE` with `DROP ... IF EXISTS` (default `false` -- see below) |
| `--schema-output` | With `--only=data` and `--format=native` or `portable`: also write the schema to this path in the same run. On Postgres both files then come from one snapshot -- see [One snapshot (Postgres)](#one-snapshot-postgres) |
| `--require-table` | A table the dump must hold (name or shell pattern; repeatable or comma-separated). If the login cannot see it, the dump fails before it writes anything -- see [The manifest and `dbdr verify`](#the-manifest-and-dbdr-verify) |
| `--manifest-checksums` | Also record a server-computed checksum of every dumped table in the manifest (one more read of each table) |
| `--dry-run` | Connect, write nothing, and report whether the dump could run -- see [Dry run](#dry-run---dry-run). Also on `restore` |
| `--result-json` | Write one JSON result of the run to this file (`-` for stdout) -- see [Result JSON and exit status](#result-json-and-exit-status). Also on `restore`, `verify` and `list-databases` |
| `--include-table`, `--exclude-table` | Dump only, or leave out, the tables whose name matches a shell pattern; also on `restore` -- see [Choosing tables](#choosing-tables---include-table-and---exclude-table) |
| `--large-objects` | Postgres with `--format=native`: `all` or `none` of the database's large objects; also on `restore` -- see [Large objects (Postgres)](#large-objects-postgres) |
| `--strict-schema` | Postgres: fail, before writing anything, if the database has objects a schema dump leaves out (see [Known limitations](#known-limitations)); by default they are listed by name and the dump goes on |
| `--password-file` | Read the password from this file; see **Password** above |
| `--split-insert-size` | Rows per multi-row `INSERT` statement; unset (or `0`) means single-row `INSERT`s, any positive value groups that many rows per statement |
| `--data-compact` | `true` (default) = compact/machine-friendly single-line INSERTs, `false` = pretty/human-readable, one row per line |
| `--rebuild-mv-data` | Leave out the data of materialized views and of the tables they write to, and let the views rebuild it on restore (default `false`: that data is dumped like any other table's -- see below) |
| `--dump-mv-data` | The default since v0.11; still accepted so older scripts keep working. `--dump-mv-data=false` means `--rebuild-mv-data` |
| `--fetch-batch-size` | Rows fetched per query for tables with a usable sorting key (default 100000) -- see below |
| `--fetch-retries` | Retry attempts per chunk on a network error before giving up (default 5). An error the server itself reports is never retried |
| `--max-threads`, `--max-memory`, `--max-rate` | Limit the load on the server: threads per query, memory per query (ClickHouse), bytes per second. Also on `restore` and `verify` -- see [Limiting the load](#limiting-the-load---max-threads---max-memory---max-rate) |
| `--resume` | Keep the state of the dump in this file, so that an interrupted dump can be finished. Also on `restore` -- see [Resuming](#resuming-an-interrupted-dump-or-restore---resume) |
| `--base` | Make an increment: dump only what changed since the dump whose manifest this is -- see [Incremental backups](#incremental-backups---base-and---increment) |
| `--fingerprint-key` | Postgres with `--encrypt-to`: the file with the secret that lets an increment see what changed -- see [Incremental backups](#incremental-backups---base-and---increment) |
| `--compress` | Compress the output as it's written: `none`, `gzip`, `zip` (default `none`) |
| `--encrypt-to` | Encrypt every file, as it is written, to the public key in this PEM file; repeatable -- see [Encrypted dumps](#encrypted-dumps---encrypt-to) |
| `--s3-endpoint`, `--s3-region`, `--s3-path-style`, `--s3-allow-http`, `--s3-part-size` | Settings for `s3://` paths. All but the last also on `restore`, `verify` and `decrypt` -- see [Object storage](#object-storage-s3) |

Two more flags exist outside the tables above because they short-circuit
before any of the flags above are even parsed:

| Flag | Alias | Description |
|---|---|---|
| `--help` | `-h` | Print full usage (grouped flags, the raw flag list, and examples) and exit. Also shown for a bare `dbdr` with no arguments. |
| `--version` | `-v` | Print the build's version, commit, and build date, and exit |

`dbdr` also has four subcommands, each with its own independent flag set
(run any of them with no arguments for its full reference): `dbdr restore`
(see [Fastest dumps](#fastest-dumps---formatnative-and-dbdr-restore)
below), `dbdr verify` (see [The manifest and `dbdr
verify`](#the-manifest-and-dbdr-verify)), `dbdr decrypt` (see [Encrypted
dumps](#encrypted-dumps---encrypt-to)) and `dbdr list-databases` (see
below).

## Examples

```sh
# List databases on a server before deciding what to dump
dbdr list-databases -un=default -hn=10.0.0.5

# Single database, split-insert batches of 200, pretty-printed, gzip-compressed
dbdr -db=analytics -un=default -hn=10.0.0.5 -pn=9440 \
  --split-insert-size=200 --data-compact=false --compress=gzip -o=analytics_dump.sql

# Multiple databases -> one file per database (always split)
dbdr -db=analytics,billing,logs -un=default

# Fastest possible dump (ClickHouse): structure as SQL, data as one Native-format zip
dbdr -db=analytics -un=default --only=schema -o=schema.sql
dbdr -db=analytics -un=default --only=data -fmt=native -o=native_dump.zip

# ...and restoring that pair into another ClickHouse server
dbdr restore -un=default -hn=10.0.0.6 \
  --schema=schema.sql --data=native_dump.zip

# Same fastest-path pattern against Postgres (schema dump + --format=native
# are implemented; --format=sql's data path isn't yet -- see below)
dbdr -db=analytics -un=postgres -e=postgres --only=schema -o=schema.sql
dbdr -db=analytics -un=postgres -e=postgres --only=data -fmt=native -o=native_dump.zip
dbdr restore -un=postgres -hn=10.0.0.6 -e=postgres \
  --schema=schema.sql --data=native_dump.zip
```

Run `dbdr` with no arguments for the full flag reference and more examples.

## Encryption in transit: `--tls`

Every connection is encrypted with TLS and the server's certificate is
verified, by default, on every engine and for every command (dump,
`restore`, `list-databases`):

| `--tls` | Meaning |
|---|---|
| `verify-full` (default) | Encrypt, and verify the certificate chain and host name. Use `--tls-ca` for a private CA, and `--tls-server-name` when connecting through a tunnel to a name the certificate doesn't carry. |
| `require` | Encrypt, but don't verify the certificate. Protects against eavesdropping, not against an attacker in the middle. |
| `disable` | Plain text. The password and every row are readable on the network. `dbdr` prints a warning. |

For ClickHouse, TLS uses the secure ports: `9440` for the native protocol
and `8443` for HTTPS (native data), unless `-pn` / `--http-port` say
otherwise. With `--tls=disable` the defaults are `9000` and `8123`.
Postgres negotiates TLS on its usual port, `5432`. There is no
`prefer`/`allow` mode: a server that doesn't offer TLS is an error, never
a silent fallback to plain text.

```bash
# A server whose certificate is signed by an internal CA
dbdr -db=shop -un=dumper -hn=ch.internal --tls-ca=/etc/dbdr/ca.pem --only=schema -o=schema.sql

# A local test server with no TLS (never across a network you don't control)
dbdr -db=shop -un=default --tls=disable --only=schema -o=schema.sql
```

Dump files are created readable by their owner only (`0600`), whatever
the umask.

## Encrypted dumps: `--encrypt-to`

`--encrypt-to=<public key file>` encrypts every file of a dump as it is
written. No plain file exists at any time: not the output, not the
schema file of `--schema-output`, not the spool file of a native dump,
and not after a failure or a `kill -9`. The host that takes the dump
needs only the public key and cannot decrypt what it wrote.

```sh
# Once, on the machine that will restore. Keep backup.key off the backup host.
(umask 077; openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out backup.key)
openssl pkey -in backup.key -pubout -out backup.pub

# On the backup host
dbdr -db=shop -un=dumper --only=data -fmt=native -o=data.zip \
  --schema-output=schema.sql --encrypt-to=backup.pub
# writes schema.sql.enc, data.zip.enc and data.zip.manifest.json

# On the machine that restores
dbdr restore -un=restorer --decrypt-key=backup.key -s=schema.sql.enc -d=data.zip.enc
```

- **Keys** are PEM files: EC P-256, or RSA of 2048 bits or more (3072 is
  better for backups kept for years). Repeat `--encrypt-to` to encrypt to
  several; any one of the private keys decrypts. Use a second key, kept
  offline: **without a private key the dump is lost**. A private key file
  must be readable by its owner only, and cannot have a passphrase.
- **Restore** checks every encrypted file from start to end before it
  connects to the server. A wrong key, or a file that was altered,
  reordered or cut short, ends it there with exit status 6. The files are
  decrypted in memory; nothing plain is written to disk. With
  `--decrypt-key`, a plain file is refused.
- **`dbdr decrypt --decrypt-key=backup.key <file.enc>`** writes the plain
  content to stdout, or with `-o` to a private file. It is for rows
  dumped as SQL text, which `dbdr restore` does not load:
  `dbdr decrypt --decrypt-key=backup.key shop.sql.gz.enc | gunzip | clickhouse client`.
- **The manifest stays readable**, so the backup host can run `dbdr
  verify`. It shows database and table names, row counts, sizes, server
  version, times, and the ids of the keys; no row and no value. The
  checksums of `--manifest-checksums` say something about content, so
  they are encrypted inside it. `dbdr verify --decrypt-key` also checks
  that a key opens every file, and compares the checksums.
- **What it does not do:** it does not prove who wrote a file. Anyone
  with the public key can make a valid encrypted dump, so control who can
  write where the dumps are kept.

Each file has its own AES-256-GCM key, wrapped to each public key with
RSA-OAEP or with ECDH on P-256. These are FIPS-approved algorithms from
Go's standard library, and the code runs with `GODEBUG=fips140=only`;
dbdr itself is not a validated module. The format and the reasons for it
are in [`docs/design/0028-encrypt-to-public-key.md`](docs/design/0028-encrypt-to-public-key.md).
Encrypted files need v0.16.1 or later to restore, and those of a dump made
with `--resume` v0.19.1.

## Object storage: `s3://`

`--output` and `--schema-output` may name an object in a bucket of Amazon
S3 or of a service that speaks its protocol, and so may the files given
to `dbdr restore`, `dbdr verify` and `dbdr decrypt`:

```sh
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... AWS_REGION=eu-west-1

dbdr -db=shop -un=dumper --only=data -fmt=native --encrypt-to=backup.pub \
  -o=s3://backups/shop/data.zip --schema-output=s3://backups/shop/schema.sql

dbdr verify s3://backups/shop/data.zip.manifest.json
dbdr restore -un=restorer --decrypt-key=backup.key \
  -s=s3://backups/shop/schema.sql.enc -d=s3://backups/shop/data.zip.enc
```

An `--output` that ends in `/` is a prefix, and the file gets its default
name under it.

- **Nothing appears before the dump is whole.** Files are uploaded in
  parts while they are written, and become objects only when every file
  of the run is finished; the manifest comes last. After a failure, an
  interrupt or a SIGTERM the uploads are aborted, and an older object of
  the same name keeps its content.
- **After a `kill -9` or a power cut** there is no object either, but the
  service keeps, and charges for, the parts already sent. Give the bucket
  a lifecycle rule that aborts incomplete multipart uploads after a few
  days.
- **Little local disk.** SQL and portable dumps use none. A native dump
  has a spool file in the temporary directory (`TMPDIR`), encrypted under
  a key that is only in memory, of at most 1 GiB or half of the free
  space. A single range larger than that (a big table whose key cannot be
  split) is uploaded as it arrives, and a lost connection during it fails
  the dump instead of being retried.
- **Memory.** Two upload parts are held in memory: 32 MiB each, or more
  if the database is so large that S3's limit of 10,000 parts calls for
  it. `--s3-part-size` sets another size, from `5MiB` to `5GiB`.
- **Credentials are never a flag.** They come from the `AWS_*` variables,
  the AWS credentials file (`AWS_SHARED_CREDENTIALS_FILE`, readable by
  its owner only), a web identity token, or the role of the container or
  machine. A dump needs `s3:PutObject` and `s3:AbortMultipartUpload`
  only, so a backup host need not be able to read any backup. With
  `s3:DeleteObject` as well, dbdr can also take back objects if the very
  last step of a run fails; without it, it names them. A restore needs
  `s3:GetObject`, and `s3:ListBucket` for portable data.
- **Another service** than Amazon's is named with `--s3-endpoint` or
  `AWS_ENDPOINT_URL`. The bucket then goes into the URL's path, unless
  `--s3-path-style=false`. An `http://` endpoint is refused without
  `--s3-allow-http`. `AWS_CA_BUNDLE` names a private CA. For a service
  that rejects SHA-256 checksums on uploads, set
  `AWS_REQUEST_CHECKSUM_CALCULATION=when_required`.
- **A restore** reads objects in pieces, in memory, and stops if one is
  replaced while it is read.
- `--max-rate` limits the exchange with the database, not with the
  bucket; an upload is no faster than the rows arrive. `--dry-run` starts
  and aborts an upload, which proves that the bucket can be written.

The design is in [`docs/design/0037-s3-storage.md`](docs/design/0037-s3-storage.md).
CI tests it against MinIO, not against Amazon's own service.

## Multiple databases: `--database`/`-db`

`-db` accepts a comma-separated list (`-db=a,b,c`). Each database is
introspected and dumped independently -- dependency ordering, the
materialized-view handling below, and everything else in this document
applies per database; nothing is shared or ordered *across* databases.
Each database gets its own output file, named by inserting `_<database>`
before the extension of `--output` (or the computed default). A `/` or `\`
in the database's name is written `%2F` or `%5C` there.

`-db=all` dumps every database on the server, resolved the same way as
`dbdr list-databases` (so `system`/`information_schema`/`default` are
excluded there too). Since the list isn't known until after connecting,
`dbdr` prints what it resolved to before dumping anything. `all` can't
be combined with other database names (`-db=all,analytics` is rejected).

## Choosing tables: `--include-table` and `--exclude-table`

`--database` chooses databases; these two choose tables inside them, on
a dump and on a `restore`.

```sh
# a dump without a scratch table
dbdr -db=shop -un=dumper --only=data -fmt=native --exclude-table=scratch -o=shop.zip
# one table out of a 40-table archive
dbdr restore -un=loader -d=shop.zip --include-table=orders
```

- **Patterns.** A value is a shell pattern: `*` any run of characters,
  `?` one character, `[abc]` one of a set. Give a flag several times, or
  separate patterns with commas. On Postgres a pattern is matched against
  `schema.table` and against `table`, so `orders` means that table in
  any schema and `audit.*` every table of one schema. Views and
  materialized views are chosen by name like tables; a sequence a column
  owns goes with its table.
- **Which wins.** A table is kept if it matches an include pattern (or
  none was given) and matches no exclude pattern.
- **What is left out is said.** Every run prints `left out by
  --include-table/--exclude-table (N): ...` with each name.
- **A pattern that matches nothing is an error.** An `--include-table`
  pattern that no table of the database (on a dump) or of the archive
  (on a restore) matches stops the run before anything is written or
  loaded. When several databases are dumped at once, each pattern must
  match in every one of them.
- **Dependencies.** A dump that writes the schema is refused if
  something it keeps depends on something it leaves out: a materialized
  view whose source or target table is left out, a view over a missing
  table, a Postgres foreign key to one, a partition without its parent.
  The message names both; leave out the dependent object too, or keep
  what it needs. A data-only dump has no such rule.
- **On restore.** The flags apply to `--data` (a native `.zip` or a
  portable `.dbdata`) and to a portable `.dbschema`. A same-engine
  `schema.sql` is applied whole, and combining it with these flags is
  refused. While one table of a ClickHouse archive is loaded, a
  materialized view whose target's rows are also in the archive stays
  detached, so loading `orders` alone changes `orders` only, and the
  view's target can be loaded from the archive afterwards without being
  doubled. The same goes for a view that reads `orders` and writes to
  another database.
- **Large objects.** PostgreSQL does not record which table one belongs to.
  With `--include-table` they are therefore left out, on a dump and on a
  restore, and the run says so; `--large-objects=all` takes them all. With
  `--exclude-table` alone they are kept. `pg_dump` does the same.

## The manifest and `dbdr verify`

Every dump writes a manifest beside its output, named after `--output`:
`-o=shop.zip` gets `shop.zip.manifest.json` (a compressed SQL dump
`-o=shop.sql --compress=gzip` writes `shop.sql.gz` and
`shop.sql.manifest.json`). It is one manifest per run: a run of several
databases lists the files and tables of all of them. It is written
last, when every file is complete, and it is readable by its owner
only. A dump that fails writes none. Keep it beside the files: a restore
of a portable dump reads it to notice a file that is missing.

```json
{
  "manifest_version": 1,
  "dbdr_version": "v0.14.1",
  "engine": "postgres",
  "server_version": "17.10",
  "format": "native",
  "format_version": 1,
  "only": "data",
  "started": "2026-12-25T10:00:00Z",
  "finished": "2026-12-25T10:00:42Z",
  "databases": [
    {
      "name": "shop",
      "tables": [
        {"name": "public.orders", "rows": 50000, "rows_exact": true,
         "bytes": 4150023, "duration_ms": 311,
         "checksum": "pg-hashtextextended-sum:-88213..."}
      ],
      "left_out": ["public.scratch (table filter)"]
    }
  ],
  "files": [
    {"path": "shop.zip", "bytes": 1203311, "sha256": "9f2c..."},
    {"path": "shop_schema.sql", "bytes": 2210, "sha256": "41aa..."}
  ]
}
```

- **`rows`** is the number of rows of the table in the dump.
  `rows_exact` is `true` when dbdr counted them as it wrote them (SQL and
  portable formats) or the server reported them for the very statements
  that produced the data (Postgres native). It is `false` for the
  ClickHouse native format, which dbdr copies without decoding: there
  the count is taken just before the table is read, and on a table that
  is being written to the dump can hold a few rows more or fewer.
- **`bytes`** is the size of the table's data as dbdr wrote it, before
  the output file's compression. **`files`** paths are relative to the
  manifest, so a dump can be moved as a whole.
- **`left_out`** names what the source has and the dump does not: tables
  left out by `--include-table`/`--exclude-table`, on Postgres the kinds of
  object a schema dump does not write (see Known limitations), and on
  ClickHouse what is
  [detached, or in a table that cannot be read](#what-a-clickhouse-dump-leaves-out).
- **`large_objects`**, on a Postgres database that has any, is their `count` and
  `bytes`, and with `--manifest-checksums` a `checksum` of every number, size and
  content, which dbdr computes while it reads them. A manifest that has this has
  `manifest_version` 2, so that a dbdr before v0.25.1 refuses it and does not
  call the dump verified without looking at them.
- **`extension_rows`** is on a Postgres table that an extension makes: the
  condition by which the extension says which rows are yours, empty for all
  of them. `rows` and `checksum` are of those rows.
- **`--manifest-checksums`** adds a checksum of each table's content,
  computed by the server: one more read of each table. On Postgres it is
  computed inside the dump's snapshot, so it is of exactly the rows in
  the dump, and a row count that differs from the dump's is an error. On
  ClickHouse it is of the moment it is computed. A checksum does not
  depend on the order of the rows. It means something only on the engine
  that computed it. In an encrypted dump the checksums are encrypted too
  (`sealed_checksums`), and `verify` needs `--decrypt-key` to compare
  them.

### `dbdr verify`

```sh
# The files: needs no server and no password
dbdr verify shop.zip.manifest.json

# The files, and a database restored from them
dbdr verify shop.zip.manifest.json -e=postgres -hn=replica -un=checker
```

Without a server, `verify` checks that every file in the manifest is
there, is as long as recorded (a shorter one is reported as
`truncated`), and has the recorded SHA-256.

With `--username` it also connects to a server the dump was restored
into and checks that every table of the manifest is there with the
recorded number of rows and, where the manifest has one and the server
is of the same engine, the recorded checksum. `--database` names the
database if it was restored under another name. A count the manifest
marks as not exact is reported as a note when it differs, and as a
failure with `--strict`.

Of Postgres large objects the number and the total size are compared, and with
a recorded checksum every number and all content, for which `verify` reads them
all. If the login may not read every one of them, the line is a `FAIL` that says
`not compared`. Owners, privileges and comments are not compared, neither of
tables nor of large objects.

`verify` prints one line per file set and per table (`ok`, `FAIL` or
`note`) and exits 0 only if nothing differs; a difference exits 7.

What `verify` does not show: that a native archive's rows are the
source's rows, without a restore. For that, dump with
`--manifest-checksums`, restore, and verify against the restored
database.

A ClickHouse table whose engine merges rows away (`ReplacingMergeTree`,
`SummingMergeTree` and the like) can hold fewer rows after a restore
than the dump recorded, with nothing lost. Compare such tables with
`FINAL` queries of your own.

### `--require-table`

ClickHouse shows a login only the tables it has a grant on. A login
with too few grants therefore sees a smaller database, and dbdr dumps
that smaller database and exits 0. The manifest says what is in the
dump; `--require-table` makes the dump fail instead:

```sh
dbdr -db=shop -un=dumper --require-table=orders,customers,'events_*' ...
```

Each name or pattern must find at least one table, or the dump stops
before it writes anything (exit status 4). On Postgres, where every
table is visible and an unreadable one already fails the dump, it guards
against a table that is not there at all.

## Dry run: `--dry-run`

`--dry-run`, on a dump or a `restore`, connects, changes nothing, writes
no file and no row, and reports whether the run could go ahead. Each
check is one line on standard output, `ok`, `FAIL` or `note`; if any
fails, the exit status is 4.

```
$ dbdr -e=postgres -db=shop -un=dumper --only=data -fmt=native -o=/backups/shop.zip --dry-run
ok   login: connected to postgres at localhost:5432 as "dumper"
ok   version [shop]: PostgreSQL 17.10
FAIL grants [shop]: the login lacks SELECT (or USAGE on the schema) on 1 object(s) of database "shop": public.payments
ok   disk: about 43.5 MiB of table data to write to /backups, plus a spool file of up to 28.9 MiB beside it while it runs; 75.7 GiB free
dbdr: dry run: 1 check(s) failed; no file was written
```

| Check | Dump | Restore |
|---|---|---|
| `login` | the server accepts the login | the same |
| `version` | the server's version, and whether dbdr is tested on it; PostgreSQL older than 10 fails | the destination's version against the source's, read from the manifest beside the dump: a destination older than the source fails (PostgreSQL by major, ClickHouse by year and month). Portable dumps pass on any pair. With no manifest the pair is not checked, and the line says so |
| `grants` | Postgres: `SELECT` on every selected table, `USAGE` on its schema, and no row-level security policy that would filter the login's rows. Sequences it may not read are a note of their own. ClickHouse: `SELECT` on every table the login can see | Postgres: may create the database if it is not there, `CREATE` on it if a schema is applied, `INSERT` on the tables to load, and ownership of those that have triggers to switch off. ClickHouse: `CREATE DATABASE`, `CREATE TABLE` and `INSERT` on the database, as the run needs |
| `tables` | fails when `--require-table`, `--include-table` or `--exclude-table` would refuse the dump | |
| `disk` | the selected tables' size on the server against the free space where the output would go, plus the largest spool file of a native dump | ClickHouse: the uncompressed size to load against the server's free disk. PostgreSQL does not tell a client its free disk, so the line is a note |
| `large objects` | Postgres: the login may read every one, and how many there are; or that they are not in the dump | Postgres: no number of one in the dump is taken in the database |
| `roles` | | Postgres: the server has every role the schema file and the large objects name, and the login may make its owner roles an owner |
| `empty` | | every table to be loaded is empty, native or portable, and nothing else is writing to one; with `--append`, tables that hold rows are a note |
| `encrypt`, `decrypt` | the public keys load; their ids | every encrypted file opens with the key and is authentic from start to end (if not, the run ends with exit status 6 before it connects) |

Limits of the checks, so that a pass is read for what it is:

- The disk estimate is the data's size on the server. A SQL-format dump
  is usually larger than that; a compressed one smaller by an amount
  dbdr cannot know beforehand, so with `--compress` falling short is a
  note, not a failure, unless even the spool file would not fit.
- ClickHouse grants are read with `CHECK GRANT`. A server that does not
  have that statement gets a note instead of a check.
- A table the ClickHouse login has no grant on at all is not visible to
  it and so cannot be reported as missing; name the tables that must be
  there with `--require-table`.
- A same-engine `schema.sql` is SQL text that dbdr applies whole, so a
  dry run does not predict whether each of its statements will succeed.

## Result JSON and exit status

`--result-json=<file>` (or `-` for standard output) writes one JSON
document when the run ends, whether it succeeded or failed, including a
command line that could not be parsed. It works on a dump, `restore`,
`verify` and `list-databases`.

```json
{
  "result_version": 1,
  "command": "dump",
  "outcome": "error",
  "exit_code": 5,
  "error": {"class": "connection_lost", "message": "public.orders: ..."},
  "dbdr_version": "v0.14.1",
  "engine": "postgres",
  "server_version": "17.10",
  "format": "native",
  "started": "2026-12-25T10:00:00Z",
  "finished": "2026-12-25T10:00:07Z",
  "duration_ms": 7012,
  "databases": [
    {"name": "shop", "left_out": [],
     "tables": [{"name": "public.customers", "rows": 1200, "rows_exact": true, "bytes": 88211, "duration_ms": 40}]}
  ],
  "files": []
}
```

`outcome` is `ok` or `error`; `error` is present only on an error.
`databases` lists every table the run handled, with its rows, bytes and
duration, and what was left out; `files` and `manifest` are filled in by
a dump that succeeded. A run that fails part-way lists the tables it
got to. A native `restore` has no `rows`: it hands the server a stream
it does not decode; check it with `dbdr verify`. A `--dry-run` adds
`"dry_run": true` and its `checks`. With `-`, the JSON is the only thing
on standard output; what a command would print there goes to standard
error.

| Exit | Class | Meaning |
|---|---|---|
| 0 | `ok` | success |
| 1 | `error` | an error of no more specific class |
| 2 | `usage` | the command line cannot be run: unknown or contradictory flags, an unreadable password or key file, an encrypted file without `--decrypt-key` |
| 3 | `connect` | the server could not be reached, or refused the login. Nothing was read or written |
| 4 | `refused` | dbdr declined before changing anything: the destination already holds rows, a `--require-table` table is not visible, `--strict-schema` found objects it does not write, a table pattern matches nothing, a `--dry-run` check failed, a view cannot be [kept from writing during the load](#views-during-a-restore) |
| 5 | `connection_lost` | an open connection broke during the run, beyond what the retries could repair |
| 6 | `archive` | a dump file cannot be read: truncated, corrupt, not a dbdr file, of a newer format version, or encrypted to another key; or a file of a portable dump is missing |
| 7 | `verify_failed` | `dbdr verify` found a difference |

A class keeps its number across releases; a new class gets a new
number. Before v0.14.1 every error exited 1: a wrapper that tests for
`!= 0` is unaffected, one that tests for `== 1` needs changing.

## `dbdr list-databases`

A separate subcommand, not a flag on the main dump command -- run
`dbdr list-databases` with no arguments for its own full flag reference
(it takes the same connection flags: `--hostname`/`--port-number`/
`--engine`/`--username`). Connects and prints every
database on the server (one per line to stdout), then exits without
dumping anything. Useful for discovering what's available before
deciding what to pass to `-db`.

```sh
dbdr list-databases -un=default -hn=10.0.0.5
```

ClickHouse-managed databases that are never a meaningful dump target are
always omitted: `system`, `information_schema`/`INFORMATION_SCHEMA`, and
`default` (ClickHouse's own scratch database, created on every install).
There's no flag to include them -- if you keep real tables in `default`,
pass `-db=default` directly to the main dump command; it works fine as a
dump target even though it doesn't show up in the `list-databases` output.

For Postgres, only `template0`/`template1` are excluded -- `postgres`
itself is a real, connectable database on most servers, so (unlike
ClickHouse's `default`) it's left in the listing rather than filtered out.

`-db=all` uses this same per-backend filtering.

## `--add-drop-statement`

Off by default. With it off, every `CREATE` statement in the dump has no
`DROP` before it -- if the destination already has an object with that
name, the `CREATE` fails loudly (`Table already exists`) and the replay
stops right there, instead of silently dropping and replacing whatever
was already in that table. That's the safer default for a tool whose
whole job is generating a file full of schema-mutating statements: it
means running the dump against the wrong (e.g. production) database by
mistake fails fast instead of quietly wiping it out.

Turn it on (`--add-drop-statement`) when you actually want drop-and-replace semantics --
recreating a database from scratch, refreshing a staging environment from
a snapshot, etc. Every object gets `DROP ... IF EXISTS` right before its
`CREATE`, with one exception: Views and MaterializedViews are dropped
once, up front, by a preamble at the top of the file
(not repeated again right before each one's own `CREATE` -- earlier
builds did this and printed the same `DROP TABLE IF EXISTS` for a view
twice).

## How dependency ordering works (ClickHouse)

ClickHouse's `system.tables.dependencies_table` column only tracks one
relationship (a materialized view's read dependency on its source table),
and even then only in the reverse direction of what's needed for ordering.
It does **not** track a materialized view's `TO`-target or a plain view's
source tables at all. `dbdr` builds a complete dependency graph by
combining that column (reversed) with best-effort parsing of each object's
DDL (`FROM`/`JOIN` clauses, `TO` targets, `Distributed` engine arguments,
and `Dictionary` `SOURCE(CLICKHOUSE(...))` clauses), then topologically
sorts the result. Any dependency cycle falls back to alphabetical order for
the affected objects, with a warning comment in the output file.

A materialized view's target is read from its `CREATE` statement clause by
clause, by one function for dump and restore. Only a `TO` in its own place
counts, not one in a name, a comment or `TTL ... TO DISK`; a view with
`ENGINE` instead keeps its rows in a table of its own. If that cannot be
told, dbdr does not guess: the dump stops before it writes anything (exit 4)
and names the view. Either the login may not see the statement (it needs
`SHOW COLUMNS` on the view), or the statement has a clause that this dbdr
does not know; the message then shows it up to there, and a newer dbdr may
read it. `--exclude-table=<view>` dumps the rest.

## How dependency ordering works (Postgres)

Postgres's own catalog views make this considerably less work than
ClickHouse's DDL-text-parsing fallbacks: view/materialized-view
dependencies come straight from `pg_depend`/`pg_rewrite` (which relation a
view's query reads from), and table-to-table foreign key dependencies
come straight from `pg_constraint` (`confrelid`, the referenced table) --
no regex-parsing of `CREATE` statements needed for either. Both are
combined into the same dependency graph and topologically sorted, same
algorithm as ClickHouse (Kahn's, alphabetical tie-breaking, cycles
reported and pushed to the end).

The schema file is in sections, each opened by a comment line
`-- dbdr:section <name>`, and `dbdr restore` runs them around the load
(issue #24):

| Section | Holds | Applied |
|---|---|---|
| `pre-data` | schemas, extensions, types, sequences, functions, tables, views, partition attachment | before the rows |
| `post-data` | indexes, foreign keys, triggers, row-level security | after the rows |
| `owners` | `ALTER ... OWNER TO` | after `post-data`; left out by `--no-owner` |
| `grants` | `REVOKE` and `GRANT` | last; left out by `--no-privileges` |

So rows are loaded into tables with no foreign key to check and no
trigger to fire: tables whose foreign keys form a cycle restore, and
indexes are built once. Primary keys and unique constraints are part of
`CREATE TABLE`, as are the indexes of partitioned tables and their
partitions. Types, functions, tables and views are ordered among
themselves by what PostgreSQL's catalog says each needs. With
`--add-drop-statement` the file can be applied over itself.

If the load fails, `post-data` and what follows have not been applied;
the error says so and gives the command that applies them later:
`dbdr restore --schema=... --section=post-data`. `--section=pre-data`
applies the first part alone. A file from a dbdr older than v0.15.1 has
no sections and is applied whole before the rows, as it was.

**Roles are not dumped.** They belong to the server, not to a database.
The file lists the roles it names, and restore checks them before it
changes anything: a role the destination lacks, or an owner the login
is not a member of, is refused (exit 4). Create the roles first, or
restore with `--no-owner` and `--no-privileges`. From PostgreSQL 16 on a
membership can lack the `SET` option; a login that created the role does not
have it by that alone. To give an object to another owner takes it, and the
server says so. To create [large objects](#large-objects-postgres) takes it
too, and that is refused before anything is changed, with the command:
`GRANT "owner_role" TO "login" WITH SET TRUE`. A grant is made by the
role that restores; who made it at the source is not carried.

One ordering wrinkle Postgres has that ClickHouse doesn't: a `SERIAL`
column's sequence must exist *before* the table (so its `DEFAULT
nextval(...)` resolves), but `ALTER SEQUENCE ... OWNED BY` -- which links
the sequence back to its column -- needs the table to already exist. That's
a circular requirement within a single object's own DDL, not solvable by
reordering entities. So it's split: `CREATE SEQUENCE` is emitted in
dependency order like everything else (the owning table depends on it,
same as a normal FK edge), and every `ALTER SEQUENCE ... OWNED BY` is
deferred to its own pass at the very end, after every table exists --
the same convention `pg_dump` itself uses.

Because Postgres namespaces objects as `database.schema.table` (versus
ClickHouse's flat `database.table`), every schema referenced by a dumped
object also gets a `CREATE SCHEMA IF NOT EXISTS` up front -- `public` is
skipped since every database already has it, but a custom schema (like
`shop` or `analytics`) needs to exist before anything qualified with it
can be created. This only surfaced as a gap once tested against a real
multi-schema database; every earlier test happened to use `public`, which
always exists, so a missing `CREATE SCHEMA` was invisible until then.

`CREATE DATABASE` has no `IF NOT EXISTS` in Postgres at all, and (unlike
ClickHouse) it has to run from a *different* database than the one being
created -- you can't be connected to a database and create it at the same
time. The dump still emits a plain `CREATE DATABASE "name";` up front (no
`IF NOT EXISTS`, matching `pg_dump`'s own convention, since there's no
alternative syntax), but `dbdr restore` makes this idempotent on its own:
it recognizes its own `CREATE DATABASE` statements, creates the database
via a connection to the `postgres` maintenance database, and treats
"already exists" (SQLSTATE `42P04`) as success -- so replaying the same
dump twice behaves the same as it does for ClickHouse/MySQL, even though
the raw SQL text can't express `IF NOT EXISTS` directly. Every other
statement then routes to a connection scoped to that just-created
database -- Postgres has no cross-database queries or `USE`, so `dbdr`
holds one live connection per database touched during a run rather than
switching a single connection's target the way ClickHouse does; this is
entirely internal and invisible from the CLI.

## Materialized view data: `--rebuild-mv-data`

This section is **ClickHouse-specific** -- see
[Materialized views and sequences (Postgres)](#materialized-views-and-sequences-postgres)
below for how Postgres is handled instead, since it has no equivalent of a
live materialized-view trigger at all.

A materialized view's "data" is really just the table it writes into --
either an explicit `TO <table>` target, or (if no `TO` clause) an internal
table ClickHouse manages for it. That data can come back two ways on
restore, and they are **not both safe at once**:

1. **From the dump**: the target table's own rows are written out like
   any other table's. This is an exact copy of what the table held.
2. **From the view's trigger**: the view exists first, the source table's
   rows are inserted, and ClickHouse writes the transformed rows into the
   target as they arrive.

If both happen for the same rows, the target holds them twice. If only
the second happens, the target holds only what can be recomputed from the
source *as it is now* -- and a rollup usually outlives its source: the
source keeps a day or a week, the rollup keeps years. That history exists
nowhere else, and a dump that leaves it out has lost it.

**Default: the data is in the dump.** Every materialized view's target is
dumped like any other table, so a backup is complete.

- `--format=sql`: the file is written entity by entity -- each `CREATE`
  followed at once by its own rows, source tables before the views that
  read from them -- so a top-to-bottom replay loads every table before
  the view on it exists, and nothing fires. A file made with
  `--only=data` has no `CREATE`s to order this way: replay it into a
  database whose views already exist only after detaching them
  (`DETACH TABLE <view>`), or use `--rebuild-mv-data`. A view with
  `REFRESH` is written with `EMPTY`, so it does not run when it is created
  and its first refresh is the next one of its schedule. A file with the
  schema alone keeps the statement as the server gave it.
- `--format=native`: `dbdr restore` detaches each materialized view whose
  target has data in the archive, loads the archive, and attaches the
  views again (also if the load fails). It prints a line for each. The
  detach is not `PERMANENTLY`, so a server restart also brings them back.
  Restoring into a database that is taking writes at the same time is not
  supported: rows written to a source table while its view is detached do
  not reach the target. A view without `TO` keeps its rows in a hidden
  table of its own (`.inner_id.<uuid>`), and restore loads them straight
  into that, so the login needs its grants on the whole database.
- `--format=portable`, restored into ClickHouse: the same, for the views that
  are at the destination. The dump itself has no views.

### Views during a restore

Every view that a loaded row would reach is off until the load ends: the
rows a view wrote are in the dump, and would be there twice. For each view
restore prints that it is off, why, and that it is on again.

- **Through other tables.** A view can write to a table that keeps no rows:
  `Distributed`, `Buffer` or `Alias` pass them on, and other views read from
  a `Null` table. Restore follows the rows to the table that keeps them.
- **To the outside.** A view whose rows end in `Kafka`, `URL`, `MySQL`, `S3`
  and the like, or on another server, is off too. They went there when they
  were first written, and cannot be taken back. If you relied on a restore
  to fill such a target, insert the rows by hand.
- **Views with `REFRESH`** are stopped (`SYSTEM STOP VIEW`), not detached,
  and started afterwards. They do not run at once, but at their next
  scheduled time. One that was stopped before the restore stays stopped.
  The login needs `GRANT SYSTEM VIEWS ON <database>.*` and
  `GRANT SELECT ON system.view_refreshes`; without them restore refuses
  before it loads anything (exit 4). ClickHouse forgets that a view was
  stopped when the server restarts. If one is found running at the end,
  restore names it and exits 1: compare its rows with the source.
- **A database with the engine `Replicated`** does not let a view be detached
  for a time. If one has to be, restore refuses (exit 4): drop the view, load
  with `--data` alone, create it again. A view with `REFRESH` is no problem
  there; it is stopped on all replicas.
- **After a restore that was killed**, views are still off. With `--resume`,
  run it again. Without it, the next restore or dump names each one, with the
  statement that puts it back (`ATTACH TABLE ...`, `SYSTEM START VIEW ...`).
  The restore does not do it by itself, since it cannot know who took it off.

With `--database=<new name>`, a view at the destination may still write to
the old database. It is off during the load, but on again afterwards, and
restore says that new rows go to the old database. If the archive was made
with `--rebuild-mv-data`, that view would have to fill the new table and
cannot: restore refuses (exit 4) and shows the `TO` to create it with.

### What a ClickHouse dump leaves out

A line on the terminal and an item in the manifest's `left_out` name:

- each table and view that is **detached**, which the server lists apart from
  the others, and each hidden table of a view that is not there, with its
  number of rows. The login needs `SELECT` on `system.detached_tables`; the
  server then lists only what the login has `SHOW TABLES` on. Without the
  grant, `left_out` says that this was not checked;
- rows waiting in a **`Buffer`** table (`OPTIMIZE TABLE <buffer>` writes them
  on);
- the rows of a **`Set`** or **`TimeSeries`** table on a server that cannot
  read them, and of a **window view** with a table of its own;
- an **`Alias`** of a table in a database that is not dumped. An `Alias` has
  no rows of its own; they are in the dump of the table it names.

These do not change the exit status.

### Views that write to another database

If a view writes to another database (`g.mv TO fo.tgt`), the rows
belong to `fo` and are in a dump of `fo`, not in one of `g`. A dump of `g`
alone says so, on the terminal and in the manifest's `left_out`:
`g.mv: writes to fo.tgt; its rows are not in this dump, dump database fo as well`.

- A restore of `g` detaches the view while it loads, so `fo.tgt` keeps what
  it holds, and `g` and `fo` can be restored in either order, one after the
  other. **Do not run the two at the same time:** the first to end attaches
  the view while the other still loads, and rows are then in `fo.tgt` twice.
- This goes for every view on the server that a loaded row would reach and
  that writes to a database the archive does not hold, so the login needs
  `SHOW`, `DROP VIEW` and `CREATE TABLE` on those too (ClickHouse asks for
  `CREATE TABLE` to attach a view). Without them restore stops before it
  loads anything (exit 4). It prints a line for each view.
- That is so with `--rebuild-mv-data` too: the flag is about targets in the
  dumped database. (Before v0.24.1 the view fired and added to `fo.tgt`.)
- An archive made before v0.23.1 can hold the target's rows under the view's
  name. Restore refuses it (exit 4) before it changes anything. Leave the
  view out with `--exclude-table=<view>` and restore the rows from a dump of
  the other database; if there is none, the message says how to load them
  from the archive by hand. If the target is in the same database and its
  rows are in the archive as well, they are loaded once and restore says so.

Dumps made before v0.23.1 may lack the rows of a view without `TO`, if
the word "to" is somewhere in its statement. Restore prints a line for each
view that has no entry in the archive:
`g.mv: its rows are not in the dump; it holds what its source gives`.

### `--rebuild-mv-data`

With the flag, no materialized view's own data is dumped, and
neither is the data of any table that is an explicit `TO`-target of one.
dbdr prints a line for each table left out
(`shop.hourly: data not dumped (... filled on restore by materialized view mv_hourly)`).
The SQL file is written with every `CREATE` first and every `INSERT`
after, so the views exist before any source row loads and rebuild their
targets. A view with `REFRESH` does not run when rows are inserted, so its
rows and its target's are dumped with the flag too, and a line says so. An
archive made with the flag before v0.23.1 does not say that it was: restore
then keeps the views off, and prints which targets stay empty. A view that
would not rebuild its target, since that one is dumped or is outside the
database, is created after the rows.

Use the flag when the targets hold nothing the sources don't, and you
want them recomputed rather than copied. Do not use it when:
- a target holds rows its source no longer has (the usual case for a
  rollup over a table with a TTL): they are not in the dump, and
- the view's query joins other tables or uses `now()`, `rand()` and the
  like: the rebuilt rows will differ from the stored ones.

`--dump-mv-data`, the old name for what is now the default, is still
accepted. `--dump-mv-data=false` means `--rebuild-mv-data`.

With `--add-drop-statement`, every View and MaterializedView in the
database is dropped in a preamble at the top of the file, before any table
is touched, so a view left over from an earlier load can't fire while the
tables under it are reloaded. Without `--add-drop-statement` nothing is
dropped, and a `CREATE` of an object that already exists fails.

## Materialized views and sequences (Postgres)

**Partitioned tables.** A partitioned table's rows are dumped once, under
its partitions; the parent itself holds none. The schema creates the
parent with its `PARTITION BY` clause, creates each partition as a
complete table, and then attaches each one
(`ALTER TABLE <parent> ATTACH PARTITION <child> <bound>`), so the restored
database is partitioned as the source was, at every level. Old-style
inheritance (`INHERITS`) is restored with `ALTER TABLE <child> INHERIT
<parent>`, and a parent's own rows are dumped without its children's.
`--format=portable` has no notion of partitioning: a partitioned table
travels as one table holding every row, and its partitions are not
separate tables in the portable dump. An archive made by v0.10 or
earlier holds a partitioned table's rows twice (under the parent and
under the partitions); dump again with this version rather than restore
such an archive.

**Generated columns.** A column defined `GENERATED ALWAYS AS (...)
STORED` (or `VIRTUAL`, PostgreSQL 18) is created as generated. Its
values are not in a native archive: the destination computes them, and
`dbdr restore` loads the other columns by name. A native archive made by
v0.11 or earlier holds the generated value as one more field and is
refused by the load (`row field count ...`); dump again with this
version. `--format=portable` has no generated columns: the column
travels as an ordinary one with its values, and the dump says so
(`<schema>.<table>.<column>: generated column, carried as plain
values`).

**Materialized views.** Postgres has no equivalent of a live
materialized-view trigger -- a Postgres materialized view is a static
snapshot that only changes when something explicitly runs `REFRESH
MATERIALIZED VIEW`. Worse for a naive dump/restore: Postgres flatly
rejects loading data into one via `COPY` at all (`cannot copy to
materialized view "..."`, verified against a real server), even though it
physically stores rows just like a table. So there is no `--rebuild-mv-data`
equivalent and no interleaved-vs-two-phase choice to make here -- instead:

- A materialized view is dumped as `CREATE MATERIALIZED VIEW ... AS
  <query> WITH NO DATA` (valid, empty-shell Postgres syntax) and is
  **excluded from `--format=native`'s data entirely** -- there's nothing
  to `COPY` out of a `WITH NO DATA` view, and even a populated one
  couldn't be loaded back in via `COPY` regardless.
- After `dbdr restore` finishes loading `--data`, a new step --
  `Dumper.Finalize` -- runs `REFRESH MATERIALIZED VIEW` for every
  materialized view Postgres's own catalog (`pg_matviews.ispopulated =
  false`) still shows as unpopulated. No dumped-object bookkeeping is
  needed for this; Postgres already tracks which ones need it.
- This *recomputes* the view against whatever base-table data was just
  restored, rather than replaying a snapshot from dump time -- which is
  strictly more correct, not a compromise: a materialized view is exactly
  as stale as its last refresh anyway, so recomputing it fresh against the
  data that's actually there now can only be more accurate than blindly
  reloading old cached output.

One ordering detail this depends on: `Finalize` only runs when a given
`dbdr restore` invocation actually loaded `--data`. A schema-only
restore leaves every materialized view `WITH NO DATA` and does *not* try
to refresh it (there's no base-table data yet to refresh it *against*) --
otherwise a later, separate `--only=data` restore invocation would find
the view already marked populated (even though it was refreshed empty)
and skip it, leaving it permanently stale. This was caught by testing the
common two-step "load structure, then data separately" workflow end to
end, not just a single combined `--schema --data` invocation.

**Sequences.** A `SERIAL` column's separately-owned sequence, and a
`GENERATED ... AS IDENTITY` column's implicitly-created one, are both
handled, but differently, because Postgres treats them differently:

- A `SERIAL` column's sequence is dumped as its own entity (`CREATE
  SEQUENCE`), restored to where it stood via `setval()`, and
  linked back to its column via a deferred `ALTER SEQUENCE ... OWNED BY`
  (see [How dependency ordering works (Postgres)](#how-dependency-ordering-works-postgres)
  for why that's deferred).
- A `GENERATED ... AS IDENTITY` column's sequence is created implicitly by
  its `CREATE TABLE` statement -- there's no separate `CREATE SEQUENCE` to
  emit for it. But `COPY` (unlike a normal `INSERT`) never touches an
  identity sequence's counter, so without help, a table restored via
  `--format=native` would keep every identity sequence sitting at its
  fresh initial value even after real rows were loaded -- and the next
  ordinary `INSERT` after that would immediately collide with an id
  that's already present (`duplicate key value violates unique
  constraint`, reproduced live against a real table before this was
  fixed). Each identity column's current sequence value is captured at
  dump time and restored via the same `setval()` mechanism, emitted right
  after the schema loads (this only needs the sequence to exist, which
  the `CREATE TABLE` already took care of -- unlike `OWNED BY`, it
  doesn't need to wait for data).

The next number is the one the source would have given, also for a sequence
that was set with `ALTER SEQUENCE ... RESTART` and not used since. (Up to
v0.24.0 such a sequence started from 1 again, and so did one the login may not
read. After restoring an older dump, compare each sequence with the highest
value in its column.) A sequence is not part of the dump's snapshot: numbers
taken while the dump runs are counted, so it can be ahead of the rows, never
behind.

## Splitting structure and data: `--only`

`--only=schema` writes every `CREATE` (and `DROP`, if
`--add-drop-statement` is set) with no `INSERT` statements at all.
`--only=data` is the mirror image: every `INSERT`/native-format data, no
`CREATE`/`DROP`, on the assumption that the schema (including any
materialized views) already exists at the destination. Leaving `--only`
unset dumps both. This flag itself is shared across backends; the
paragraphs below describing *why* materialized views come out right are
ClickHouse-specific -- the Postgres mechanism (`Finalize` refreshing views
after data loads) is covered in
[Materialized views and sequences (Postgres)](#materialized-views-and-sequences-postgres).

`--only=data` uses the same rules as every other mode for which
entities' data gets written (see `--rebuild-mv-data` above). By default
that includes the targets of materialized views, so a `--only=data` SQL
file must not be replayed into a database whose views are attached: they
would add to the targets a second time. `dbdr restore` with a native
archive handles this itself; for an SQL file, detach the views first or
dump with `--rebuild-mv-data`, which pairs with a schema loaded first --
the views then fill their targets as the source rows arrive.

## When to use `--format=sql`

`--format=sql` is the default and the only format a person can read and
edit. It is meant for small dumps, and for dumps that will be edited by
hand:

- **Size.** As a rule of thumb, use it up to about a million rows in a
  database. Every value is formatted as text on the way out and parsed
  again on the way in, so it is the slowest format in both directions.
  Above that size use `--format=native` (same engine) or
  `--format=portable` (either engine).
- **`dbdr restore` does not load SQL data.** `--data` accepts a native
  `.zip` or a portable `.dbdata`. A SQL data dump is replayed with
  `clickhouse client --multiquery < dump.sql`. `dbdr restore --schema`
  does apply a SQL schema file.
- **Batch the rows.** Without `--split-insert-size` every row is its own
  `INSERT`, and on ClickHouse each `INSERT` becomes a separate part on
  disk; single-row statements replay more than a thousand times slower
  than batches of 10,000. A dump that writes 100,000 rows or more of one
  table as single-row statements prints a warning naming that table. The
  default stays one row per statement, because such a file can be cut
  and edited line by line.
- **Postgres** has no SQL data path: use `native` or `portable`.

## Fastest dumps: `--format=native` and `dbdr restore`

`--format=native` (with `--only=data`) writes each table's data in the target
database's own binary wire format instead of portable `INSERT`
statements -- ClickHouse's `Native` format, or Postgres's binary `COPY`
format, depending on `--engine`. Measured speedups on ClickHouse:
**~3x faster / ~4x smaller** in local testing on a 2M-row table, and
**~10x faster on a real production dump** (a database that took the SQL
path 26 minutes finished in 2m41s over `--format=native`; `done in
2m41.573s (10 table(s) total)`). The gap widens with table size, because
the SQL path's per-row cost is roughly constant per row while the native
path's per-row cost is close to zero -- see the design sections below for
why. That speed has real costs, though: the output isn't SQL, isn't
portable to a different database engine, and isn't human-readable. Use
`--format=sql` (the default, ClickHouse-only for now) when portability or
readability matters more than raw speed; use `native` for same-engine
migrations where it doesn't.

**Restore/import performance has not yet been measured against a
production-scale dump** -- the numbers above are dump-side only. Import
speed will depend on how fast the destination server's own binary-format
parsing is, which is a different bottleneck than the dump side's
client-side work.

The output is always a single `.zip` archive per database -- one
`<database>/<table>.native` entry per table (for Postgres, the entry name
includes the schema too: `<database>/<schema>.<table>.native`) -- never a
loose directory of per-table files, so it's one thing to `scp`/`rsync`/
move around regardless of how many tables a database has. `--compress=zip`
DEFLATE-compresses the entries inside; `--compress=none` (the default)
stores them raw, but it's still one `.zip` file either way.
`--compress=gzip` isn't supported here (gzip has no notion of "many named
entries in one stream" the way zip does) and is rejected with an error
explaining the alternative.

Because native-format files carry no schema, `--format=native` requires
`--only=data` and is meant to be paired with a separate `--only=schema`
dump, exactly like the `--only` pairing above -- for
ClickHouse, the same live-trigger repopulation story for materialized
views applies here too; for Postgres, materialized views are excluded
from `--format=native`'s output entirely and repopulated a different way
(see [Materialized views and sequences (Postgres)](#materialized-views-and-sequences-postgres)).

### Design: how the dump side actually works

**No decoding, by design.** Every other data path in `dbdr` reads rows
through the ClickHouse Go driver, which decodes each row into typed Go
values via reflection and then formats each value back into SQL text.
That per-row work is most of what the SQL path spends its time on.
`--format=native` skips it entirely: `SELECT * FROM db.table FORMAT
Native` asks the server to return its own internal columnar block
format -- close to what's already sitting in memory server-side -- and
`dbdr` just copies those bytes verbatim from the HTTP response body
into the output file (`io.Copy`, no `Scan`, no reflection, no string
building). That's the entire source of the speedup.

**Two connections, two jobs.** Metadata work (introspecting tables,
resolving dependency order, running `count()` and the range-boundary
query below) still goes over the same native TCP protocol connection
used everywhere else in `dbdr`. Row *data* goes over a separate plain
HTTP connection instead, because getting `FORMAT Native` as a raw,
undecoded byte stream isn't something the native-protocol Go driver's
API supports -- it's built entirely around row-by-row `Scan`.

**Chunking without decoding.** A large table is cut into ranges before the
first row is read:

1. Pick the table's *leading* sorting-key column (composite keys just use
   the first column -- quantile functions take one argument, and
   splitting on it is still enough to partition every row into exactly
   one range).
2. `SELECT count()` to decide how many ranges to use
   (`rowCount / --fetch-batch-size`, capped at 256 regardless of table
   size).
3. Compute every range boundary in **one query**:
   `SELECT quantiles(0.02, 0.04, ..., 0.98)(key) FROM table` -- a single
   aggregate pass over the table, not one query per boundary.
4. Turn those boundary values into non-overlapping `WHERE` predicates
   (`key <= b1`, `b1 < key <= b2`, ..., `key > bN`) and fetch each range
   independently.

*(An earlier version sampled each boundary individually via `ORDER BY key
LIMIT 1 OFFSET n`, on the assumption that MergeTree's physical ordering
made that cheap. It doesn't: the primary index accelerates* range
*filtering, not* row-position *seeking, so `OFFSET` still streams and
discards roughly `n` rows every time. On a real ~200M-row table with the
default chunk size that meant ~2,000 boundary queries at climbing
offsets -- quadratic-ish, and it ran for 25 minutes without producing a
single byte of output before the `quantiles()` rewrite fixed it.)*
`quantiles()` doesn't support every column type -- notably not `String` --
so a key whose leading column is a type it rejects falls back to a single
unchunked fetch for that table, logged when it happens.

**Retry safety.** Each range's HTTP response is buffered in memory in
full before a single byte is written to the real output (the zip entry).
Combined with ranges being static (fixed `WHERE` bounds computed up
front, not derived from a previous chunk's result), this makes a retry
trivially safe: a failed attempt re-issues the exact same query, and
since nothing was written to the permanent output yet, there's no way to
end up with corrupt or duplicated bytes. `--fetch-batch-size` and
`--fetch-retries` apply the same way they do for the SQL path. Progress
(boundary computation, then each range) is printed as it happens,
specifically so a stuck or slow run is visible rather than a silent
black box.

### Restoring

A `--format=native` dump isn't a single-file SQL replay -- `Native` files
need `INSERT INTO table FORMAT Native`, not a generic SQL client.
`dbdr restore` handles both halves of the pair:

```sh
dbdr restore -un=default -hn=<host> \
  --schema=schema.sql --data=native_dump.zip
```

`--schema` and `--data` can be passed independently (schema-only or
data-only restore) or together. `--schema` is applied first, over the
native TCP protocol; `--data` must be a `.zip` archive in the layout
`--format=native` writes, and each `<database>/<table>.native` entry
inside it is loaded via an HTTP `INSERT ... FORMAT Native`. Loading is
the mirror image of dumping: `RestoreNative` takes a
`func() (io.ReadCloser, error)` rather than a fixed reader, specifically
so a retry can reopen the zip entry from scratch (`zip.File.Open` is
safely callable more than once) instead of needing a seekable stream, and
`archive/zip` transparently decompresses an entry regardless of whether
it was DEFLATE-compressed or stored raw, so this works the same way for
either `--compress` setting the dump used. Run `dbdr restore` with no
arguments for its full flag reference.

**What restore checks before and during a load of data.**

- **Tables that already hold rows are refused** (exit 4). A load, native or
  portable, adds to a table, so a restore run twice, or against the wrong
  database, would double the data and report success. Before loading
  anything, restore checks every table that it is about to load; if any
  holds rows it stops, names them, and loads nothing. If you repeat a load
  that failed, `TRUNCATE` those tables first. `--append` is for rows that are
  meant to be there, such as a second dump into one table. The login needs
  `SELECT` on the tables for this check, or `--append`. (Up to v0.24.1 a
  portable load was not checked.)
- **Tables that something else is writing to are refused** (exit 4), unless
  you pass `--append`. A restore whose line was cut can still be going on at
  the server, and its rows show up a moment later. On PostgreSQL the message
  has the process ID, and the statement that ends it. A ClickHouse server ends
  an interrupted `INSERT` by itself, after its `receive_timeout` (5 minutes by
  default); `KILL QUERY` does not end it sooner. There, dbdr sees what
  `system.processes` shows the login: usually its own statements, on the
  server it is connected to and not on others of a cluster.
- **`--database` is honoured or refused, never ignored.** With a `.zip`
  and no `--schema`, every table is loaded into the database you name
  instead of the one the dump was taken from -- a copy beside the
  original, once its tables exist there. The archive must hold a single
  database. A same-engine `schema.sql` names its database in its own
  text, so with `--schema` the name must match the file's or be left out;
  a different one is an error before anything is connected to.
- **A retry never doubles rows.** If a table's load ends in a network
  error, the server may have stored none, some or all of its rows. A native
  load is repeated only if the table was empty before it; restore first
  ends the session of the failed attempt (PostgreSQL) or waits for it to stop
  (ClickHouse), empties the table, and says so. If the table held rows before the load
  (`--append`), or a materialized view that is still attached reads from
  it, the load is not repeated and restore exits non-zero, saying the
  table may hold part of the load. An error the server reports (bad data,
  a missing table) is never retried.
  A portable load is not repeated by itself; `--resume` does it.
- **Postgres: sessions have names.** Those of a restore are called
  `dbdr-<random>-<number>.` in `pg_stat_activity`, and dbdr ends the ones that
  an interrupted attempt left there. For a restore, connect to the server
  directly and not through a connection pooler: one that changes the name
  leaves the old session in place, and the restore then stops after a minute
  and says which process to end. The same goes for `--resume` with another
  login.
- **Postgres: triggers do not fire for loaded rows.** The rows already
  went through them once, at the source. When schema and data are
  restored in one run the triggers are created after the rows. When rows
  go into a table that already has enabled triggers, they are switched
  off, the rows loaded and the triggers switched back on in one
  transaction, so a load that fails or is killed never leaves one off.
  Only the table's owner or a superuser may do that; another login is
  refused (exit 4) unless it passes `--fire-triggers`, which loads with
  the triggers firing. Foreign keys already on the table are checked for
  every row either way.
- **Postgres: values go to the column of their name.** The archive
  records each table's column list (`<database>/columns.json`), so a
  destination whose columns are in another order loads correctly. A
  destination that lacks one of the columns is refused; one with an
  extra column gets that column's default, and restore says so. An
  archive from a dbdr older than v0.15.1 has no list and loads by
  position.
- **Postgres: rows in the tables of an extension.** `CREATE EXTENSION` makes
  the tables of an extension, and may put rows into them. The dump holds the
  rows that are yours, as the extension marks them
  (`pg_extension_config_dump`), and a restore leaves the extension's own
  where they are. Rows that are marked as yours and that the extension comes
  with are replaced by the dump's if this restore creates the extension. If
  it was there before and its table holds such rows, the restore refuses
  (exit 4) and says what to do. It refuses too if the destination's version
  of the extension marks other rows than the source's; `dbdr verify` compares
  the marked rows only. A sequence value or a privilege on an extension's
  object that the server refuses is printed as a warning, and the restore
  goes on. (v0.24.1, [bug 0032](docs/bugs/0032-extension-objects-design.md).)
- **Postgres: an older dump of a database with extensions.** A schema file
  from before v0.24.1 creates the tables and views of an extension a second
  time, and stops with `already exists`. It can be restored as it is, with
  `--resume`: repeat the same `dbdr restore --schema=... --data=...
  --resume=<state file>`, and each run gets past one object that is there.
  When it says that a table of an extension already holds rows, `TRUNCATE`
  that table, since the old dump has all its rows, and repeat. Or take a new
  dump, if the source is still there.
- **ClickHouse: an SQL dump on an older server.** ClickHouse 24.8 reads some
  values in the text of an SQL dump as others: a time before 1970 with a
  fraction of a second, and the last digit of some `Float32` and `Float64`.
  A restore there prints a warning. Use `--format=native`, which is exact.
  A `DateTime64` of the year 0000, which only a miscalculation makes, is read
  as the current year by every release.
- **Materialized views are off while their targets load** (see
  [Views during a restore](#views-during-a-restore)).

**What a native dump checks while reading.** ClickHouse answers `200 OK`
before a query has finished, so a query that fails part-way cannot change
its status. dbdr looks for the marker the server writes at the end of
such a response and fails the dump with the server's own message, at
once and without retrying. A server too old to write the marker is asked
to finish each query before answering (`wait_end_of_query=1`, which
buffers one range on the server's disk); dbdr prints a line when it
switches. What this cannot detect is a proxy between dbdr and the server
that cuts a response short by itself, with no error from ClickHouse, and
ends it cleanly: the archive is then short and looks complete. Dump over
a direct connection, or compare row counts after the restore.

**Memory and temporary disk.** Each range is written to a temporary file
beside the archive (`.<archive name>.range.tmp`, mode `0600`, removed when
the dump ends) and copied into the archive when it is complete. dbdr's
memory does not grow with the table. The file holds one range,
uncompressed: for a table that can't be split into ranges (no sorting
key, a text key, or a key with very few distinct values) that is the
whole table, so the output directory needs that much free space on top of
the archive.

### Postgres: binary `COPY` internals

The dump/restore CLI usage is identical to ClickHouse's above (same
flags, same `.zip` layout, same `dbdr restore --schema --data`
invocation -- just add `-e=postgres`); everything below is what happens
underneath it.

**Same idea, Postgres's own primitive.** Postgres's binary `COPY` format
plays the same role ClickHouse's `Native` format does: `COPY (SELECT *
FROM table) TO STDOUT (FORMAT binary)` gets the server's own binary tuple
encoding directly, and `dbdr` copies those bytes straight into the zip
entry -- no per-row scanning or text formatting. Restoring is the mirror
image: `COPY table FROM STDIN (FORMAT binary)`.

**One connection, not two.** ClickHouse needed a second HTTP connection
because its native-protocol Go driver doesn't expose raw undecoded bytes.
Postgres doesn't have that limitation: `pgx`'s `PgConn.CopyTo`/`CopyFrom`
stream raw `COPY` bytes over the same connection used for everything
else, so there's no `--http-port` equivalent needed for Postgres --
metadata and data both go over one connection per database (see [How
dependency ordering works (Postgres)](#how-dependency-ordering-works-postgres)
for why it's one connection *per database* rather than one connection
total).

**Chunking a large table.** Postgres tables have no sorting-key concept
like ClickHouse's `MergeTree` `ORDER BY`, so the table's primary key (or
first usable unique index) is used as the split column instead -- a table
with neither falls back to a single unchunked fetch, same shape as
ClickHouse's fallback for an unsupported key type. Range boundaries come
from `pg_stats.histogram_bounds`, which `ANALYZE` already maintains --
reading it is a metadata lookup, not a table scan, cheaper even than
ClickHouse's single `quantiles()` pass. If the histogram is empty (a
table that's never been analyzed, or too small/uniform to have one),
this falls back to `percentile_disc(...)  WITHIN GROUP (ORDER BY key)`,
a single aggregate pass, same shape as ClickHouse's own fallback. Same
256-range cap, same non-overlapping `WHERE`-predicate construction, same
buffer-the-whole-range-before-writing retry safety as the ClickHouse path.

**The concatenation gotcha ClickHouse's format doesn't have.** Each
`COPY TO STDOUT` response is a fully self-contained stream: an 11-byte
signature, a 4-byte flags field, a 4-byte header-extension-length field
(19 bytes total, all fixed and effectively always zero beyond the
signature), and a 2-byte end-of-data marker at the very end. Naively
appending two ranges' raw output the way ClickHouse's `Native` blocks can
just be concatenated produces a stream with a spurious *mid-file* EOF
marker -- verified live against a real server, which rejects it outright
with `received copy data after EOF marker`. So each range's 19-byte
header and 2-byte trailer are stripped before its rows are appended to
the entry, and the entry gets exactly one header (written once, up
front) and one trailer (written once, at the very end, after every
range) instead.

## Cross-engine dumps: `--format=portable`

`--format=sql` and `--format=native` both commit to a destination engine
implicitly: `sql` is portable text but currently ClickHouse-only, and
`native` is each engine's own binary wire format, unreadable by any other
engine. `--format=portable` is the third option, for the specific case
those two don't cover: dumping from one engine and restoring into a
*different* one (ClickHouse → Postgres or back), including in the common
deployment shape where the source and destination servers are network-
isolated from each other and can't both be reached from one machine at
once -- dump on the source's network, transport the files, restore on the
destination's network, with no direct connection between the two ever
required.

**No destination named at dump time.** A dump writes two kinds of file:
one small `.dbschema` (JSON) holding the schema as an engine-neutral
intermediate representation (`internal/schema`), and one or more
`.dbdata` files (a compact binary row format, `internal/portable`) holding
the data. Neither file says anything about where it's going -- the
destination is chosen later, at restore time, via `dbdr restore`'s own
`--engine`. The same pair of files can be restored into ClickHouse,
Postgres, or (once implemented) MySQL without re-dumping, and restoring
into the *same* engine the dump came from works too, just without
`--format=native`'s speed advantage.

```sh
# On the ClickHouse machine (only ClickHouse reachable here)
dbdr -db=analytics -un=default --engine=clickhouse --only=schema -fmt=portable -o=schema.dbschema
dbdr -db=analytics -un=default --engine=clickhouse --only=data -fmt=portable -o=data.dbdata

# Transport both files anywhere, then restore into a different engine
dbdr restore --engine=postgres -un=postgres --schema=schema.dbschema --data=data.dbdata
```

**No SQL text on the data path, either.** Decoded values are written in
`internal/portable`'s own binary format at dump time and read back at
restore time straight into each destination engine's real bulk-insert
API -- `pgx.CopyFrom`'s binary protocol for Postgres, `clickhouse-go`'s
native-protocol `PrepareBatch`/`Append`/`Send` for ClickHouse -- never
formatted into or parsed out of SQL text. This is what keeps a portable
restore close to `--format=native` speed despite being cross-engine,
where the SQL path's per-row text formatting/parsing cost would
otherwise dominate.

**Large tables split into their own file.** A table's data all lands in
one grouped file at the `--output` path you gave -- unless it's larger
than `--fetch-batch-size` (default 100,000 rows), in which case it gets
its own `<base>_<table>.dbdata` alongside the grouped file instead,
extracted via retried, chunked queries rather than one unbounded query.
This bounds two different risks at once: a single huge table is never one
unbroken multi-hour query (a transient failure only costs that table's
progress, not the whole database's), and it's never one huge file that
has to move across the dump → transport → restore workflow whole.
You don't need to name the files at restore time -- point `--data` at
the grouped file (or the base path) and the per-table files beside it are
found and loaded, whether or not `--schema` is also given.

If a PostgreSQL dump has a table outside `public`, every file name has the
schema too: `<base>_audit.log.dbdata`, `<base>_public.orders.dbdata`. A
`%`, `.`, `/` or `\` that is part of a name is written `%25`, `%2E`, `%2F`
or `%5C`, and a NUL `%00`. Such a dump has [format version](#format-versions) 3. (Up to
v0.21 the schema was left out, and of two large tables with the same name
in two schemas only one was kept. Take such dumps again.)

Two tables whose names differ only in capital letters cannot each have a
file on a disk that ignores case (macOS, Windows). The dump then fails and
says so. Raise `--fetch-batch-size`, so that they share the grouped file.

**A lost file ends the restore before it starts.** Before it connects,
`dbdr restore` works out which files the dump should have, and exits with
status 6 if one it needs is missing (`--dry-run` too). It goes by the
best list there is:

- **The manifest beside the dump** (`<--data>.manifest.json`, or that of
  the run if it dumped several databases). Keep it with the files. A file
  that has a fitting name but is not in the manifest, such as one left
  from an earlier dump, is not loaded, and that is said on standard error.
- **Without a manifest, the tables of `--schema`.** Each needs a file of
  its own or a section in the grouped file. If the data was dumped without
  some of the tables on purpose, restore with `--schema` alone, and then
  with `--data` alone.
- **With neither**, a missing file cannot be noticed. A note says so.

A table left out with `--include-table`/`--exclude-table` is not missed.
Sizes and checksums are not compared; that is what
[`dbdr verify`](#dbdr-verify) does. The manifest is not signed, so none of
this protects against someone who can change the dump's directory.

**Origin-type markers keep a lossy mapping round-trip-exact.** Some
source types (`UInt64`, `UInt16`, ...) have no matching type on the
other engine and have to land on a wider or differently-shaped
stand-in (`UInt64` → `numeric(20,0)`, `UInt16` → `integer`). Re-inferring
the original type from that stand-in's own shape alone is unreliable --
a `numeric(20,0)` is also exactly what a genuine Postgres `numeric(20,0)`
column looks like. So every table/column `CREATE` statement a portable
schema restore emits also carries the recovered type as a `dbdr:
origin=<json>` SQL comment (`internal/schema.EncodeComment`/
`DecodeComment`) alongside any real user comment. The *next* dump reads
that comment back and trusts it over the destination's native type
string, so `UInt64 → numeric(20,0) → UInt64` (not `Decimal(20,0)`) and
`UInt16 → integer → UInt16` (not `Int32`) round-trip losslessly however
many times the data moves back and forth -- confirmed live (see below).
A column with no marker (never round-tripped, or hand-written on the
destination) still falls back to the plain shape-based inference as
before.

**A value arrives as it was, or the restore says so.** What to know about
the values that one engine has and the other has not:

- **Dates and times.** A PostgreSQL `date` becomes `Date32` and a
  `timestamp` `DateTime64(6, 'UTC')`; ClickHouse's `Date`, `Date32`,
  `DateTime` and `DateTime64(p)` stay what they are. Into PostgreSQL, the
  7th to 9th digit of a second is cut off, with a warning per column. A
  value that a ClickHouse column cannot hold ends the load, with the column,
  the value and the type to use. That is a timestamp outside 1677 to 2262,
  which the ClickHouse driver cannot send, and `infinity`. The way out is a
  `String` column: restore with `--schema` alone, run the `ALTER TABLE` from
  the message, and restore with `--data` alone. A column that you made
  yourself is checked the same way; if it only lacks digits of a second,
  they are cut off with a warning.
- **Arrays.** ClickHouse has no `NULL` for an array, so such a row gets an
  empty one, with a warning and the number of rows. A `NULL` inside an array
  is kept. PostgreSQL has no arrays of unequal length inside one array
  (`[[1,2],[3]]`): that load fails and names the column. A PostgreSQL column
  with arrays of one and of two dimensions cannot be dumped (exit status 4);
  use `--format=native`.
- **`numeric` without a precision** is kept exactly. In ClickHouse, where no
  `Decimal` holds every such number, it becomes `String`, with a warning.
- **Types without an equivalent** (`time`, `interval`, ranges, `Map`,
  `Tuple`, `Int128`) are carried as the server's own text, with a warning.
- ClickHouse's `MATERIALIZED` columns become ordinary ones with the values
  they had. `ALIAS` and `EPHEMERAL` columns hold no data and are left out.
  Both are said.
- A ClickHouse table's `ORDER BY` (used for chunking above, and rendered
  as the destination's sort/index hint) is **never** rendered as a
  Postgres `PRIMARY KEY` or `UNIQUE` constraint -- `ORDER BY` is a
  physical sort order with no uniqueness guarantee (`ReplacingMergeTree`/
  `SummingMergeTree` exist specifically to collapse duplicate key values
  at merge time), so enforcing uniqueness on restore would reject
  legitimately duplicate rows. It becomes a plain (non-unique) index
  instead, on both engines.
- A column's `DEFAULT` expression is engine-specific SQL text
  (`murmurHash3_64(...)`, `now()`, etc.) that's not translated between
  dialects beyond a small, explicit table of portable equivalents
  (`now()`, boolean/numeric literals). Anything outside that table is
  dropped with a warning at restore time, and the column becomes
  nullable with no default rather than silently emitting DDL that
  doesn't parse on the destination.
- MergeTree-family engines (`MergeTree`, `ReplacingMergeTree`,
  `SummingMergeTree`) all collapse to a plain table on a ClickHouse
  destination -- the merge-time dedup/summing behavior doesn't carry
  over. Materialized views have no clean neutral equivalent (a live
  insert trigger writing into a separate table) and are skipped with a
  warning; their target table's data still transfers normally as a plain
  table.
- A ClickHouse database has no schemas, so a Postgres table keeps only its
  own name there. If two tables from different schemas would get the same
  name, the restore refuses before it changes anything (exit status 4).
  Restore each schema into a database of its own, from the same dump:
  `--include-table='audit.*' --database=shop_audit`. The reverse direction
  always uses `public`.

Verified live against a real multi-table, ~202M-row ClickHouse database,
round-tripped ClickHouse → Postgres → ClickHouse: exact row counts and
matching aggregate checksums throughout (including a `UInt64` hash
column summing to the identical value on both ends across a 199M-row
table), and `DESCRIBE` confirmed the origin-marker mechanism recovered
`UInt64`/`UInt16` columns exactly rather than degrading to
`Decimal(20,0)`/`Int32`.

## Data dump semantics (ClickHouse)

- Plain `View`s have no storage of their own and are never dumped with data.
- `Distributed`, `Dictionary`, `Merge`, `Buffer`, streaming engines
  (Kafka/RabbitMQ/NATS/S3Queue), and similar source/passthrough engines are
  schema-only; their data lives elsewhere.
- A `MaterializedView` without a `TO` clause owns an internal
  `.inner_id.<uuid>` table that is recreated with a fresh UUID every time
  the view's `CREATE` statement runs, so that internal table is excluded
  from the dump entirely. Its data is dumped through the view's own name
  instead (unless `--rebuild-mv-data` leaves it out) (`INSERT INTO db.mv_name ...`, which
  ClickHouse routes to whatever internal storage is currently attached).

### A dump taken while the database is written to (ClickHouse)

ClickHouse gives dbdr no snapshot that spans queries, and dbdr does not
pretend to one. A table is read by several queries (a row count, one
pass to pick key ranges, then one query per range), and tables are read
one after another. Each query sees the table as it is when that query
runs. What that guarantees, and what it does not:

- **One table, inserts only.** Every row that was in the table before
  the dump started, and is still there when its range is read, is in the
  dump exactly once: the ranges do not overlap, together they cover every
  key, and a row does not change its key. A row inserted during the dump
  is in the dump if its range had not been read yet, and absent
  otherwise.
- **One table, rows removed or rewritten.** Rows removed during the dump
  by a mutation (`ALTER ... DELETE/UPDATE`), a lightweight `DELETE`, a
  TTL, or a merge that collapses rows (`ReplacingMergeTree`,
  `CollapsingMergeTree`, `SummingMergeTree`, `AggregatingMergeTree`) may
  be present in one range and absent from another. The dump holds what
  each range held at its own moment.
- **Across tables.** Tables are not read at the same moment. A rollup (a
  materialized view's target) can hold the contribution of rows its
  source table's dump does not have, or lack that of rows it does have,
  depending on which was read first.

To get an exact copy, stop the writes for the length of the dump (pause
the ingest, or dump a replica whose replication queue is stopped with
`SYSTEM STOP FETCHES` / `SYSTEM STOP REPLICATION QUEUES`), and stop
merges and TTL too (`SYSTEM STOP MERGES`, `SYSTEM STOP TTL MERGES`) if
the tables collapse or expire rows. dbdr offers no flag for this: a time
bound would need every table to have a column that orders its inserts,
and ClickHouse has none of its own. After a dump taken during writes,
compare counts on a quiet source and destination before relying on it.

## One snapshot (Postgres)

A Postgres dump reads everything from one moment. When dbdr starts on a
database it opens a `REPEATABLE READ, READ ONLY` transaction and reads
the catalog, every range of every table, and the sequence values inside
it. Rows written while the dump runs are not in it, a large table read
in many ranges neither misses nor repeats a row that moves between
them, and tables agree with each other: every foreign key in the dump
holds, because it held at that moment.

Schema and data are separate files in the native and portable formats.
Two runs of dbdr are two snapshots, so write both in one run:

```sh
dbdr -e=postgres -db=shop -un=dumper --only=data -fmt=native \
  --schema-output=shop_schema.sql -o=shop.zip
```

`--schema-output` names the schema file the same run also writes (a
`schema.sql` beside a native archive, a `.dbschema` beside a portable
`.dbdata`; `_<database>` is inserted when several databases are dumped).
The schema is written first and the data is read from the same
snapshot.

- **Sequences.** A sequence's value is not part of any snapshot;
  Postgres hands it out outside transactions. dbdr reads it after the
  snapshot is taken, so the restored sequence is at or above every value
  its column holds in the dump, and may be above it by the numbers
  handed out since.
- **A lost connection ends the dump.** The snapshot lives in one
  connection. If that connection is lost, or the transaction fails,
  dbdr stops with an error and does not retry: a new connection could
  only read another moment. (`--fetch-retries` therefore has little
  left to do on Postgres.) Run the dump again.
- **Cost on the server.** An open snapshot keeps vacuum from removing
  rows deleted after it began, for as long as the dump runs. On a busy
  database, dump a replica, or expect some bloat after a long dump. A
  server-side `idle_in_transaction_session_timeout` shorter than the
  time dbdr spends between two queries ends the dump.
- **Several databases** are dumped one after another, each from its own
  snapshot; Postgres has no snapshot across databases.
- **ClickHouse** accepts `--schema-output` too, as a convenience. It has
  no snapshots; see "A dump taken while the database is written to".

## Data dump semantics (Postgres)

- Plain views have no storage of their own and are never dumped with data.
- Materialized views are dumped `WITH NO DATA` and excluded from
  `--format=native`'s data entirely, then repopulated by `dbdr
  restore`'s `Finalize` step -- see
  [Materialized views and sequences (Postgres)](#materialized-views-and-sequences-postgres).
- Sequences (both `SERIAL`-owned and identity-column) have no row data of
  their own; their current counter value is captured and restored as
  part of the schema dump instead of as `--format=native` data -- see the
  same section above.
- Foreign tables, standalone (not column-owned) sequences and several
  other kinds of object are not dumped; the dump names the ones the
  source has -- see [Known limitations](#known-limitations).

## Large tables: `--fetch-batch-size` and `--fetch-retries`

This is about `--format=sql`; native chunking (both backends) is covered in
its own section above and cuts a table in the same way.

A table with a usable sorting key (i.e. `system.tables.sorting_key` isn't
empty or `tuple()` -- true for essentially every real MergeTree-family
table) is not read with one unbounded `SELECT * FROM table`. `dbdr` cuts it
into ranges of the leading key column, of about `--fetch-batch-size` rows
each (default 100,000; 256 ranges at most). The ranges are fixed before the
first one is read and do not overlap, so every row is in exactly one, also if
many rows share a key. Within a range, rows are in the order of the sorting
key. Each range goes to a temporary file beside the output first, and into
the output only once it is complete.

This matters once a table gets big enough that reading it takes real time.
A single very long-running streaming query is exactly the kind of thing a
busy server can stall on for minutes -- background merges, resource
contention, anything -- and clickhouse-go's read timeout (5 minutes by
default) then kills the connection. With ranges, a transient failure costs
one range: `dbdr` reconnects and reads it again (up to `--fetch-retries`
times, default 5, with exponential backoff). What the failed attempt had read
is discarded, so a retry writes no row twice. `dbdr` also counts the rows of
each range, because a dropped connection can end a result early without an
error; fewer rows than the server has count as a failure.

A table with no sorting key, or with one that `quantiles()` does not take
(such as a `String`), is read with one query, which is retried as a whole.

> Up to v0.23.1 an SQL dump could leave out rows of a table with more rows
> than `--fetch-batch-size` if several rows shared a sorting key
> ([bug 30](docs/bugs/0030-sql-dump-skips-duplicate-keys-research.md)).

### How values are written

The server writes the rows of an SQL dump itself (`formatRow`), so a
value of any type is written the way ClickHouse reads it, bytes that are not
UTF-8 included. A `DateTime` is written in UTC, `'2026-01-02T03:04:05Z'`, and
means the same time on a server in another time zone. The file sets
`date_time_input_format = 'best_effort'` for its own session, because older
releases do not read that form by default. Over HTTP, where each statement can
be a session of its own, set it for the user.

Writing times this way needs the setting `date_time_output_format = 'iso'`,
which a login with `readonly = 1` may not change. If the database has a time
column, such a login is refused (exit 4) unless the setting is its own:

```sql
ALTER USER dumper SETTINGS readonly = 1, date_time_output_format = 'iso';
```

> Up to v0.24.0 an SQL dump changed some values without a word: strings that
> are not UTF-8, `Time`, `Variant`, `Dynamic`, maps with a key twice, and times
> read in another time zone. Named tuples, 128- and 256-bit integers and some
> other types gave a file that could not be loaded. Dump such tables again
> ([bug 26](docs/bugs/0026-silent-omissions-research.md)).

## Limiting the load: `--max-threads`, `--max-memory`, `--max-rate`

By default a query may use whatever the login's settings allow. On a
server that also answers production queries, cap it:

```sh
dbdr -db=analytics -un=dumper --only=data --format=native \
     --max-threads=1 --max-memory=500MiB --max-rate=20MB
```

| Flag | ClickHouse | PostgreSQL |
|---|---|---|
| `--max-threads=N` | `max_threads` on every query | at most N-1 parallel workers beside each query's own process, index builds included; never raises the server's setting |
| `--max-memory=SIZE` | `max_memory_usage` on every query; the server fails a query that needs more, and so the run | refused: PostgreSQL has no such limit |
| `--max-rate=SIZE` | bytes per second exchanged with the server, over all connections together, and the speed of each query inside the server | bytes per second exchanged with the server, over all connections together |

A size is a number of bytes, or a number with `kB`, `MB`, `GB` (powers of
1000) or `KiB`, `MiB`, `GiB` (powers of 1024). The lowest rate is
`256KiB`. All three work the same on `dbdr restore` and `dbdr verify`.

- **ClickHouse logins with `readonly = 1`** may not change settings, so
  the server refuses their queries when a limit is given. Give the login
  `readonly = 2`, or put the limits in its settings profile.
- **On ClickHouse, `--max-threads` and `--max-memory` replace the
  profile's values**, upwards too. A constraint on the profile prevents
  that.
- **A slower Postgres dump holds its snapshot for longer**, and vacuum
  cannot remove dead rows meanwhile.
- **On Postgres, `--max-rate` does not slow work that stays inside the
  server**: `--manifest-checksums`, `verify`'s checksums, index builds.

## Resuming an interrupted dump or restore: `--resume`

A dump that fails removes what it wrote, and a restore that fails must be
started over in an empty database. For a run of hours, give it a state
file. If it is interrupted, run the same command again:

```sh
dbdr -db=analytics -un=dumper --only=data -fmt=native \
  -o=data.zip --schema-output=schema.sql --resume=dump.state

dbdr restore -un=restorer -s=schema.sql -d=data.zip --resume=restore.state
```

If the file is not there, the run starts from the beginning; if it is, the
run goes on. It is deleted when the run has succeeded. It holds names of
databases, tables and columns, no row, no password and no key.

**A dump** skips the tables that are finished, and reads the one that was
under way again from its start. All large objects of a database count as one
table.

- It is for `--only=data` with `--format=native`, or with
  `--format=portable` without `--compress`, and needs `--output`. SQL text
  cannot be resumed.
- Until the whole run is finished, its files are named `<name>.partial`,
  which `restore` and `verify` refuse, and there is no manifest. In a
  bucket there is no object: the upload stays open. A lifecycle rule that
  aborts unfinished uploads must leave you the time to resume.
- The command line, the server and dbdr's version must be the same, or
  the run is refused (exit 4). So is it if a finished table was altered or
  dropped in between.
- **PostgreSQL: a resumed dump is not of one moment.** The snapshot of the
  interrupted run is gone, and the remaining tables are read from a new
  one. Rows of two tables may disagree, and a foreign key may refuse them
  on restore. dbdr says so when it resumes and when it is done, the
  manifest has `not_one_moment` for the database, and `dbdr verify`
  repeats it. If you need one moment, start again without the state file.
- To a service that wants all parts of an upload to have one size
  (Cloudflare R2), a dump cannot be resumed.

**A restore** skips the schema statements it has applied and the tables it
has loaded, empties the table it was loading, and loads it again.

- Every table to load must be empty at the start. dbdr empties a table
  only if its own state says that it had begun to load it.
- Each table's rows are counted after its load, and compared with the
  dump's count where that is exact. On resume they are counted again: if
  something else changed a loaded table, the restore is refused.
- Large objects are never emptied or removed. The state has the last one that
  is stored, and the load goes on behind it.
- The dump's files, the server and the options must be the same.

The design is in [`docs/design/0036-resume.md`](docs/design/0036-resume.md).

## Incremental backups: `--base` and `--increment`

`--base` takes the manifest of an earlier dump and writes only what has
changed since. The base can itself be an increment.

```sh
dbdr -db=shop -un=dumper --only=data -fmt=native -o=full.zip --schema-output=full.sql
dbdr -db=shop -un=dumper --only=data -fmt=native -o=mon.zip  --schema-output=mon.sql --base=full.zip.manifest.json
dbdr -db=shop -un=dumper --only=data -fmt=native -o=tue.zip  --schema-output=tue.sql --base=mon.zip.manifest.json

# to what it was on Tuesday: the last schema, the full dump, every increment in order
dbdr restore -un=restorer -s=tue.sql -d=full.zip --increment=mon.zip --increment=tue.zip
```

- **ClickHouse: by partition.** An increment holds the partitions that were
  inserted into, merged or altered. The rest is not read. A table that was
  altered, one without partitions that changed, and one that is not a
  MergeTree table are dumped whole. The login needs `SELECT` on
  `system.parts`; without it every table is dumped whole, and dbdr says so.
  On a replicated table, take the whole chain from one replica.
- **PostgreSQL: by table.** An increment holds the tables whose content or
  definition changed; each partition of a partitioned table counts as a
  table. It makes the dump and its transfer smaller, not the work of the
  server, which reads every table to compute its checksum. Take the full
  dump with `--manifest-checksums`. The increment is of one moment, like
  any dump. Large objects are in an increment all, or not at all if nothing
  about any of them changed. If the base has them, the increment cannot be
  made without them.
- **Encrypted PostgreSQL dumps** also need `--fingerprint-key=FILE`, on the
  full dump and on every increment. The manifest is readable by whoever
  gets the dump, and without a secret it would let them test guesses at
  what a table holds. Make one with
  `(umask 077; openssl rand -hex 32 > fp.key)` and keep it on the backup
  host. It opens no dump. If it is lost, take a new full dump.
- **The restore is refused, and nothing changed, if the chain is broken**:
  an increment missing, given twice, out of order, or of another full dump.
  dbdr cannot know of increments after the last one you give; it prints
  when the last one was written.
- On ClickHouse the restoring login needs `ALTER DELETE` on the tables, to
  drop the partitions that an increment replaces. Only tables that were
  empty when the restore began are touched. `--append` is refused.
- **Every dump of a chain is needed.** Take a full dump regularly, and
  delete a chain only as a whole.

`dbdr verify tue.zip.manifest.json` checks Tuesday's files and, with a
server, the whole restored database: an increment's manifest has the rows
and checksums of every table, also of those it does not hold. `--base`
does not go with `--rebuild-mv-data`: a view would count replaced rows
twice. It works with `--resume`, `--encrypt-to` and `s3://`. Every archive made by
v0.20.2 or later can be a base; older versions refuse to load an increment.

The design is in [`docs/design/0035-incremental.md`](docs/design/0035-incremental.md).

## Large objects (Postgres)

A large object is a value that PostgreSQL stores outside the tables; a row has
its number, in a column of type `oid`, `lo`, or any other. A dump with
`--only=data --format=native` holds all of the database, each with its number,
content, owner, privileges and comment, from the same snapshot as the rows. It
also does if the database has no table.

- **Older dumps do not have them**: up to v0.24.1 no dump of dbdr did. If a
  database has any (`SELECT count(*) FROM pg_largeobject_metadata`), take its
  dumps again.
- **The dump is refused** (exit 4), before it writes anything, if the login may
  not read every one. It needs to be a superuser, a member of
  `pg_read_all_data` (PostgreSQL 14 and later) or of the roles that own them; or
  leave them all out with `--large-objects=none`. Such a dump says how many it
  left out, and so does a restore of it, if the manifest is beside it.
- **Each gets its own number back.** If one of the numbers is taken in the
  destination, the restore is refused before it changes anything, also with
  `--append`. `DROP TABLE` and `DROP SCHEMA` leave large objects in place, so
  this is what a second restore into one database runs into. Create the
  database anew; or, if none of its large objects is needed, repeat this until
  it returns no row (one statement for all of them can run out of locks):

  ```sql
  SELECT lo_unlink(oid) FROM (SELECT oid FROM pg_largeobject_metadata LIMIT 1000) AS o;
  ```
- **Owners.** Each is created by the role that owned it, so the login must be able
  to become that role, as for the schema file. With `--no-owner` they belong to
  the login, and `--no-privileges` leaves out their grants. Both work without
  `--schema` for this.
- **They are loaded after the tables**, in transactions of up to 1,000 objects or
  16 MiB. Each object comes whole or not at all. A lost connection is taken up
  again, `--fetch-retries` times; dbdr first ends the session that was cut off
  (see [what restore checks](#restoring)), or that would
  keep the new one waiting.
- **`--resume` goes on only with the same large objects.** If the archive has
  others than were loaded, because one of the two is damaged, the restore is refused.
- **Limits**: 1 MiB for a comment, 1,023 bytes for a role's name, 10,000
  privileges for one object, about 200,000 different roles. A dump that would
  exceed one fails.
- A `--format=portable` dump and a schema file have none, and say how many the
  database has.

The design is in
[`docs/bugs/0033-large-objects-design.md`](docs/bugs/0033-large-objects-design.md).

## Names with a dot or a slash

The table `c` of the PostgreSQL schema `a.b` and the table `b.c` of the schema
`a` are both `a.b.c` if the names are only put together. In an archive, a
manifest, the result JSON and the `--resume` state, dbdr therefore writes a
`%` in the schema's name as `%25` and a `.` as `%2E`: `a%2Eb.c` and `a.b.c`.
The first dot always ends the schema's name. A manifest with such a name has
`"escaped_names": true`. A database's name has its `%` and `/` written as
`%25` and `%2F` in an archive and the state, and is as it is in a manifest.
Every other name looks as it always did.

`--include-table` and `--exclude-table` take the name without any of this:
`a.b.c` matches both tables.

In a native archive below format version 5, `a.b.c` can be either table. If the
destination has both, the restore refuses (exit 4) and loads nothing.

Up to v0.24.0 the two tables shared one name. In a native archive one took
the place of the other. If you have such schemas, take those dumps again, and
start an incremental chain with a new full dump: an increment on an older one
is refused (exit 4).

## Compressed output: `--compress`

`--compress=gzip` or `--compress=zip` wraps the output file in a streaming
compressor: SQL text is compressed incrementally as `dbdr` generates it
(each `Write` call flows straight through gzip's DEFLATE stream or the
zip entry's DEFLATE stream), not buffered in full and compressed as a
separate pass afterward. Both formats produce standard, valid archives --
verifiable with `gzip -t` / `unzip -t`, and openable with `gunzip`, `unzip`,
7-Zip, WinRAR, or your OS's built-in archive tool.

If `--output` doesn't already end in the right extension, it's appended
automatically (`.gz` for gzip, `.zip` for zip). Note that the zip format's
central directory (its file index) is inherently written at `Close()` time
regardless of streaming -- that's a property of the zip container format
itself, not a sign that compression was deferred to the end; the actual
per-chunk compression work happens as data streams in.

Compression is not encryption; see [Encrypted
dumps](#encrypted-dumps---encrypt-to). With both, the output is compressed
first and then encrypted (`shop.sql.gz.enc`).

## Format versions

Every dump file dbdr writes says which version of its format it is, and
which dbdr wrote it:

| File | Where the version is |
|---|---|
| native archive (`.zip`) | the zip comment: `{"format":"dbdr-native","format_version":1,"dbdr_version":"v0.13.1"}` |
| `.dbschema` | the JSON fields `format_version` and `dbdr_version` |
| `.dbdata` | a header: the bytes `DBDR`, the version, the dbdr version |
| encrypted file (`.enc`) | the 8th byte of the file is the container's own version, 1; the file inside has its version as above |

The format version of the first three is **1**, except for these kinds
of dump that an older dbdr would restore wrongly:

- **2**: the archive of an [incremental dump](#incremental-backups---base-and---increment) (v0.20.2).
- **3**: a portable dump with a table outside the schema `public`, or with
  a `%`, `.`, `/` or `\` in a table's name (in ClickHouse, a `/` or `\`).
  Its files name each table with its schema.
- **4**: a native ClickHouse archive, full or incremental, of a database with
  a materialized view that has no `TO` table, with its rows (v0.23.1). An
  older dbdr can fail on such a view, or load its rows twice.
- **5**: a native archive with a table in a PostgreSQL schema that has a `.`
  or `%` in its name, or of a database that has a `/` or `%` in its name
  (v0.24.1). See [Names with a dot or a slash](#names-with-a-dot-or-a-slash).
- **6**: a portable dump with a date or time before 1677-09-22 or after
  2262-04-11, an array of arrays from PostgreSQL, a `NULL` inside an array,
  or a `numeric` column without a precision (v0.24.1). An older dbdr wrote
  the first of these as other dates, without a message. Its files name each
  table with its schema, like those of version 3.
- **7**: a native archive with [large objects](#large-objects-postgres), or an
  increment on a dump that had some (v0.25.1). An older dbdr would restore the
  rows without them.

A file has the highest version that it needs. The manifest has the highest
one of the run: of several archives, one beside it can have a lower one.

The promise:

- A dbdr restores every format version up to its own, and files written
  before versioning (v0.12 and earlier), which carry no version.
- A dbdr refuses a file with a newer format version than it knows. The
  check reads only the files, before the server is connected to, so
  nothing has been changed when it refuses. Restore such a file with a
  dbdr at least as new as the one that wrote it.
- The format version goes up only when a dbdr that knows the old format
  would read a new file wrongly or not at all. A new dbdr release does
  not by itself change it.

A native archive of format version 1 still restores with an older dbdr.
One of version 4 needs v0.23.1, one of version 5 or 6 needs v0.24.1, and one of
version 7 needs v0.25.1, so
upgrade the hosts you restore on first:
v0.13.1 and later refuse it, but v0.12 and earlier do not look at the
version. `.dbdata` and `.dbschema` files
written by this version need v0.13.1 or later to restore: an older dbdr
does not know the `.dbdata` header. Those of format version 3 need v0.22.1.
A portable dump written before that, with a table outside `public`,
restores into the right schema if `--schema` or the manifest is there and
no other table has the same name. If one has, the restore refuses: the
rows cannot be told apart. A same-engine schema file
(`schema.sql`) is SQL text and carries no version.

A portable dump by v0.23.1 or earlier has three limits that a newer dbdr
cannot always make good; take it again if one concerns you:

- A `timestamp` outside 1677 to 2262 was written as another time. (A `date`
  was as well, but there it can be told, and is restored right.)
- PostgreSQL arrays of arrays were written as one flat array.
- From ClickHouse, it does not say whether a column was `DateTime` or
  `DateTime64`. The column becomes `DateTime`, and the restore stops at the
  first value that this would change. The message has the `ALTER TABLE`
  statement that makes room for it.

## Tested versions

Every push runs `scripts/integration.sh`, real dumps and restores
against real servers, on these images:

| Engine | Image | In CI |
|---|---|---|
| ClickHouse | `clickhouse/clickhouse-server:26.10.40.7` | both jobs |
| PostgreSQL 17 | `postgres:17.10-alpine` | job "integration (shop fixture round trips)" |
| PostgreSQL 18 with pgvector 0.8.1 | `pgvector/pgvector:0.8.1-pg18` | job "integration (PostgreSQL 18 with pgvector)" |

A `vector` column and its `hnsw` index restore with identical checksums
in the native format. The schema file creates the extension, which the
destination server must have installed. The portable format has no
vector type and carries the column as text, with a warning. Other
versions are not tested; the oldest ClickHouse dbdr has been run against
by hand is 24.8.

## Known limitations

- **A few sizes have a limit**, so that a damaged file cannot take all memory. In a
  portable dump a name has up to 64 KiB and an array up to 64 levels. In a native
  archive the list of what an increment changed, and that of the columns, have up
  to 64 MiB each: about two million partitions. A dump that would pass one fails,
  and a file that does is refused (exit 6). A single value has no limit.
- **ClickHouse, `--format=sql`:** a table with a `Variant`, `Dynamic`,
  `JSON` or `Geometry` column is refused, by name and before anything is
  written (exit 4): the text of such a value does not say which type it has.
  Use `--format=native`.
- **`MATERIALIZED` columns (ClickHouse).** A dump holds their values and a
  restore stores them (v0.24.1). An archive from before has none, and the
  server computes the column anew at the destination, which for `now()` or
  `rand()` gives other values; the restore names such columns. `dbdr verify`
  does not see them: its checksum covers the columns of `SELECT *`.
- Cross-database dependencies (e.g. a dictionary sourced from a different
  database) are not resolved; only relationships within the dumped
  database are ordered.
- With `--rebuild-mv-data`, a materialized view whose query joins multiple
  source tables can produce results that diverge from the original
  snapshot, depending on the relative load order of those tables during
  replay, and a target loses every row its source no longer holds (see the
  `--rebuild-mv-data` section above). The default does not have this
  problem: it dumps the targets' own rows.
- `--format=native`'s range splitting uses `quantiles()`, an approximate
  aggregate, so ranges on heavily skewed data (a few key values with
  disproportionately many rows) can end up noticeably uneven in size.
  This doesn't affect correctness -- every row still lands in exactly one
  range -- only how evenly the work is split.
- `--format=native` chunking splits on the table's leading sorting-key
  column only. `quantiles()` doesn't support every type -- notably not
  `String` -- so a table whose leading key column is such a type dumps
  as a single unchunked fetch instead of being chunked, which reintroduces
  the original large-table timeout risk for that specific table.
- **Postgres:** `--format=sql`'s data path (portable `INSERT` statements)
  isn't implemented yet -- `Dump()` returns a clear error if you ask for
  it without `--only=schema`. Use `--format=native` (paired with
  `--only=schema`) in the meantime.
- **Postgres: objects a schema dump leaves out.** A schema dump writes
  schemas, extensions, collations, enum, domain, composite and range types,
  sequences and where they stand, functions, procedures, aggregates, tables
  (with columns and their collations, defaults, generated and identity
  columns, constraints, indexes, partitioning and inheritance, `UNLOGGED`,
  storage, compression, statistics targets, `CLUSTER ON` and replica
  identity), views and their column defaults, materialized views, triggers,
  row-level security policies, the options of tables and views (a view's
  `security_invoker`, a table's `fillfactor`), comments, owners and grants.
  It does **not** write:
  - rules other than a view's own, event triggers, publications;
  - indexes on materialized views, statistics objects;
  - operators, operator classes and families, casts, conversions,
    transforms, languages and access methods;
  - text search configurations, dictionaries, parsers and templates;
  - aggregates that are ordered-set or moving, or that have a sort
    operator, and range types with a canonical function;
  - foreign-data wrappers, foreign servers, user mappings and foreign
    tables;
  - default privileges (`ALTER DEFAULT PRIVILEGES`);
  - subscriptions and security labels;
  - which tablespace a table or index is in: a tablespace is part of the
    server, and one that is missing would stop the restore;
  - the database's own privileges and connection limit, and settings made
    with `ALTER DATABASE ... SET` or `ALTER ROLE ... IN DATABASE ... SET`;
  - the value of a sequence that the login may not read (it needs `SELECT`
    on it).

  Each of these that the source has is printed on the terminal and written
  into the schema file's header and the manifest, by name. A password, as in a subscription or a user mapping, and the
  value of a setting are neither read nor written. `--strict-schema` makes
  their presence an error, and nothing is written (exit 4). With
  `--exclude-table`, what belongs to that table is not on the list.

  The owner of the database is on the list too, unless it is the server's
  first superuser. Every database has one, so `--strict-schema` lets it pass.
  The database restored belongs to the login that creates it.

  Large objects are rows, not schema: a native dump of the data
  [has them](#large-objects-postgres). A schema file without one says how many
  there are, and `--strict-schema` lets them pass.

  Not written and **not** reported: the roles themselves (`pg_dumpall` writes
  them; `dbdr restore` checks that those the file names are there), and that
  the columns of a table made with `INHERITS` came from its parent: they are
  its own after the restore, so a later `DROP COLUMN` on the parent leaves
  them.
- **Postgres: extensions.** The schema file has `CREATE EXTENSION`, and what
  you changed on the extension's objects as far as it can be told from the
  extension's own work: privileges, the values of the sequences it marks for
  a dump, and triggers with a function of yours. The rest:
  - An index, constraint, column, policy, rule, comment, option or statistics
    target that you added to an extension's table is not written and **not**
    reported: the catalogs do not say who made it. `pg_dump` has the same
    limit. If you added a column to a table whose rows are dumped, the restore
    stops at that table and names the column.
  - Whatever you added to an extension with `ALTER EXTENSION ... ADD` is the
    extension's from then on, a table with its rows as well as a view or a
    function. It is not written. `pg_dump` does the same.
  - `CREATE EXTENSION` names no version, as in `pg_dump`: the destination gets
    its own default version. Create the extension first to have another.
  - Rows in a table that the extension does not mark for a dump, and marked
    tables' rows that are the extension's own, even if you changed them, are
    not in a native dump. The dump names each such table. They are not a
    failure for `--strict-schema`. A portable dump has every row of every
    table, and no extension: if the destination is to have the extension,
    leave its tables out with `--exclude-table`.
- **Postgres: encoding and locale of the database.** The restore creates the
  database with the server's default. The schema file has the source's, and
  `dbdr restore` and its `--dry-run` say so if the two differ: text can then
  sort in another order. To have the source's, create the database first.
- **Postgres: restoring to an older version.** What an older server does not
  know, and no row depends on, is a warning with the statement, and the
  restore goes on: an unlogged sequence (15), the compression of a column (14,
  and `lz4` only where the server has it), newer autovacuum options of a
  table, and `NOT NULL` with `NO INHERIT` or `NOT VALID` (18). Without the
  last, the column has no `NOT NULL` there. A restore stops if it would
  change what the database means: a view with `security_invoker` needs 15, a
  collation needs a provider and locale that the server has, `VIRTUAL` columns
  and `NOT ENFORCED` constraints need 18, and before 18 a table that inherits
  from another needs each `NOT NULL` of it.
- **Postgres: a database, schema or extension that somebody else made**, as on
  a managed server. Only its owner may comment on it, so the comment is a
  warning, and the restore goes on. The login needs `CREATE` on the database
  and on the schemas; use `--no-owner --no-privileges`.
- **Names.** Table and column names may have any character, except that a
  portable dump with a ClickHouse name that is not UTF-8 is refused (exit 4)
  before anything is written. If a column has other characters than letters, digits and `_`, a
  portable restore into an existing ClickHouse table needs the same
  columns in the table and in the file.
- **Postgres: row-level security.** dbdr reads with `row_security = off`,
  so a table whose policies would filter the login's rows is refused,
  by name and before anything is written (exit 4), rather than dumped in
  part. Dump as a role that owns the table or has `BYPASSRLS`, or leave
  the table out with `--exclude-table`. A table with `FORCE ROW LEVEL
  SECURITY` refuses its owner too. There is no option to dump the
  filtered rows.
- **Postgres:** `--format=native` chunking splits on the table's primary
  key (or first usable unique index) only; a table with neither falls
  back to a single unchunked fetch, same tradeoff as ClickHouse's
  unsupported-key-type case above.

## Development

```sh
go build ./...
go vet ./...
go test ./...
```

`make it` (or `scripts/integration.sh`) runs the integration round trips.
It starts throwaway ClickHouse and Postgres containers on `127.0.0.1`, so it
needs Docker. `scripts/ci-local.sh` runs everything CI runs, the
integration jobs in a Linux container as on GitHub; run it before a push.
The harness loads the book's
[`shop` fixture](book/volume-1-inside-dbdr/shop-database.sql), then dumps and
restores it seven ways: ClickHouse sql, native and portable to ClickHouse
and to Postgres, plus Postgres native and portable to Postgres and to
ClickHouse. It then compares counts, sums and checksums on both sides.
Nine more cases, one per fixed bug, build their own small databases:
NULL and NaN keys, memory use, a read the server fails, loads broken by a
fault-injecting proxy ([`scripts/faultproxy`](scripts/faultproxy)),
rollups that outlive their source, a restore beside the original, and
Postgres partitions.
`scripts/integration.sh --help` lists the cases and the options. CI
(`.github/workflows/ci.yml`) runs vet, the unit tests and the harness on
every push to `main`/`dev` and on every pull request.

## Building release binaries

`scripts/build.sh` cross-compiles for macOS, Linux, and Windows on both
amd64 and arm64, embedding version/commit/date via `-ldflags`.

```sh
make build            # host OS/arch only, into ./dist
make build-all         # all 6 platform/arch combos, into ./dist
make build-archives    # all platforms, packaged as .tar.gz/.zip + checksums.txt
make clean              # remove ./dist
```

Or call the script directly for more control:

```sh
scripts/build.sh --local              # host only
scripts/build.sh                      # all platforms
scripts/build.sh --archive            # all platforms, packaged
scripts/build.sh --clean --archive    # wipe dist/ first
VERSION=v1.2.3 scripts/build.sh       # pin the embedded version string
```

Every run writes `dist/checksums.txt`, the sha256 of each binary. Check it in
`dist/` with `shasum -a 256 -c checksums.txt` or `sha256sum -c checksums.txt`.
With `--archive` the binaries are packed and removed, so unpack the archives
beside it first. Check the embedded version of any binary with `dbdr --version`.

## License

`dbdr` is released under the BSD 3-Clause License. See [LICENSE](LICENSE).
Copyright (c) 2026, Littlebit Labs.

## Releasing

Releases are cut by `.github/workflows/release.yml`. To publish one, tag
a commit that is already on `main` and push the tag:

```sh
git tag -a v0.8.1 -m "v0.8.1: <summary>"
git push origin v0.8.1
```

The workflow then:

1. Rejects the tag unless it is `v<major>.<minor>.<super-minor>`, with
   minor and super-minor between 1 and 99, and it points at a commit on
   `main`.
2. Runs the full CI: vet, unit tests and the integration harness.
3. Runs `scripts/build.sh --archive` with `VERSION` set to the tag, and
   checks that the Linux binary reports that version.
4. Publishes a GitHub Release named after the tag. Its notes are
   generated from the commits since the previous tag. It carries the six
   archives, an SBOM for each (`dbdr_<version>_<os>_<arch>.cdx.json`,
   CycloneDX: every Go module in that binary, and the Go version),
   `checksums.txt` (the binaries inside the archives) and `SHA256SUMS`
   (the archives and the SBOMs).
5. On a public repository, attaches signed build provenance. It proves
   which workflow run and commit produced each file, and it is also in
   the release, as `dbdr_<version>_provenance.sigstore.json`, for a check
   without a network (see [Install](#install)). That file is the one
   `SHA256SUMS` does not cover: it signs `SHA256SUMS`.

   ```sh
   gh attestation verify dbdr_v0.8.1_linux_amd64.tar.gz --repo littlebitlabs/dbdr
   sha256sum -c SHA256SUMS --ignore-missing
   ```

For a dry run, start the workflow by hand from the Actions tab (Release,
then Run workflow) on any branch. It runs the same checks and build and
keeps the files as a workflow artifact for 14 days, but it publishes
nothing.

## Contributing and security

Contributions are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md), and
the [Code of Conduct](CODE_OF_CONDUCT.md). Report security problems
privately, as [SECURITY.md](SECURITY.md) describes, never in a public
issue.
