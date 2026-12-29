# 0011 — A native fetch trusts HTTP 200, and retries failures the server reported (research)

Reported by a user on 2026-12-24 (their items D3 and D27), from runs
against ClickHouse 26.10.4 with dbdr v0.10.1. Reproduced here on 2026-12-24 with dbdr built from `31d59a8`, against
ClickHouse 26.10.39.10 and PostgreSQL 18.7; see "Reproduction" below.

## Symptom

A query that fails after its first block has been sent still answers
`200 OK`. ClickHouse writes the error text into the body and leaves the
chunked response unterminated:

```
$ curl ... "SELECT * FROM d3.t WHERE id <= 150000 FORMAT Native"
HTTP/1.1 200 OK, 33,096,013 bytes, then
curl: (18) transfer closed with outstanding read data remaining
body ends: Code: 396. DB::Exception: Limit for result exceeded ... (TOO_MANY_ROWS_OR_BYTES)

$ dbdr -un=d3u --tls=disable -db=d3 --only=data -fmt=native --compress=zip -o=data.zip
  d3.t: range 1/3...
  dbdr: database "d3": d3.t: fetch range (attempt 6/6): unexpected EOF     (exit status 1, no data.zip)
```

On a direct connection the dump fails, which is correct, but only after
six attempts and 31 seconds of waiting, and the message is
`unexpected EOF`, not the server's own error.

Through a proxy hop that speaks HTTP/1.0 to ClickHouse, the same dump
**succeeds**: exit status 0 in 0.3 seconds, with an archive whose only
entry holds part of each range followed by the server's error text.

## Root cause

**The status code is the only check.** `httpFetchNative` returns an
error for a non-200 status and otherwise copies the body to the buffer
(`clickhouse/native.go:424-430`). The request does not set
`wait_end_of_query`, so the server commits to 200 before the query has
finished. dbdr is protected only by Go's HTTP client noticing that the
chunked body has no final chunk. Nothing in dbdr checks that the body is
complete: the Native format has no end marker, and no row count is
compared.

**Server-reported failures are retried.** That missing final chunk
surfaces as `io.ErrUnexpectedEOF`, which `isRetryableErr` treats as a
network fault (`clickhouse/data.go:276`). `fetchRangeNative` then
repeats the same query with waits of 1, 2, 4, 8 and 16 seconds
(`clickhouse/native.go:321-338`). The query fails the same way every
time. `isRetryableErr` also matches the bare substring `EOF` anywhere in
an error's text (`data.go:288`), so an HTTP 500 whose message happens to
contain it would be retried too.

## Affected

- Every ClickHouse native dump (`-fmt=native`). On a direct connection
  the effect is a slow failure with an unhelpful message.
- **Behind a proxy, the failure is silent.** Any hop that talks
  HTTP/1.0 to ClickHouse gets a response with no chunking, ended by
  closing the connection, so a failed query and a finished one end the
  same way. nginx does this unless `proxy_http_version 1.1` is set.
  dbdr then sees a complete 200 response and writes the truncated
  range, with the error text after it, into the archive. The reporter
  listed this as possible but not run; it is reproduced below.
- Restore is the only backstop today, and it comes too late: the
  backup was reported good and is found to be unusable when it is
  needed. In the run below the restore did fail, on the error text. A
  Native entry cut in the middle of a block fails with
  `CANNOT_READ_ALL_DATA` (the reporter, run). A body cut on a block
  boundary with no error text, as a proxy timeout would produce, has
  nothing for the restore to trip on.

## Severity

**High.** Behind an HTTP/1.0 hop, a dump that failed on the server
exits 0 and leaves an archive that cannot be restored. On a direct
connection the effect is only a 31-second delay per failing range and a
misleading message.

## Note for the design

The reporter found that `wait_end_of_query=1` turns the failure into an
HTTP 500 with the error text, and that `X-ClickHouse-Summary` cannot be
used for a row check because it is sent at the start and showed
`result_rows: 0`. `wait_end_of_query=1` makes the server buffer the
whole response before it answers, which moves memory and disk load onto
the server. That interacts with bug 0014 and should be weighed there.

## Reproduction

`d3.t` holds 300,000 rows of about 950 bytes. User `d3u` has
`max_result_rows=40000, result_overflow_mode='throw',
max_block_size=1000`, so every range query fails partway.

| Path to ClickHouse | dbdr exit status | Time | Archive |
|---|---|---|---|
| Direct | 1, `fetch range (attempt 6/6): unexpected EOF` | 31.4 s | none |
| Through a proxy that rewrites the request line to `HTTP/1.0` | 0 | 0.3 s | `d3/t.native`, 100 MB, ending in `Code: 396 ... (TOO_MANY_ROWS_OR_BYTES)` |

Restoring that archive failed with `clickhouse http 400 ... While
executing Native` and loaded 0 rows.

With `wait_end_of_query=1` added to the URL, the same query by `curl`
answered `HTTP 500` with a 173-byte body, as the reporter found.
