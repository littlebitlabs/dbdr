# 0037 — A damaged or crafted dump file can crash a restore, or take all memory (design)

Research: [0037 research](0037-unchecked-lengths-research.md).
**Approved** by the owner of the project on 2026-12-30, with 1 (a), 2 (a) and 3 (a).
Implemented in v0.25.4; the last section has the results.

## Rule

Memory grows with what has been read from the file, not with what the file says. What
cannot be right is refused with exit status 6, the name of the file, and what is wrong
with it.

## Fix

### A. Portable data

1. **Values and arrays** get their memory in steps. A string is read in pieces: room
   for 1 MiB at first, then as much as has arrived. An array grows element by element.
   A stated length that the file does not have ends as `the file ends too early`,
   after at most 1 MiB more than the file holds. No value that an earlier dbdr wrote is
   refused, however long it is.
2. **Names** (of the writer, tables, columns and types) are at most 64 KiB. PostgreSQL
   allows 63 bytes; ClickHouse is limited by the file system or by its own setting.
3. **Columns of a table** are read one by one, without room made in advance. There is
   no limit of their number.
4. **Array types** are at most 64 levels deep.
5. The writer keeps to 2 and 4, so that a dump that could not be read fails when it is
   made. That is exit status 1 with the name of the table.

### B and C. `increment.json` and `columns.json`

6. Both are read by one function with one limit, 64 MiB, as `columns.json` has now. A
   longer one is refused with a message that says so.
7. The dump counts what it writes, and fails at the same limit. An increment then says
   to take a full dump. One million replaced partitions take 34 MiB.

## Decisions

**1. A limit for one value?**
(a) *None; memory grows with the file.* **Recommended.** No old dump is refused.
PostgreSQL's own limit of 1 GiB is kept by the driver since v0.25.2.
(b) 1 GiB. A crafted file that is really that long takes less memory. A ClickHouse
dump with a longer string could no longer be restored.

**2. The limit of the two entries**
(a) *64 MiB.* **Recommended.** It is what `columns.json` has. Decoding takes about five
times as much memory, some 330 MiB.
(b) 256 MiB. It would allow about 7 million partitions, and take some 1.3 GiB.

**3. A net for what is left**
(a) *None.* **Recommended.** A panic that is a fault of dbdr should stay visible with
its trace.
(b) Turn any panic while a file is read into exit status 6. It would also hide our own
faults, and does not work for a stack overflow.

## What changes for users

The dump format stays as it is, and so do all dumps that can be restored today, unless
a name is longer than 64 KiB, an array has more than 64 levels, or an increment lists
more than 64 MiB. Exit status 6 takes the place of a crash with 2.

## Tests

Written first; each fails on `229259c`.

- Unit, `internal/portable`: every row of the research note's table with 2^62 and 2^33,
  the depth, and a file cut at every byte. Each must return an error of the class
  `archive`, and may ask for no more than 4 MiB.
- Unit: strings of 0, 1 MiB - 1, 1 MiB, 1 MiB + 1 and 5 MiB, and an array of 100,000
  elements, come back as they were written.
- Unit: the writer refuses a name and a depth beyond the limits; both entries just below
  and just above theirs, for the reader and for the dump.
- Fuzz test of the reader (`FuzzReader`): no input may panic. Its seeds run with the
  ordinary tests.
- Integration, a new case `damaged-files`: a crafted `.dbdata` file, alone and as the
  file of a large table, and an increment with an entry that is too long. Each ends with
  exit status 6 and the name of the file, on PostgreSQL and on ClickHouse.
- Speed: the time to restore a portable dump of 1 million rows, before and after. More
  than 3 percent slower would come back for a decision.
- By hand: `dbdr restore -d=<a file cut in the middle>` says what is wrong in words that
  a user understands.

Nothing here is untestable. No API changes, so there is no Postman collection.

## Release

With the next batch, not on its own.

## Results

- All tests of the plan are there. Each failed before the fix, except the one that long
  values come back unchanged, which holds before and after.
- `FuzzReader` ran 1.2 million inputs without a panic.
- Speed, 1 million rows, median of 7 restores: ClickHouse 1.68 s before and 1.70 s after
  (+1.4 percent), PostgreSQL 0.62 s and 0.63 s (+0.5 percent).
- A file that is damaged in the middle of a large table still leaves the ClickHouse batches
  that came before it, as any load that fails does. The error names the file.
