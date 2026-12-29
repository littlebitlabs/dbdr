# 0027 — The portable format changes values without a word (research)

Found on 2026-12-29 during [0026](0026-silent-omissions-research.md), and
reproduced the same day with dbdr built from `8cde15d` against ClickHouse
26.10.40.7 and PostgreSQL 17.10. Line numbers are of that commit. No issue is
open yet. The fix is proposed in the [0027 design](0027-portable-values-design.md).

## Symptom

A portable dump and its restore both exit 0, and values are different
afterwards. PostgreSQL `9999-12-31`, a common way to say "no end", becomes
`1816-03-29`.

## Runs

One table for each type, 35 from PostgreSQL and 38 from ClickHouse, restored
into both engines. These were changed, with exit 0 and no warning:

| Source | Value | In PostgreSQL | In ClickHouse |
|---|---|---|---|
| PG `date` | `9999-12-31` | **`1816-03-29`** | **`1995-09-04`** |
| | `2200-01-01` | correct | **`2020-07-27`** |
| | `1960-05-06` | correct | **`2139-10-11`** |
| | `1600-05-06` | **`2184-11-23`** | **`2005-06-19`** |
| PG `timestamp` | `9999-12-31 23:59:59` | **`1816-03-30 05:56:07.066277`** | **`2088-06-11 18:52:39`** |
| | `1960-05-06 01:02:03` | correct | **`2096-06-11 07:30:19`** |
| | `2026-01-02 03:04:05.678901` | correct | **`03:04:05`** |
| CH `Date32` | `2299-12-31` | **`1715-06-12`** | **`2074-04-23`** |
| | `1925-05-06` | correct | **`2104-10-10`** |
| CH `DateTime64(3)` | `2299-12-31 01:02:03.004` | **`1715-06-12 01:27:29.294448`** | **`1987-08-25 14:24:01`** |
| | `2026-01-02 03:04:05.678` | correct | **`03:04:05`** |
| CH `DateTime64(9)` | `…05.123456789` | `…05.123456` | **`03:04:05`** |
| PG `int[]`, `text[]` | `{{1,2},{3,4}}` | **`{1,2,3,4}`** | **`[1,2,3,4]`** |
| PG `int[]` | `[0:1]={7,8}` | `{7,8}`, numbered from 1 | `[7,8]` |
| CH `IPv6` | `::ffff:1.2.3.4` | **`1.2.3.4/32`** | **`1.2.3.4`** |
| PG `jsonb` | `"x"` | the restore fails | **`x`**, no longer JSON |

The last row is part of [0028](0028-unrestorable-dumps-research.md).

**Not affected:** integers of every width, `UInt64` above 2^63, floats with
NaN, decimals of 38 and 76 digits, `UUID`, `bool`, `Enum`, `inet` from
PostgreSQL, `FixedString` and binary `String` into ClickHouse, text with
special characters. Types without an equivalent become text with a warning.

**A change of type, documented and not of value:** `timestamptz` becomes
`timestamp`, in UTC; `character(5)` becomes `text`, with its padding.

## Root causes

1. **Dates and times are nanoseconds in 64 bits**
   (`internal/portable/convert.go:92` and `:111`). That holds 1677-09-21 to
   2262-04-11. Go's `UnixNano` wraps around outside it and gives no error.
2. **The ClickHouse column is too narrow** (`internal/schema/clickhouse.go`,
   `RenderCH`): always `Date`, 1970 to 2149, and `DateTime`, 1970 to 2106 in
   whole seconds. The precision of `DateTime64(p)` is not recorded (`:33`).
   The driver cuts and wraps what does not fit and gives no error.
3. **Arrays:** PostgreSQL gives `integer[]` as the type whatever the number
   of dimensions, and pgx returns the elements of all of them in one list.
4. **IPv6:** the kind `inet` does not say which of the two it was, and Go
   prints a mapped address in the IPv4 form.

## What the driver can do

Tried with the versions in `go.mod`:

- `Date32` takes any date from 0000-01-01 to 9999-12-31 on 26.10.
- `DateTime64` wraps outside 1677 to 2262 for a `time.Time`, a string and an
  integer. The server itself holds `9999-12-31 23:59:59`. So **dbdr cannot
  send such a timestamp to ClickHouse as a value today.** For the same reason
  one read from ClickHouse is not to be trusted.
- pgx writes `pgtype.Array` with its dimensions and NULL elements, and reads
  dimensions and lower bounds.

## Severity

**High.** The values look like dates, so nothing fails. A dump with a date
outside 1677 to 2262 is wrong itself and cannot be repaired. In the other
cases the dump is right, and only the restore into ClickHouse is wrong.
`dbdr verify` compares counts only between engines and does not notice.

All releases with the format, since v0.3.0, by the code; only `8cde15d` was
run.

## What a user can do now

- Same engine: `--format=native`.
- Find what is affected at the source: `SELECT count(*) FROM t WHERE d <
  '1678-01-01' OR d > '2262-04-11'`, and `array_ndims(a) > 1`.
- Into ClickHouse: create the table by hand with `Date32` and
  `DateTime64(6)` columns, and restore with `--data` alone. That works for
  1900 to 2262 with an existing dump, since it holds the full value. (Not
  run as a whole; the driver was tried with these types.)
