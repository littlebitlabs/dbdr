# 0030 — An SQL dump of ClickHouse leaves out rows that share a sorting key (design)

See the [research note](0030-sql-dump-skips-duplicate-keys-research.md).
Issue: [#51](https://github.com/littlebitlabs/dbdr/issues/51).

## Fix

The SQL dump cuts a table into the ranges that the native and portable
formats use: quantiles of the leading key column, computed once, and one more
range for rows with a NULL or NaN there. The two sides of a bound are `<=` and
`>` with the same literal, so every row is in exactly one range, whatever the
literal's precision.

- A range goes to the spool file, as in the native format, and into the output
  once it is complete. Memory no longer grows with `--fetch-batch-size`.
- Within a range, rows are still ordered by the sorting key.
- A table whose leading key `quantiles()` does not take (a `String`) is read
  with one query, as the other formats do. It was paged before.
- **The rows are counted.** `count()` with the same condition runs before the
  query. If fewer rows came, it runs again; if the server still has more than
  came, the range is read again, as after a network error. The portable format
  gets the same check.

## Considered

- **`LIMIT n WITH TIES`** keeps the cursor and the paging of `String` keys.
  The cursor's value would still go through Go, and each type can lose
  precision on the way; one such fault is known already.
- **`OFFSET`** has no stable order among equal keys, and is slow.

## Tests

- Unit, with a fake server: one key, 30 rows a key, unique, one row, none; a
  result that ends early is an error and leaves nothing in the output; rows
  deleted meanwhile are not an error.
- Integration case `ch-duplicate-keys`: 11 tables (`Date`, `DateTime64(3)`,
  `DateTime` over the hour that a clock change repeats, `String`,
  `LowCardinality`, an expression, `Nullable`, `Decimal`, a descending key, no
  key) with a batch of 250 rows, in the three formats. Rows, distinct values
  and a checksum must equal the source. For portable the checksum leaves out
  the key: that format cuts fractions of a second, which is another fault.
- By a person: a table with `ORDER BY` one date and 250,000 rows. The manifest
  must say 250,000.

## Release note

On top: who is affected, how to check an existing dump (rows in its manifest
against the source), take a new dump.

## Limits

- A `String` key: one long query, so a network failure costs the whole table.
- The check counts rows. Rows added and deleted at the same moment can hide a
  short result.
