# 0011 — A native fetch trusts HTTP 200, and retries failures the server reported (design)

See the [research note](0011-native-fetch-trusts-http-200-research.md).
This fix builds on bug 0014's, which writes each range to a spool file
instead of memory; implement 0014 first.

## What ClickHouse gives us

Checked on ClickHouse 26.10.39.10:

- A streaming response carries a header,
  `X-ClickHouse-Exception-Tag: <16 random letters>`. When the query
  fails after the 200, the body ends with the error text followed by
  `<length> <tag>\r\n__exception__\r\n`. The tag is not known to the
  data, so it cannot appear there by accident.
- With `wait_end_of_query=1` the server finishes the query before it
  answers, so a failure arrives as HTTP 500. The server buffered a
  285 MiB result with 39 MiB of memory (35 MiB without the setting), so
  the buffer is on its disk, not in its memory.
- Neither mode sends `Content-Length`.

## Fix, part 1: recognise a failure inside a 200 body

After the body has been written to the spool file, `httpFetchNative`
reads its last 4 KiB.

- If the response had the tag header and the body ends with
  `<tag>\r\n__exception__\r\n`, the fetch failed. The error text is
  taken from the tail and returned as a **server error**.
- This check runs before the transport error is looked at, so a direct
  connection reports the server's message instead of `unexpected EOF`.
- It works through a proxy, because the header and the body both pass
  through.

## Fix, part 2: servers that do not send the tag

If a 200 response has no `X-ClickHouse-Exception-Tag` header, dbdr
cannot tell a failed body from a finished one. It discards that
response, repeats the request with `wait_end_of_query=1`, and uses that
setting for the rest of the run. One line on standard error says so.

The cost is server disk equal to one range. After bug 0014's fix a
range is bounded for most tables; a table that cannot be chunked is
buffered whole on the server. That is documented in Volume II,
Chapter 4.

## Fix, part 3: never retry what the server reported

A new error type, `serverError{Status, Code, Message}`, is returned for
a non-200 status and for an exception found by part 1.
`isRetryableErr` returns false for it before any other test, so the
substring match on `EOF` can no longer catch a server message. A server
error fails the dump at once, with the server's own text.

Network errors are still retried, and each retry now prints a line.

## Considered and rejected

- **Always send `wait_end_of_query=1`.** Simplest, and correct on every
  version, but it makes the server buffer every range to disk and
  delays the first byte, for a problem that part 1 detects at no cost on
  current servers.
- **Compare rows received with `X-ClickHouse-Summary`.** The summary is
  only accurate with `wait_end_of_query=1`, and counting the rows in a
  Native body means decoding every column type.

## Tests

- **Unit** (fake HTTP server):
  - tag header, 200, partial body, exception tail, connection closed
    without the final chunk: one request, error contains the server
    text.
  - the same body with the response ended cleanly: same result.
  - no tag header: the second request carries `wait_end_of_query=1`,
    and so do later ones.
  - HTTP 500 whose text contains `EOF`: one request.
  - a real network error mid-body: retried, and the output holds
    exactly one copy of the data.
- **Integration** (new case `ch-native-failed-read`): the research
  note's `d3u` user, direct and through the fault proxy in HTTP/1.0
  mode. Both must exit non-zero within 2 seconds, print
  `TOO_MANY_ROWS_OR_BYTES`, and leave no archive.
- **By hand:** the two rows of the reproduction table.

## Not covered: this needs your decision

A proxy that cuts a response short **without** an error from
ClickHouse, for example on its own timeout, and then ends the body
cleanly towards dbdr, still produces a short archive that looks
complete. Nothing in the HTTP exchange can reveal it once the proxy has
re-framed the body. Closing this needs the dump to record a row count
per table and the restore to check it, which is the reporter's manifest
request (D6) and is feature work. I propose to ship this fix without
it and say so in Volume II, Chapter 5.

## As implemented (2026-12-24)

- Code: `internal/dumper/clickhouse/native.go` (`httpFetchNative`,
  `exceptionInTail`, `serverError`), `data.go` (`isRetryableErr`).
- The layout of the server's marker was read from a ClickHouse
  26.10.39.10 response. An HTTP/1.0 response carries the tag header too.
- Tests: `clickhouse/native_fetch_test.go`, integration case
  `ch-native-failed-read`.
- **Differs from the design:** the integration case allows 10 seconds,
  not 2, so that a slow host does not fail it. Before the fix the same
  run took 31 seconds; with it, 0.1 to 0.6 seconds were measured.
- **Tested by hand on 2026-12-25** against ClickHouse 24.8.14.39, which
  sends no tag header: dbdr printed its note, switched to
  `wait_end_of_query=1`, failed the limited user's dump at once with the
  server's `TOO_MANY_ROWS_OR_BYTES` (HTTP 500, no archive left), and a
  dump and restore of the same 300,000-row table matched in count and
  checksum. The automated suite covers this with a fake server only.
- **Still open, as the design said:** a proxy that ends a response early
  and cleanly, with no error from ClickHouse, cannot be detected without
  row counts in the archive.
