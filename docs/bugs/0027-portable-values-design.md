# 0027 — The portable format changes values without a word (design)

Research: [0027 research](0027-portable-values-research.md).
**Approved on 2026-12-29** by two independent reviews, with option (a) for
every decision and the changes at the end.

## Part 1. The dump

**Dates and times.** In format version **6**, a `date` or `datetime` is
seconds since 1970 in 64 bits, then nanoseconds in 32 bits. Up to version 4 it
is nanoseconds in 64 bits, as now. (5 is proposed in 0026 for native archives
with a dot in a schema's name.)

A dump is version 6 only if a value needs it. The dump counts each table's
rows already; the same query now also returns `min` and `max` of its date and
time columns, and all tables are counted before the first file is opened. For 3
million rows in PostgreSQL that took 56 ms instead of 36.

In ClickHouse a row can be added after the count. A value that does not fit
the version already chosen then ends the dump with an error, instead of
wrapping. `encodeValue` checks this for every value, whatever the engine.

`DateTime64(p)` with `p` up to 6 is selected as `toUnixTimestamp64Micro(..)`,
so that the driver's range does not matter.

**Types.** The type of a column gets three facts, in fields that exist and
that an older dbdr ignores: `Precision` of a `datetime` (0 to 9), `Width` 16
or 32 of a `date`, `Width` 32 or 128 of an `inet`. They need no new version.

**Arrays.** The count query also returns the smallest and largest
`array_ndims`. If all are 2, the type is written as an array of arrays, which
the format can hold already, and the values are read with their dimensions.
Such a dump is version 6 too, since an older dbdr cannot load it into
PostgreSQL. A lower bound other than 1 gives a warning with the column's name.

Version 6 includes version 3: tables are named with their schema.

## Part 2. The restore

- **ClickHouse columns:** `Date32` for a `date` of width 32, `DateTime64(p)`
  for a `datetime` of precision `p` above 0. Otherwise `Date` and `DateTime`.
- **A check before a value is sent.** dbdr reads the types of the
  destination's columns once per table, also for tables made by hand. A date
  or time that the column cannot hold, by range or by fraction, ends the load
  and names table, column, value and the type that would hold it. The range
  of `Date32` is asked of the server.
- **PostgreSQL** holds everything except the 7th to 9th digit of a second:
  one warning per column.
- A mapped `IPv6` address is written `::ffff:1.2.3.4`.

## Old dumps

Versions 0 to 4 are read as now. Values that wrapped in the dump cannot be
recognised. What the file does not say is decided like this:

- From PostgreSQL (every table in the `.dbschema` has a schema): `Date32` and
  `DateTime64(6)`, always right.
- From ClickHouse: see decision 3.

## Decisions for the reviewer

**1. When to write version 6.**

- (a) *Recommended:* if a value needs it, as above. Most dumps stay readable
  by older versions, which is the rule of `formatver`. Cost: the count query
  reads a few columns more.
- (b) If a column's type could need it: every PostgreSQL dump with a date.
  No query. Cost: most PostgreSQL dumps need the new dbdr for nothing.

**2. A timestamp outside 1677 to 2262, into ClickHouse.** The driver cannot
send it. (Dates are not concerned: `Date32` takes them on 26.10.)

- (a) *Recommended:* refuse, with the way out in the message: create the
  column as `String` and restore with `--data` alone. dbdr then writes dates
  and times as text into `String` columns, which it does not do today.
- (b) Write the nearest value that fits and warn with a count. One command.
  Cost: a changed value, said only on the terminal.
- (c) Send such columns as text over HTTP. Complete. Cost: a second way to
  load, for a rare case.

**3. An existing ClickHouse dump, into ClickHouse.** Its `.dbschema` does not
say whether a column was `DateTime` or `DateTime64`.

- (a) *Recommended:* `Date` and `DateTime` as today, and the check of part 2
  stops the load at the first value that does not fit, with advice to create
  the table by hand. Dumps without such values restore as they always have.
- (b) `Date32` and `DateTime64(9)`. Nothing is refused. Cost: every
  plain `DateTime` changes its type.

**4. PostgreSQL arrays with one and with two dimensions in one column.** No
type of either format says that.

- (a) *Recommended:* the dump fails, exit 4, names the column and points to
  `--format=native`.
- (b) Flatten, with a warning. Cost: the values cannot be put back.

## Tests

Written first, and failing before the fix.

Unit:

- Values there and back in version 6 and 1: 0044 BC, 1600, both ends of the
  64-bit range and one nanosecond beyond, 1969 with a fraction, 9999. In
  version 1 the ones outside are an error.
- Which version a dump gets, from given minima, maxima and dimensions.
- A `.dbdata` and a `.dbschema` written by v0.23.1, in `testdata`.
- The check: each destination type at and beyond its limits. Mapped IPv6.

Integration case `portable-values`: every row of the research table, in each
of the four directions, plain and with `--resume`, compared with the source
or refused with the right message. v0.23.1 loads a dump without such values,
and refuses one with them before it creates anything.

By a person: restore a PostgreSQL `date` and `timestamp` of `9999-12-31` into
ClickHouse, and follow the message. Not covered: `Date32` on older servers.

## Documentation

README "Format versions"; book Volume I, A.10 and A.11, and Volume II, chapter
8. Release note: who is affected, how to check, and to take such dumps again.

## Changes the reviews require

- An existing column that only lacks digits of a second: cut them off and
  warn with the number of values. Refuse only what is out of range.
- Old dumps of `DateTime64`: a release note, and a message with the exact
  column type and command.
- `DateTime64(7)` and `(8)` do not go through the driver either: it wraps
  them (tried: 9999 became 1816).
- `infinity` in version 6: PostgreSQL to PostgreSQL works, ClickHouse refuses.
- `--only=schema` asks the same questions about the values as a data dump, so
  that both files agree.
- Arrays of 3 to 6 dimensions are nested too. `array_ndims` of `{}` is NULL.
- New `DateTime64` columns from PostgreSQL get the time zone `'UTC'`.
- `--resume`: the message of `CheckNames` names the new cause.
- Measure `array_ndims` on large arrays.
- Try `INSERT .. SELECT .. FROM input()` for timestamps past 2262.

## As implemented

As designed, with these differences:

- **`input()` does not work.** The driver drops the `SELECT` and inserts into
  the column itself: 9999-12-31 became 1950-04-10. Decision 2 stays at (a).
- **Dates in old dumps are repaired.** The design said that a wrapped value
  cannot be recognised. For a `date` it can: it has a fraction of a second,
  which no date has, and only one multiple of 2^64 nanoseconds brings it to
  midnight. `unwrapDate` does that for every file up to version 4. For a
  timestamp nothing tells.
- The driver stores 1970-01-01 for `0001-01-01`, the zero value of a Go
  `time.Time`. dbdr sends it one nanosecond later.
- An old file cannot always say that it is from PostgreSQL: without
  `--schema`, and if every table is in `public`. A fraction into a `DateTime`
  column is then refused, as for one from ClickHouse, and not cut off.
- `--resume`: a dump that began with version 6 goes on with it. One that
  began with version 1 and now needs 6 is refused, exit 4.
- A type is read from the server for each column, so a column changed from
  `DateTime` to `DateTime64` or `String` is dumped as what it is, whatever its
  origin marker says.

**Cost** in PostgreSQL 17.10, against a plain `count(*)`: the first and last
date and time of 2 million rows, 54 ms instead of 34. `array_ndims` of 2,000
arrays of 10,000 numbers, 71 ms; the search for a NULL in them, 1.2 s, where
reading them takes 0.5 s. So a table that is mostly arrays is read about three
times as long. In PostgreSQL this search is needed: nothing else says whether
an array has a NULL.

**Limits.** A `timestamptz` is restored into PostgreSQL as `timestamp` in UTC,
as before. The time zone of a ClickHouse column is not carried. The bounds of
an array that does not begin at 1 are lost, with a warning.

**Not tested:** `Date32` on servers older than 26.10. Its range is asked for,
and the unit tests cover a server whose range is 1900 to 2299. `--resume` with
a value that is added between the two runs is a unit test only.

**Release note.** Portable dumps by v0.23.1 or earlier hold timestamps outside
1677 to 2262 as other times, and PostgreSQL arrays of arrays as flat ones. To
see whether you have any: `SELECT count(*) FROM t WHERE ts > '2262-04-11' OR ts
< '1677-09-22'` and `SELECT count(*) FROM t WHERE array_ndims(a) > 1`. Take
such dumps again. Old portable dumps of ClickHouse with `DateTime64` columns
stop at the first fraction of a second, where it was cut off before; the
message has the type and the command.
