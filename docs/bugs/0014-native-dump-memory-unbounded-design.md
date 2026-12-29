# 0014 — A native dump holds a whole range, or a whole table, in memory (design)

See the [research note](0014-native-dump-memory-unbounded-research.md).

## Fix: spool each range to a file, not to memory

The buffer exists so that a failed attempt leaves nothing in the zip
entry, which cannot be rewound. A file gives the same guarantee without
the memory.

`fetchRangeNative` (both engines):

1. Create a spool file next to the output archive, named
   `.<archive name>.range.tmp`, with `compress.CreatePrivate` (mode
   `0600`, bug 0008).
2. For each attempt, truncate the file and stream the response into it
   with `io.Copy`.
3. On success, copy the file into the zip entry. On Postgres the copy
   skips the 19-byte `COPY` header and the 2-byte trailer, as the code
   does today with slices.
4. Remove the file when the table is done, and on every error path. It
   is recorded with `compress.Created`, so a failed dump removes it
   with everything else (bug 0001).

dbdr's memory is then a few fixed-size copy buffers, whatever the key
type, the number of distinct values or the size of the table.

The spool file sits beside the archive because that directory is
already chosen by the operator to hold the database's contents, and is
on the same filesystem. It holds one range, uncompressed. For a table
that cannot be chunked, that is the whole table. Volume II, Chapter 4
documents both the memory bound and this disk need.

## Left as it is

Text keys still fall back to a single fetch, few distinct values still
give large ranges, and the 256-range cap stays. After this fix those
cost temporary disk and one long query, not memory. Splitting text keys
into ranges is worth doing, but it is new work with its own risks (the
earlier attempt was the regression the fallback replaced), and it is
not needed to bound memory. I suggest it as a feature after these bugs.

## Considered and rejected

- **Stream straight into the zip entry and restart the table on
  failure.** A zip entry cannot be discarded once written to, so the
  whole archive would have to be rewritten.
- **Compress the spool file.** Halves the disk, costs CPU twice (the
  zip entry compresses again), on hosts as small as 2 vCPU.

## Tests

- **Unit** (fake HTTP server, 200 MiB response):
  - heap growth during the fetch stays under 32 MiB, measured with
    `runtime.ReadMemStats`.
  - first attempt fails mid-body, second succeeds: the entry holds
    exactly one copy and the spool file is gone.
  - every attempt fails: no spool file is left.
  - the spool file's mode is `0600`.
  - Postgres: header and trailer are stripped the same as before, for
    an empty range, a one-row range and a large one.
- **Integration** (new case `ch-native-memory`): the research note's
  three tables. Peak memory of the dbdr process, by `/usr/bin/time`,
  must be under 128 MiB for every row of the reproduction table, and
  the restored counts must match.
- **By hand:** the reproduction table.

## Not covered

- The unit test bounds Go heap, not total process memory. The
  integration case measures the process, but `/usr/bin/time` reports
  peak memory differently on macOS and Linux, so the script handles
  both.
- The reporter's acceptance figure is a 10 GB table under 256 MB. The
  integration case uses 285 MiB tables to keep the suite short. One
  10 GB run by hand before release is the check for the full figure.

## As implemented (2026-12-24)

- Code: `internal/compress/spool.go`, `fetchRangeNative` in both
  `native.go` files (`spoolRange` on Postgres).
- **Differs from the design:** one spool file is created per dump and
  emptied between ranges, not one per table, and a deferred `Close` in
  `DumpNative` removes it, not `compress.Created`. The effect is the
  same: it is gone on every way out of the dump.
- Measured: 19 MiB peak for a dump of 478 MiB (integration case
  `ch-native-memory`), against 917 to 1,044 MiB before.
- **The 10 GB run, done by hand on 2026-12-25** (ClickHouse 26.10 in a
  2 CPU, 4 GiB VM): a 10,000,000-row table of 10.6 GB in Native format,
  keyed by a text column with 20 distinct values, so fetched as one
  range. dbdr peaked at 19 MiB of memory; the spool file grew to
  10.6 GB beside the archive and was removed; the dump took 30 seconds.
  Restored into a second database, count and checksum matched the
  source.
