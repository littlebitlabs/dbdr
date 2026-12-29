# 0024 — A portable restore from `./<file>` loads large tables twice (design)

Research: [0024 research](0024-portable-file-loaded-twice-research.md).
Issue: [#49](https://github.com/littlebitlabs/dbdr/issues/49).
**Approved on 2026-12-29** by three independent reviews: option (a), on the
condition that the search for files is corrected too (part 2 below).

## Fix

1. `portableManifest.check` compares files by their name without the
   directory, not by their path. A file whose name is already in the list
   is not added again.
2. `store.List` reads the directory of `--data` itself and compares names
   with the prefix and the suffix as text, in place of `filepath.Glob`. It
   returns the directory as it was typed. So every file it finds is in that
   directory, which part 1 relies on: with `Glob`, a file of the same name
   in another directory could have been taken instead.

Nothing else changes: the same files are loaded, each once, and messages
keep the path as it was typed.

## Decision for the reviewer

- (a) *Recommended:* compare names, as above. One place, no new rule about
  paths, and it holds for objects in a bucket too.
- (b) Bring `--data` into its shortest form once, when the command line is
  read. Every later comparison is then of one spelling. Cost: messages and
  the `--resume` state show another path than the one typed; a local path
  and `s3://` need different treatment; and a later piece of code that
  builds a path in another way brings the bug back.
- (c) Both. Cost: that of (b), for no case that (a) leaves open.

## Tests

Written first, and failing before the fix.

- Unit: `locatePortableData` returns exactly the two files of the dump, for
  `./`, `//`, `x/../`, a symbolic link, `link/../`, and directories named
  `a[1]` and `b*` beside `a1` and `bb`; plain and encrypted, with and
  without a manifest.
- Integration, in `portable-missing-file`, both engines, plain and
  encrypted: from the dump's directory, `--data=./d.dbdata` alone, and the
  counts are those of the source.
- By a person: `cd` into a dump with a large table, restore with
  `--data=./<file>`, and run `dbdr verify` with a login.

## Documentation

The release note says who is affected and how to check. Nothing else
changes for the reader.
