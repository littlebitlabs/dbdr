# Encrypting dump output to a public key (issue #28)

Status: implemented in v0.16.1.

## What it must do

- A dump given only public keys leaves no plain dump data on disk at any
  time, including when it fails or is killed.
- The backup host holds nothing that can decrypt a dump.
- A restore with a matching private key is exact.
- A wrong key, or a file that was cut short, reordered or altered, is
  found before anything is loaded or created at the destination.

The format was decided beforehand: envelope encryption with
FIPS-approved algorithms, not `age` (whose X25519 and ChaCha20-Poly1305
are not approved). Only Go's standard library is used.

## Commands and flags

| Command | Flag | Meaning |
|---|---|---|
| dump | `--encrypt-to=<file>` | public key to encrypt to; repeatable. Any one of the matching private keys decrypts |
| `restore`, `verify`, `decrypt` | `--decrypt-key=<file>` | private key file |
| `dbdr decrypt <file>` | `--output`, `-o` | write the plain content to stdout or to a private (`0600`) file |

`dbdr decrypt` exists because `dbdr restore` does not load SQL *data*:
such a dump is replayed with the engine's own client, and needs a way
out of the container (`dbdr decrypt ... | clickhouse client`). It checks
the whole file before it writes the first byte.

Encrypted files get `.enc` after every other extension: `data.zip.enc`,
`schema.sql.enc`, `shop.sql.gz.enc`, `talk.dbschema.enc`,
`talk_orders.dbdata.enc`. Compression happens before encryption. An
`--output` that already ends in `.enc` is accepted. When reading, a file
is recognised by its content, not its name.

## Key files

One key per file, in PEM.

