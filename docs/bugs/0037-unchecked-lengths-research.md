# 0037 — A damaged or crafted dump file can crash a restore, or take all memory (research)

Found on 2026-12-30 while a dependency update was reviewed, and reproduced that
day on `229259c` (v0.25.3). The fix is proposed in the
[0037 design](0037-unchecked-lengths-design.md).

## Symptom

A file of 14 bytes ends `dbdr restore` before it connects:

```
panic: runtime error: makeslice: len out of range
```

The exit status is 2. That is Go's own for a crash, and dbdr's for a wrong command
line, so a script is told the wrong thing. A file that cannot be read should end
with exit status 6 and its name.

## Cause

### A. Portable data (`.dbdata`): lengths are taken as the file states them

`internal/portable/portable.go` reads a length and makes room for it before it has
read anything of that length:

| Place | What is stated | Stated 2^62 | Stated 2^33 (8 GiB) |
|---|---|---|---|
| `readString`, line 421: the name of the writer | bytes | panic | 10-byte file, 8 GiB asked for |
| `readString`: names of tables, columns and types | bytes | panic | 19-byte file, 8 GiB |
| `readString`: a value | bytes | panic | 38-byte file, 8 GiB |
| `nextTable`, line 250: columns of a table | 104 bytes each | panic | 21-byte file, 832 GiB |
| `decodeArray`, line 693: elements of an array | 16 bytes each | panic | 47-byte file, 128 GiB |

In the second case the test machine (macOS) granted the memory, because nothing used
it, and the end of the file was then reported as it should be. A machine or a
container with a memory limit can end the program instead.

`readColumn` (line 339) reads the type of an array's elements by calling itself, to
any depth. A file of 54 MB with 6 million levels ends with `fatal error: stack
overflow`. That cannot be caught in Go.

### B. Native increments: `increment.json` has no size limit

`increment.Read` (`internal/increment/increment.go`, line 49) decodes the entry to
its end. The entry is compressed: an archive of 404 KiB held one of 400 MiB, and
reading it took 2 GiB of memory. It is read before the restore connects.

### C. `columns.json` has a limit, and a wrong message

`nativeColumnsFromZip` (`cmd/dbdr/restore.go`, line 1313) stops after 64 MiB. An
entry that is longer is reported as `unexpected EOF`, as if the archive were cut
short. The dump does not look at the size when it writes the entry.

## When it happens in a restore

- **The header of a `.dbdata` file, and `increment.json`:** before dbdr connects.
- **The main `.dbdata` file, with its small tables:** it is read through once before any
  row is loaded, unless `--append` is given. The destination stays as it was. Tried on
  PostgreSQL 17.10 and ClickHouse 26.10.40.7.
- **A large table, which has a file of its own:** only the start of that file is read in
  advance, so the crash comes in the middle of the load. Tried with a file whose length
  goes wrong after 1.5 million rows. The tables loaded before it are kept on both. Of the
  table itself, PostgreSQL keeps nothing, because its load is one statement. ClickHouse
  kept the 1.5 million rows, and a view on the table had passed them on.

There is no message about what is there by then. A repeated load is refused, because
tables hold rows.

## Not affected

- The list of large objects: its lines have a limit (bug 0033).
- The header of an encrypted file: it has a limit. The content of an encrypted file
  is checked from start to end before it is used, so only someone who can encrypt to
  the same key can put such a length there.
- `.sql`, `.dbschema`, manifests and `--resume` files are read as a whole. They are
  not compressed inside, so they take memory in proportion to the size that one sees.
- `dbdr verify` without a server reads sizes and checksums only.

## Severity

Low. No data is disclosed or changed by it, and no code runs. It needs a file that is
damaged, or made by somebody else; whoever can give one a dump to restore can put any
rows into it as well. Damage does happen, though, and then the message says nothing
about the file.

Way out: check a file with `dbdr verify <manifest>` before the restore. It finds
damage, but not a file whose manifest was made to fit.
