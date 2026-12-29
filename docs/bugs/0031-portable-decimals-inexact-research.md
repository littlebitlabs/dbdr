# 0031 — A portable dump of PostgreSQL changes decimals of 20 digits and more (research)

Issue: [#52](https://github.com/littlebitlabs/dbdr/issues/52). Found on
2026-12-29 by two independent reviews of another design. Line numbers are of
`8cde15d`.

## Symptom

A `numeric` value with a fraction comes out of a portable dump with other last
digits, and the dump and the restore exit 0. Random values, put through the
conversion:

| Digits, decimal places | Changed |
|---|---|
| 19, 4 | none |
| 20, 4 | 2,546 of 20,000 (`...603433.1032` became `...603433.1031`) |
| 38, 24 | all |

`1.000000000000000000000000000001` becomes `1.00000000000000012085...`.

## Root cause

`formatNumeric` (`internal/portable/convert.go:167`) has the value as an
integer and a power of ten, and divides the two as `big.Float`. Its precision
is that of the integer, at least 64 bits, and a power of ten is not exact in
it from 10^28 on; the quotient is rounded in any case.

`Infinity` has no integer part and becomes `0`. No dump can hold that today:
only `numeric` without a precision allows it, and a portable dump refuses such
a column.

## Affected

- Every version with `--format=portable`, PostgreSQL as the source, `numeric`
  with decimal places and 20 digits or more in the value. Whole numbers are
  right, except those over 64 bits that end in zeros, which were at risk too.
- Not affected: `--format=native`, and ClickHouse as the source.
- The wrong value is in the dump. A newer version cannot correct it.

Severity: **high**. Amounts change without a word.
