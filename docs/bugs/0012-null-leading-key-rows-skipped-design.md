# 0012 — Chunked dumps skip rows whose leading key is NULL (design)

See the [research note](0012-null-leading-key-rows-skipped-research.md).

## Fix: one more fetch for the rows no range can match

A row is skipped when its key does not compare with the boundaries.
Those are exactly the rows whose key is not equal to itself: NULL on
both engines, and NaN on ClickHouse. The fix adds one fetch for them
after the ranges.

**Range paths** (native and portable, both engines).
`buildRangePredicates` appends one predicate to the list it returns,
whenever it returns ranges at all:

| Engine | Last predicate |
|---|---|
| ClickHouse | `NOT ifNull(<key> = <key>, 0)` |
| Postgres | `<key> IS NULL` |

The four call sites loop over the list as they do today, so they need
no change. The existing ranges are untouched, which keeps their use of
the primary index. On Postgres, NaN sorts above every other value and
is already in the last range.

**ClickHouse SQL format** (`buildChunkQuery`, the cursor path). Here
any key column can break the comparison, not only the first.

- Every chunk query gains the condition
  `ifNull((<keys>) >= (<keys>), 0)`, so the cursor only ever walks rows
  whose whole key is comparable. Without this the first chunk, which
  has no `WHERE`, would return some of the other rows too.
- After the last chunk, one query fetches the rest:
  `WHERE NOT ifNull((<keys>) >= (<keys>), 0)`.

The extra fetch is not chunked. After bug 0014's fix that costs spool
disk, not memory, on the native path. On the portable and SQL paths
rows are streamed already.

## Considered and rejected

- **`OR <key> IS NULL` on the last range.** Misses NaN, and an `OR`
  across the range can stop the primary index being used for it.
- **Only add the fetch when the key's type allows NULL or NaN.** Saves
  one query per chunked table, at the price of working out the type of
  an arbitrary key expression. The query reads only the key column and
  usually returns nothing.
- **Fail when rows fetched differ from the `count()` taken first.** On
  a live table the two differ for honest reasons.

## Tests

- **Unit:**
  - `buildRangePredicates`, both engines: no boundaries gives one empty
    predicate as before; N boundaries give N+2 predicates, the last
    being the one above.
  - `buildChunkQuery`: first chunk and later chunks carry the
    comparable-key condition; a new `buildLeftoverQuery` returns the
    complement.
- **Integration** (new cases `ch-null-key`, `pg-null-key`): the seven
  rows of the research note's reproduction table. Each must restore
  300,000 rows with 30,000 NULL or NaN keys (3,000 and 300 for the SQL
  format). Counts are compared, not `sum(cityHash64(*))`, which hides
  this loss. One more row checks a second key column that is NULL in
  the SQL format.
- **By hand:** the `d5.t` commands from the research note's Symptom.

## Not covered

Nothing known. A key expression whose value is neither NULL nor NaN but
still does not compare with itself would be missed; I know of no such
type in either engine.

## As implemented (2026-12-24)

- Code: `buildRangePredicates` in both `native.go` files,
  `comparableKeysPredicate` and `writeDataChunked` in
  `clickhouse/data.go`.
- The ClickHouse predicate is written `NOT ifNull((<key>) = (<key>), 0)`,
  with the key in brackets, so that a key that is an expression cannot
  change its meaning.
- Tests: `clickhouse/native_test.go`, `clickhouse/data_test.go`,
  `postgres/native_test.go`, integration cases `ch-null-key` (native,
  portable and SQL, with a NULL in a second key column) and
  `pg-null-key` (native and portable).
