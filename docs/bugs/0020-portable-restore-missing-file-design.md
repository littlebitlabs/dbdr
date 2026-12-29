# 0020 — A portable restore does not notice a missing data file (design)

Research: [0020 research](0020-portable-restore-missing-file-research.md).
Issue: [#45](https://github.com/littlebitlabs/dbdr/issues/45).
**Approved on 2026-12-29** with the recommended option of each of the
three decisions marked below, and implemented the same day; see "As
implemented" at the end.

## Fix: know which files belong to the dump, and check before connecting

Before it connects to the server, a portable restore works out which
files it should have and stops if one is missing:

```
dbdr: shop_orders.dbdata is missing: shop.dbdata.manifest.json lists it as part of this dump (table orders, 3000 rows). Nothing was changed. Copy the file from where the dump was made, or leave the table out with --exclude-table=orders
```

The exit status is 6 (`archive`), as for a file that is cut short. All
missing files are named in one message. `--dry-run` takes the same path
and fails the same way.

One function replaces the three separate calls of
`discoverPortableDataFiles` (`cmd/dbdr/restore.go:644`, `:716`,
`cmd/dbdr/dryrun.go:212`), so that the check, the load and the dry run
cannot disagree. It uses the best source there is:

1. **The manifest beside the dump.** It lists the files and the tables.
   A table belongs to `<base>_<table>.dbdata` if the manifest lists that
   file, and to the grouped file otherwise. Every such file must exist.
2. **No manifest, but `--schema`.** Every table of the schema must have
   its own file or a section in the grouped file. The dump writes a
   section for an empty table too, so this gives no false alarm for one.
   See decision 1.
3. **Neither.** Nothing says what the dump held, so a gap cannot be
   detected. The restore goes on as today and prints a note: `no manifest
   and no --schema: cannot tell whether every file of this dump is here`.

Details:

- **Which manifest.** `<--data without .enc>.manifest.json`. A run of
  several databases writes one manifest under the run's own name
  (`d.dbdata.manifest.json` for `d_shop.dbdata`), so if the first name
  does not exist, a manifest in the same directory that lists the
  `--data` file is used, and of its tables only those of that database.
- **Table filters.** `--include-table` and `--exclude-table` are applied
  first. The file of a table that is left out may be missing.
- **Encrypted and decrypted files.** Names are compared without `.enc`,
  then looked for with the extension `--data` has. A dump that was
  decrypted with `dbdr decrypt` can still be restored beside its
  manifest.
- **A manifest that cannot be read**, or is of a newer version, ends the
  restore with exit status 6. The message says that moving it away
  restores without this check.
- **Every data file missing.** Now found before the tables are created,
  with exit status 6 and not 1.
- **Cost.** Case 1 reads the manifest and looks up each file. Case 2 reads
  the grouped file once more, locally.

What it does not do:

- It does not check sizes or SHA-256. That reads every file in full and
  is what `dbdr verify` is for; a file cut short already ends a restore.
- It is no protection against someone who can write to the dump's
  directory. The manifest is not signed, so they can edit it to match.
- It does not fix the PostgreSQL naming bug at the end of the research
  note.

## Decisions for the reviewer

**1. No manifest, and a table of the schema has no data.** The file may be
missing, or the data was dumped with `--exclude-table` and the schema
without it. dbdr cannot tell which.

- (a) *Recommended:* refuse, exit 6, and name the tables. Someone who
  means it runs two restores, `--schema` alone and then `--data` alone,
  which already works and which the message says. No new flag. Cost: a
  restore of such a pair in one command, which works today, has to be
  split if there is no manifest.
- (b) Refuse, and add a flag, `--allow-missing-data`, to go on. One
  command stays one command. Cost: one more flag, which can end up in a
  script and hide the next missing file.
- (c) Warn and exit 0. Breaks nobody. Cost: an unattended restore still
  reports success with an empty table, which is this bug.

With a manifest the question does not come up: it says which tables were
left out.

**2. A file that matches by name but is not in the manifest** (left from
an earlier dump, or a neighbour's; today its rows are added).

- (a) *Recommended:* do not load it, and say so on stderr. What is loaded
  is then what the dump holds. Without a manifest but with `--schema`, a
  table that has both its own file and a section in the grouped file is
  refused, because nothing says which one is right.
- (b) Refuse the restore until the file is moved away. Stricter. Cost: a
  directory that is reused for each dump fails on a file that does no
  harm once it is not loaded.
- (c) Leave this for another bug. The fix is smaller. Cost: the restore
  reads the list of files and still loads one that is not on it.

**3. No manifest and no `--schema`.**

- (a) *Recommended:* go on, with the note. Dumps from before v0.14.1 have
  no manifest and must stay restorable.
- (b) Refuse unless `--schema` is given. Cost: breaks the documented
  data-only restore for those dumps.

Considered and not proposed: listing the split files inside the grouped
file. It would cover case 3 for new dumps, but not the loss of the
grouped file itself, and it changes the file format, so older versions of
dbdr could not read new dumps.

## Tests

Written first, and failing before the fix.

Unit tests of the new function, on files in a temporary directory, no
server:

- Manifest: all files there; a table's file missing; the grouped file
  missing; two missing, both named; the missing table left out by
  `--exclude-table`, and by an `--include-table` for another; a file not
  in the manifest; a manifest of two databases, `shop` and `shop_eu`; an
  unreadable manifest; one of a newer version.
- No manifest, with a schema: the same missing files; an empty table that
  is in the grouped file (accepted); a table in both places (refused).
- Neither: the note, and the files found as today.
- Each for plain names and `.enc`, and for a decrypted copy beside a
  manifest that lists `.enc`.

Integration case `portable-missing-file`, on both engines:

- The dump of the research note, with `shop_orders.dbdata` removed, then
  the grouped file: exit 6, the file is named, and the destination
  database was **not** created. Plain and encrypted, with and without
  `--schema`, with and without the manifest (with neither, the note).
- `--dry-run` of the same exits 6.
- The complete dump, and the missing one with `--exclude-table=orders`,
  restore and match the source.
- A second dump into the same path with a larger `--fetch-batch-size`:
  3000 rows, not 6000.

The existing portable cases must pass unchanged.

By a person, against any scratch server, in about five minutes:

1. Dump a small database with `-fmt=portable --only=data
   --fetch-batch-size=1000 --schema-output=...` so that at least one table
   gets its own file.
2. Move that file away and restore. Is the message enough to know what to
   do, without reading the documentation? Does the destination still have
   no new database?
3. Put the file back and restore. Compare the row count.
4. Move the manifest away as well as the file, and repeat step 2.

Not covered by a test: a directory the user may not list, and file
systems that ignore case in names. The first gives the operating system's
error.

## Documentation

- README: "Large tables split into their own file" (what is checked, and
  against what), the manifest section (a restore now reads it; keep it
  with the files), and the exit status table.
- `dbdr restore --help`: the paragraph on several data files.
- Book, Volume I, chapter 7, "Loading portable data".
- Release note: a restore that used to exit 0 can now exit 6, and case 1
  of the decisions, if (a) is chosen.

## As implemented

`locatePortableData` in `cmd/dbdr/portablefiles.go`. It runs once, where
the format versions are checked, and the load, the dry run and `--resume`
use its result. It works the same for `s3://`. Differences from the text
above:

- **Which manifest.** The directory is not listed. A run of several
  databases names its files `<output>_<database>`, so a manifest is also
  looked for under what is left of the `--data` name before each `_`. If
  two fit, the newer one is used: it is of the run that wrote the files
  last. One under a shorter name that cannot be read ends the restore only
  if no other fits.
- **`--data` names the run, not a database** (`d.dbdata` of a run that
  wrote `d_shop.dbdata` and `d_eu.dbdata`): refused, naming the files. It
  used to load the files of all of them into one database.
- **Renamed files.** If the manifest lists a file that no table of the
  dump can have written under this name, the restore is refused. Its own
  files would otherwise all look like leftovers.
- **A table of the manifest that `--schema` does not have** is not
  required, and its own file is not loaded, as before.
- The restore does not check that a table has a section in the grouped
  file when the manifest says that it should; the dump wrote both.
