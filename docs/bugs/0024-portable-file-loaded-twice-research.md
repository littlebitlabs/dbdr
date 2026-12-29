# 0024 — A portable restore from `./<file>` loads large tables twice (research)

Issue: [#49](https://github.com/littlebitlabs/dbdr/issues/49). Found on
2026-12-29, when the integration case `dry-run` was run on macOS, whose
`$TMPDIR` ends in a slash. Reproduced the same day with v0.21.1 against
PostgreSQL 17.10. Line numbers are of `4ef61b7`.

## Symptom

`dbdr restore --data=./d.dbdata`, without `--schema`, loads each table that
has a file of its own twice and exits 0. If the table has a primary key,
PostgreSQL refuses the second load; without one, and in ClickHouse,
nothing does. The log names the file twice, in two spellings, and the
table's `rows` in `--result-json` are twice those of the manifest.

## Root cause

- `discoverPortableDataFiles` (`cmd/dbdr/restore.go`) finds the tables'
  own files with `store.List`, which is `filepath.Glob` for a local path
  (`internal/store/store.go:147`). `Glob` returns paths in their shortest
  form: `d_big.dbdata` for `./d_*.dbdata`.
- `portableManifest.check` (`cmd/dbdr/portablefiles.go:281`) builds the
  path of each file the manifest needs from the directory as it was typed:
  `./d_big.dbdata`. It looks for that text among the files found
  (`:282`), does not see it, sees that the file exists, and adds it.
- The load goes through the list, and so reads the file twice.

The second half came with the fix for [bug 0020](0020-portable-restore-missing-file-design.md),
in v0.21.1. The tests of that fix used absolute paths in their shortest
form, and the full local run of the integration suite works in `/tmp`,
so neither met such a path.

The same call of `Glob` has a second fault, older than v0.21.1: it reads
the directory as a pattern. For `--data='a[1]/d.dbdata'` it searches `a1/`,
and for `b*/` also `bb/`. Without `--schema`, files of another directory's
dump are found, and without a manifest they are loaded.

## Reproduction

`src` holds `small` (1 row) and `big` (3000 rows, no key), dumped with
`--fetch-batch-size=1000`. Rows in `big` after the restore:

| `--data` | v0.20.2 | v0.21.1 | v0.21.1 with `--schema` |
|---|---|---|---|
| `d.dbdata` | 3000 | 3000 | 3000 |
| `./d.dbdata` | 3000 | **6000** | 3000 |
| `/…/dbl//d.dbdata` | 3000 | **6000** | 3000 |

Every run exited 0.

## Affected

- v0.21.1 only.
- Portable restores of local files without `--schema`, with the manifest
  beside the files, and with `./`, `//` or `..` in `--data`.
- Encrypted dumps too: the comparison is the same.
- Not with `--schema`: then the files are looked for by table, with the
  directory as typed, and both texts are the same.
- Not from `s3://`: an object's name has one spelling.
- Not with `--resume`: the second time, the table is known as finished and
  skipped (from reading the code).
- `--dry-run` counts the table and its size twice, so its check of the free
  disk space can fail for no reason.
- Probably on Windows for every path written with `/`, since `Glob` returns
  `\` (from reading the code; not tried).

## Workaround

Give the path in its shortest form, or give `--schema`. Whoever restored
this way with v0.21.1 can compare the counts with `dbdr verify <manifest>
--username=...` (with `--database` if the database has another name now, and
`--engine` if it is on the other engine), as long as nothing has written to
the tables since. A table with doubled rows is best emptied and loaded
again.

## Severity

High. Rows are doubled without a word, in the latest release, by an
ordinary way to write a path. It needs a release of its own.
