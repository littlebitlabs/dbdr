# 0037: dumps in S3-compatible object storage

Issue [#37](https://github.com/littlebitlabs/dbdr/issues/37). Decided
beforehand: the official AWS SDK for Go v2, tested against MinIO;
credentials from the environment or a file, never a flag; streaming
multipart upload with bounded local disk.

## Use

Wherever a dump file is named, `s3://<bucket>/<key>` may be given:

| Command | Where |
|---|---|
| dump | `--output`, `--schema-output` (both in one bucket, or both local). An `--output` that ends in `/` is a prefix; the file gets its default name under it |
| `restore` | `--schema`, `--data` |
| `verify`, `decrypt` | the file named |

| Flag | Meaning |
|---|---|
| `--s3-endpoint=URL` | the service, if it is not AWS |
| `--s3-region=NAME` | the region |
| `--s3-path-style=true\|false` | bucket in the path, or in the host name. Default: in the path when an endpoint is set |
| `--s3-allow-http` | accept an `http://` endpoint. Without it one is refused, whether it comes from the flag or the environment |
| `--s3-part-size=SIZE` | dump: size of an upload part. Default: 32 MiB, more if the database's size calls for it |

These flags without an `s3://` path are refused: they would do nothing.

**Credentials** are found by the SDK, in its order: `AWS_ACCESS_KEY_ID`
and the other `AWS_*` variables, the shared credentials file
(`AWS_SHARED_CREDENTIALS_FILE`, `AWS_PROFILE`), a web identity token, the
role of the container or the instance. There is no flag for them. A
credentials file that others can read is refused, as for
`--password-file`. `AWS_CA_BUNDLE`, `AWS_USE_FIPS_ENDPOINT` and
`HTTPS_PROXY` work as the SDK documents them.

A dump needs `s3:PutObject` and `s3:AbortMultipartUpload` and nothing
else, so the backup host can hold a credential that reads no backup.
`s3:DeleteObject` is used only to take back objects when the last step of
a run fails part-way. A restore needs `s3:GetObject` and, for portable
data, `s3:ListBucket`.

## Nothing under the final name until the whole run succeeded

Every file is a multipart upload. S3 shows no object until such an upload
is completed, and dbdr completes none before every file of the run is
whole:

1. Files are uploaded in parts as they are written.
2. When all of them are finished, the uploads are completed.
3. The manifest is written last.

A failure, an interrupt or a SIGTERM before step 2 aborts every upload.
A failure inside step 2 or 3 also deletes what step 2 completed, by its
version if the bucket keeps versions, so that an older backup of the same
name is current again. If the credential may not delete, dbdr says which
objects are left; without a manifest beside them they are not a finished
dump.

`kill -9` or a power cut leaves uploads that were never completed. They
are no objects and no listing of the bucket shows them, but the service
charges for their parts. The documentation tells the operator to set the
bucket's lifecycle rule `AbortIncompleteMultipartUpload`.

## Bounded local disk

SQL and portable files go from the database to S3 through memory: two
parts of a file at most. The native format has a spool file, which holds
a range until it is known to be whole. A range can be a whole table, if
its key cannot be split.

For a dump to S3 the spool therefore has a limit: half of the free space
of the temporary directory (`TMPDIR`), at most 1 GiB. A range that grows
past it is passed on to the upload, except for its last 4 KiB, where a
server reports a failure. From then on that range cannot be retried, and
a lost connection fails the dump. Ranges below the limit are retried as
before. A local dump keeps its unlimited spool.

This spool is always encrypted under a key that is only in memory (the
one `--encrypt-to` uses), because the temporary directory was not chosen
to hold rows.

## Parts

S3 allows 10,000 parts per object. The part size is the same for all
parts of a run, since some services require it. dbdr takes the size of
the tables from the server, allows for four times that, and divides by
10,000; the result is at least 32 MiB. `--s3-part-size` overrides it. An
object that runs out of parts fails with a message that names the flag.

Every part is signed with, and carries, its SHA-256
(`x-amz-checksum-sha256`), so the service refuses a part that changed on
the way. Buckets with Object Lock require such a checksum. For a service
that does not know the header, `AWS_REQUEST_CHECKSUM_CALCULATION=when_required`
leaves it out; the signature still covers the content.

The manifest records the SHA-256 of the bytes that were uploaded,
computed as they passed. A local dump is read back for it; reading an
object back would need the right to read.

## Reading

An object is read in ranges of 8 MiB, with a few held in memory; nothing
is written to disk. Every range names the ETag the object had when it was
opened, so an object that is replaced during a restore ends the restore.
This keeps the rule that what was checked is what is loaded.

## With the other features

- `--encrypt-to`: files are encrypted before they are uploaded. The
  manifest is plain, as in a directory.
- `dbdr verify s3://...manifest.json` reads every object and compares its
  size and SHA-256.
- `--max-rate` limits the exchange with the database only. An upload runs
  no faster than the rows arrive.
- `--dry-run` starts and aborts an upload under the output's name, which
  proves the endpoint, the bucket and the right to write, and leaves
  nothing.

## Security

TLS with a verified certificate unless `--s3-allow-http` (FedRAMP SC-8,
SOC 2 CC6.7). Credentials are never a flag, never printed (IA-5). The
least privilege for a dump cannot read (AC-6). `AWS_USE_FIPS_ENDPOINT`
selects the service's FIPS endpoints (SC-13).

## Alternatives not taken

- **Complete each file as it is finished.** Simpler, but a run of several
  databases that fails would leave some of them.
- **The SDK's transfer manager.** It completes an upload as soon as its
  input ends, and its input would have to be a pipe.
- **A flag for the spool's limit or place.** `TMPDIR` and the free space
  decide both.

## Tests

- Unit, against an S3 server inside the test: parts and their checksums;
  no object before the commit; abort on failure; rollback of a commit
  that fails half-way, with and without versions; a commit whose answer
  was lost; reads across range borders; an object replaced while it is
  read; `http://` refused; a readable credentials file refused; key
  names; the spool passing its limit, with the end of the range intact.
- Integration, `s3-formats` and `s3-failures`, against MinIO built from
  its published source (its container images are no longer offered): every format of both engines dumped,
  verified and restored exactly, plain and encrypted, with `--max-rate`;
  a dump several times larger than its temporary directory's filesystem,
  from a table whose key cannot be split; a dump that is killed, one that
  is interrupted and one whose server fails leave no object, and the last
  two no upload; a credential that can only write takes the dump; wrong
  credentials and a missing bucket fail before any row is read.
- By a person: a dump to a real AWS bucket, with the bucket's page open
  while it runs, then a restore from it. MinIO cannot stand in for AWS's
  own endpoints and roles, and CI has no AWS account: this part is not
  covered by automation.
