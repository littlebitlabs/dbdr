# Chapter 3 — Protecting Dump Files

A dump file holds the same data as the database, without the database's
access controls. Anyone who can read the file can read every row. This
chapter is about protecting that data in the two places it is exposed:
on disk, and on the network between `dbdr` and the server.

Where it helps, the controls are tied to SOC 2 and FedRAMP (NIST
800-53). Those are the references to use when a policy decision needs a
defensible basis. `dbdr` alone doesn't make anything compliant. The
point is to show what the tool does by default, and what the
*operator* still has to provide.

## What dbdr does and doesn't do

| Concern | What dbdr does | What you must do |
|---|---|---|
| Password on the command line | never accepted; read from `DBDR_PASSWORD`, a prompt, or stdin | supply it from a secret store |
| File permissions | creates every file **`0600`, owner only**, whatever the umask | nothing; share a file deliberately if you must |
| Encryption in transit | **TLS by default** (`--tls=verify-full`), with the certificate verified, on every engine and command | give it the CA (`--tls-ca`) if the server's certificate isn't publicly trusted |
| Plain text | only with `--tls=disable`, and with a warning every time | never across a network you don't control |
| Encryption at rest | with **`--encrypt-to`**, every file is encrypted to a public key as it is written; without it, none (`--compress` doesn't encrypt) | give it a public key, and keep the private one off the backup host |
| A failed dump | removes everything it created | check the exit status |
| A dump in a bucket (`s3://`) | TLS, a SHA-256 checksum on every part, and no object until the whole dump is finished | keep the bucket private, with versioning or Object Lock; use a credential that can only add objects ([Chapter 2](02-least-privilege.md)); encrypt the dump with `--encrypt-to` |
| `DROP` statements | never, unless `--add-drop-statement` | leave it off |

Versions before v0.6.1 sent ClickHouse traffic in plain text, with the
password in an HTTP Basic auth header on every native data request.
They used Postgres's `sslmode=prefer`, which falls back to plain text
silently, and created files world-readable. Those were issues #6, #7
and #8. If you run an older version, upgrade, or apply the network
workarounds at the end of this chapter.

## In transit

By default every connection is encrypted, and the server must present a
certificate that chains to a trusted CA and names the host you
connected to (FedRAMP SC-8, SC-8(1); SOC 2 CC6.7):

```bash
# A certificate from a public CA, or one your system already trusts
dbdr -db=shop -un=dumper -hn=ch.example.com --only=schema -o=schema.sql

# A certificate signed by an internal CA
dbdr -db=shop -un=dumper -hn=ch.internal --tls-ca=/etc/dbdr/ca.pem --only=schema -o=schema.sql
```

**ClickHouse** must have its secure ports turned on: `tcp_port_secure`
(9440) for the native protocol, and `https_port` (8443) for native
data. Those are the defaults `dbdr` uses when TLS is on. A plain-only
server will refuse, with an error rather than a fallback:

```
dbdr: clickhouse: ping localhost:9440: dial tcp [::1]:9440: connect: connection refused
dbdr: clickhouse: ping localhost:19000: tls: first record does not look like a TLS handshake
```

**Postgres** negotiates TLS on its usual port. Turn on `ssl = on` with a
certificate. To make plain connections impossible on the server side,
too, give the dumping and restoring roles `hostssl` lines in
`pg_hba.conf`, and `hostnossl ... reject`:

```
hostssl    all  dumper  10.0.0.0/8  scram-sha-256
hostnossl  all  dumper  0.0.0.0/0   reject
```

A server without TLS is now an error:

```
dbdr: postgres: connect to database "postgres": ...: tls error: server refused TLS connection
```

**When verification fails**, the message says why. These are from a
test server with its own CA:

```
tls: failed to verify certificate: x509: "localhost" certificate is not trusted      # no --tls-ca
tls: failed to verify certificate: x509: certificate signed by unknown authority     # the wrong CA
tls: failed to verify certificate: x509: certificate is valid for localhost, not wrong.example
```

Don't fix these with `--tls=require`. That mode encrypts but accepts any
certificate, so anyone in the path can pretend to be the server. Pass
the right CA, or `--tls-server-name` when you connect by a name the
certificate doesn't carry (an SSH tunnel to `localhost`, say).

**`--tls=disable`** sends the password and every row in plain text, and
says so:

```
warning: --tls=disable: the password and all data cross the network in plain text
```

Use it only for a server on the same machine or in a test container.

## At rest

**Owner-only files.** Every file `dbdr` writes is mode `0600`, even if
it replaces an existing file that was more open:

```
$ dbdr -db=shop -un=dumper --only=schema -o=s.sql
$ ls -l s.sql
-rw-------  s.sql
```

The backup script in [Chapter 7](07-running-unattended.md) still sets
`umask 077`, which covers the other files it creates: the manifest, the
log and the directories.

**Encryption.** Give the dump a public key, and it writes nothing but
encrypted files (SC-28, SC-28(1), CC6.1). Make the key pair on the
machine that will restore, or wherever you keep such keys, not on the
backup host:

```bash
(umask 077; openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out backup.key)
openssl pkey -in backup.key -pubout -out backup.pub
```

Copy only `backup.pub` to the backup host, and name it in the dump:

```bash
dbdr -db=shop -un=dumper --only=data -fmt=native -o=data.zip \
     --schema-output=schema.sql --encrypt-to=/etc/dbdr/backup.pub
```

This leaves `schema.sql.enc`, `data.zip.enc` and
`data.zip.manifest.json`. A private key in `--encrypt-to` is refused.

Encrypting a finished file with another tool, as this chapter used to
recommend, leaves the plain file on disk for the length of the dump, and
a second copy while it is encrypted. Here each 64 KiB piece is encrypted
in memory before it is written. That holds for the spool file of a
native dump too, whose key exists only in the memory of the running
`dbdr`. If the dump is killed, what stays behind can't be read. The one
place left is memory the operating system writes to disk by itself, so
encrypt swap on the backup host.

To restore, name the private key's file. It must be readable by its
owner only:

```bash
dbdr restore -un=restorer --decrypt-key=backup.key -s=schema.sql.enc -d=data.zip.enc
```

`restore` first reads every encrypted file from start to end and checks
that each piece is authentic and in its place, and that the last one is
there. Only then does it connect. A wrong key or a damaged file is
therefore found while nothing has been changed, and the exit status is 6:

```
dbdr: data.zip.enc: wrong key: the file is encrypted to key 9c1f..., and --decrypt-key is key 41d0...
dbdr: data.zip.enc: the encrypted file was altered: chunk 12 of 81 is not authentic
```

The rows are decrypted in memory as they are loaded. No plain copy is
written on the restoring machine either. `dbdr decrypt` does write one,
or a stream; you need it only for rows dumped as SQL text, which are
replayed with the engine's own client:

```bash
dbdr decrypt --decrypt-key=backup.key shop.sql.gz.enc | gunzip | clickhouse client
```

**Look after the private key.** Without it the backup is gone; there is
no way around that. Encrypt to two keys by giving `--encrypt-to` twice,
keep the second offline, and prove now and then that each still works.
This needs no database:

```bash
dbdr verify data.zip.manifest.json --decrypt-key=offline.key
```

To rotate, start encrypting to the new key, and keep the old private key
for as long as you keep any dump made with it. The manifest lists the ids
of the keys each dump is encrypted to. A key's id is the SHA-256 of its
public half: `openssl pkey -pubin -in backup.pub -outform DER | shasum -a 256`.

**What the manifest still shows.** It stays readable, so that the backup
host can check its own files without a key. It shows the names of
databases and tables, their row counts and sizes, when the dump was
taken, and the server's version. It holds no row. The checksums of
`--manifest-checksums` could confirm a guess at a small table's content,
so in an encrypted dump they are encrypted as well.

**What a public key doesn't prove.** Anyone who has it can make a valid
encrypted file. Encryption hides the rows and shows damage; it doesn't
show who wrote the file, or that it is the latest one. Restrict who can
write to the backup store, and use its versioning or object lock.

**The algorithms** are FIPS-approved: AES-256-GCM for the content, and
RSA-OAEP or ECDH on P-256 for the keys (SC-13). `dbdr` uses Go's
standard library for them. Whether your build counts as *validated*
depends on Go's cryptographic module and on how you run it
(`GODEBUG=fips140=on`), not on `dbdr`. An encrypted volume under the
backup directory is still worth having, and is no substitute: it protects
a stolen disk, not a copied file.

**Integrity.** Each dump's manifest records every file's size and
SHA-256. Check them before restoring; for an encrypted dump they are
those of the encrypted files:

```bash
dbdr verify data.zip.manifest.json
```

This proves the files haven't changed since the backup, as far as you
trust the manifest beside them. It doesn't prove the backup was right.
That is what [Chapter 6](06-proving-a-restore.md) is for.

**Retention and disposal.** Decide how long dumps are kept, delete them
when that time is up, and include every copy: the backup volume, the
laptop someone restored to, and the bucket someone uploaded to.
Production data in a forgotten dump file is a common finding in
audits.

**Keep dumps out of source control.** By default `dbdr` writes to the
current directory. The repository's own `.gitignore` excludes
`*.sql`, `*.gz` and `*.zip` for exactly this reason: real dump files
were once found sitting in a working copy, one `git add -A` away from a
commit.

**Increments of an encrypted Postgres dump** need one more secret,
`--fingerprint-key`. The manifest is not encrypted, and to find what
changed it must say something about what each table held. Under the key,
only its owner can use that: anyone else cannot even test a guess. It is a
file private to its owner, on the backup host, the same for every dump of
a chain:

```sh
(umask 077; openssl rand -hex 32 > /etc/dbdr/fingerprint.key)
```

It decrypts nothing, so losing it costs one full dump. Do not store it with
the dumps.

## Passwords

- Never put the password on a command line. `dbdr` can't accept one
  there anyway, but a wrapper script could still leak it, for example
  as `DBDR_PASSWORD=... dbdr` in a crontab, which other users can read.
- Read it from a file or a secret store at run time. Mount the secret
  in Kubernetes. On a plain host, keep a file with mode `0600` owned by
  the backup user.
- An environment variable is visible to the same user, and to root,
  through `/proc/<pid>/environ` on Linux. That's acceptable for a
  dedicated backup user, and another reason not to run backups as a
  shared account.
- Use different passwords for the dumping and restoring users
  ([Chapter 2](02-least-privilege.md)), and rotate them on the same
  schedule as your other service credentials.

## Older versions, and defence in depth

TLS from `dbdr` protects the connection it makes. You may still want
the network around it to protect against mistakes, or need it when an
older version is all you can run:

1. **Run `dbdr` on the database host**, or on a host on the same
   private segment, and move only the finished, encrypted files.
2. **Tunnel.** Forward the ports over SSH and connect to `localhost`.
   With TLS on, keep verifying, and use `--tls-server-name` to check the
   certificate against the server's real name:

   ```bash
   ssh -N -L 9440:localhost:9440 -L 8443:localhost:8443 db-host &
   dbdr -db=shop -un=dumper -hn=localhost --tls-server-name=ch.internal \
        --tls-ca=/etc/dbdr/ca.pem --only=data -fmt=native -o=data.zip
   ```

## Exercises

**Exercise 3-1.** Run a native ClickHouse dump with `--tls=disable`
while capturing the traffic with `tcpdump -A -i lo port 8123`. Find the
`Authorization:` header and decode it. Repeat it with TLS on port 8443,
and check that the capture shows nothing readable.

**Exercise 3-2.** Give the `dumper` role `hostssl` and
`hostnossl ... reject` lines in a Postgres `pg_hba.conf`. Confirm that
`dbdr` works by default and that `--tls=disable` is now refused by the
server itself.

**Exercise 3-3.** Encrypt a dump to a key, change one byte of
`data.zip.enc` with `dd conv=notrunc`, and restore it with
`--decrypt-key`. What does the message say, and what is at the
destination? Now cut off the last 100 bytes instead.

**Exercise 3-4.** Write the retention rule for your organization's
backups as one sentence, then as a `find` command. Which copies would
the command miss?