- Public: `PUBLIC KEY` (SPKI) or `RSA PUBLIC KEY` (PKCS #1).
- Private: `PRIVATE KEY` (PKCS #8), `EC PRIVATE KEY` or
  `RSA PRIVATE KEY`. The file must not be readable by group or others,
  the same rule as `--password-file`. It is never a flag value.
- Accepted keys: EC P-256, and RSA of 2048 bits or more. 2048 is the
  smallest size FIPS 186-5 and SP 800-131A allow; the documentation
  recommends P-256 or RSA 3072, because a backup may be kept past 2030,
  the date NIST has given for retiring 112-bit strength.
- A *private* key given to `--encrypt-to` is refused: it would mean that
  the backup host holds what it must not.
- A passphrase-protected private key is refused with a message. The
  standard library cannot read one, and dbdr adds no dependency for it.

Keys are made with `openssl`; dbdr does not generate them.

A key is named by its **key id**: the SHA-256 of its SPKI DER encoding,
in hex. `openssl pkey -pubin -in backup.pub -outform DER | sha256sum`
prints the same value.

## The container, version 1

```
magic          8 bytes   "DBDRENC" 0x01
header length  4 bytes   big endian, at most 1 MiB
header         JSON
chunk 0, chunk 1, ... chunk n
```

The last byte of the magic is the container version. A higher one is
refused.

The header:

```json
{"cipher": "AES-256-GCM",
 "dbdr_version": "v0.16.1",
 "recipients": [
   {"key_id": "...", "alg": "ECDH-P256-HKDF-SHA256-A256GCM", "ephemeral": "...", "wrapped": "..."},
   {"key_id": "...", "alg": "RSA-OAEP-SHA256", "wrapped": "..."}]}
```

**Data key.** Each file has its own random 256-bit key, wrapped once per
recipient:

- RSA: RSA-OAEP with SHA-256 (SP 800-56B), with a fixed label.
- EC: a fresh ephemeral P-256 key per recipient and file, ECDH with the
  recipient's key (SP 800-56A), HKDF-SHA256 over the shared secret with
  both public keys in its info (SP 800-56C), and AES-256-GCM with the
  derived key over the data key.

**Chunks.** The plain content is cut into chunks of 64 KiB. Each is
sealed with AES-256-GCM under the data key: a random 96-bit nonce, the
ciphertext, the 128-bit tag. The nonce is made inside Go's cryptographic
module (`cipher.NewGCMWithRandomNonce`), the construction SP 800-38D
section 8.2.2 describes, whose limit of 2^32 seals per key is 256 TiB per
file and is enforced.

The additional data of every chunk is: the SHA-256 of everything before
chunk 0, the chunk's number, and one byte that is 1 for the last chunk
and 0 for every other. So:

| Change to the file | Why it is found |
|---|---|
| a byte flipped anywhere | the tag of its chunk fails; for the header, every tag |
| chunks reordered, repeated or removed | the number in the additional data is wrong |
| cut short, also exactly between two chunks | the chunk now last was not sealed as the last one |
| data appended | the chunk that was last no longer is |
| chunks of another file spliced in | another data key, another header hash |

There is always a last chunk; it is empty only if the content is.
Because every chunk has the same size, any position can be read without
reading what is before it, which the zip archive of a native dump needs.

**FIPS.** Every algorithm above is approved, and the code runs with
`GODEBUG=fips140=only`, where Go refuses any other; CI runs the
package's tests that way. That is a statement about algorithms. dbdr is
not itself a validated module.

## No plain data on disk

What a dump writes, and what becomes of each when `--encrypt-to` is
given:

| File | Encrypted run |
|---|---|
| output files (`.sql`, `.zip`, `.dbschema`, `.dbdata`, compressed or not) | sealed in memory, chunk by chunk, before the first write to the file |
| `--schema-output` file | the same |
| spool file of a native dump | sealed the same way, under a random key that is only ever in memory and is replaced for every range |
| manifest | plain, see below |
| `--result-json` | plain, see below |

At most one chunk is in memory in the clear per open file. Encryption is
not a second pass, so there is no moment at which a plain file waits to
be encrypted, and nothing to clean up for safety's sake: after
`kill -9` or a power cut, what stays behind is an encrypted file with no
last chunk, which will not open, and a spool file whose key is gone.
After an ordinary failure both are removed, as before.

Not covered: memory that the operating system swaps out or writes to a
core dump. Encrypt swap on the backup host.

## The manifest stays readable

A backup host must be able to run `dbdr verify` without a key, so the
manifest is plain JSON. The size and SHA-256 it records are those of the
encrypted files. It reveals: database and table names, row counts, data
sizes and durations, the names of what was left out, the engine and its
version, when the dump was taken, and the key ids it is encrypted to. It
holds no row and no column value. Where names or counts are themselves
sensitive, protect the manifest accordingly.

One field would reveal more. `--manifest-checksums` records a checksum
of each table's content, which lets a reader test a guess at a small
table and see whether two dumps hold the same rows. In an encrypted dump
these checksums are therefore **sealed**: the manifest carries them
inside one container to the same keys (`sealed_checksums`), and the
plain fields, in the manifest and in the JSON result, are left out.
`dbdr verify` compares them when given `--decrypt-key`, and says so when
it cannot.

The manifest version stays 1: a dbdr that does not know the new fields
checks the files correctly.

## Restore

1. Every file the restore will read is opened, its data key unwrapped,
   and **every chunk authenticated from first to last**, before the
   server is connected to. Any failure ends the run there.
2. The files stay open and are decrypted again, in memory, as they are
   loaded. Each chunk is authenticated again then, so a change made
   between the two passes cannot load altered data.

The cost is one more read of the files. That is what "fails before
anything is loaded" takes with a dump larger than memory, without
writing its plain content to disk.

A plain file is refused when `--decrypt-key` is given. Otherwise someone
who can write to the backup store could put a plain file in the place of
an encrypted one and have it loaded.

| Case | Exit status |
|---|---|
| encrypted file, no `--decrypt-key`; unusable key file | 2 usage |
| key is none the file was encrypted to; altered or truncated file; plain file with `--decrypt-key` | 6 archive |

`--dry-run` on a restore does step 1 in full and reports it. On a dump
it loads the public keys and lists their ids.

## Verify

Without a key: files present, sizes and SHA-256, as today. With
`--decrypt-key`: also that this key opens every encrypted file and that
every chunk is authentic, which is the way to prove that a key in
escrow still works, without a database.

## What it does not protect against

Encryption to a public key says nothing about **who** wrote the file.
Anyone with the public key can make a valid encrypted dump and put it in
the place of the real one, and an older dump can be put back in the
place of a newer one. Neither the container nor the manifest is signed.
Control who can write to the backup store, and use its versioning or
object lock. Signing would be a feature of its own.

A file that is missing altogether (one table's `.dbdata.enc` out of a
portable dump) is not an altered file, and `restore` loads what is there,
as it does for a plain dump. `dbdr verify` reports it. Run it before a
restore.

There is no recovery: without a private key the dump is lost. Encrypt to
two keys, one of them kept offline.

## Alternatives not taken

- **Refuse `--manifest-checksums` with encryption.** Simpler, but it
  takes away the strongest check of a restore.
- **Encrypt the whole manifest.** Then the backup host cannot check its
  own files.
- **HPKE (RFC 9180)** for the EC wrap. Its key schedule is not one that
  SP 800-56C describes; direct ECDH with HKDF is.
- **Counter nonces.** Also allowed by SP 800-38D, but Go's FIPS-only
  mode accepts only nonces made inside its module.

## Tests

Unit (`internal/envelope`, `internal/compress`, `cmd/dbdr`): round trip
at sizes around a chunk boundary; random access; several recipients of
both kinds, each key alone; wrong key; a flipped byte at every region of
the file; truncation at every chunk boundary and inside chunks;
reordered, repeated and spliced chunks; appended data; key files that
must be refused; an encrypted spool that never holds the plain bytes; a
dump that fails leaves nothing; an altered file is refused before the
destination is touched.

Integration (`scripts/integration.sh`, case `encrypt`): all three
formats on both engines, dumped with only a public key and restored
exactly, or for SQL data replayed through `dbdr decrypt`; a marker value
is looked for in every file while a dump runs, after it is killed, and
after it succeeds; wrong key and altered files leave the destination
unchanged.

Not testable here: that plain bytes never reach swap, and that a given
build of Go's module is validated.
