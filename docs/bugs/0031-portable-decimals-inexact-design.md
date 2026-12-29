# 0031 — A portable dump of PostgreSQL changes decimals of 20 digits and more (design)

See the [research note](0031-portable-decimals-inexact-research.md).
Issue: [#52](https://github.com/littlebitlabs/dbdr/issues/52).

## Fix

`formatNumeric` places the decimal point among the digits instead of dividing
(`decimal.NewFromBigInt(n.Int, n.Exp)`, from the library that the ClickHouse
side uses). `Infinity` is written as such. The file format does not change, and
older versions read the new dumps.

There is no other choice to make: a decimal has an exact form as text.

## Tests

- Unit: 20,000 random values of up to 75 digits and 39 decimal places, compared
  as fractions; `NaN`, both infinities, a value with trailing zeros left out.
- Integration case `pg-decimals`: 4,000 rows of `numeric(24,4)`,
  `numeric(38,24)` and `numeric(38,0)`, positive and negative, into PostgreSQL
  and ClickHouse. The text of every value must be that of the source.

## Release note

Who is affected, and to take a new dump.
