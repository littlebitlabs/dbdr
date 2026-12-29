# Chapter 6 — The Portable Format

A native dump only makes sense to the engine that wrote it. To go from
ClickHouse to Postgres or back, `dbdr` needs a description of tables
and rows that neither engine owns. That description has two parts. The
schema is in `internal/schema`, and the rows are in
`internal/portable`.

## The schema

```go
type Database struct {
    Name   string
    Tables []Table
}

type Table struct {
    Schema   string   // Postgres schema; empty for ClickHouse
    Name     string
    Columns  []Column
    OrderKey []string
}

type Column struct {
    Name     string
    Type     Type
    Nullable bool
    Default  *Expr
    Comment  string
}

type Type struct {
    Kind      Kind
    Width     int   // bits, for int, uint and float
    Precision int   // decimal
    Scale     int   // decimal
    Elem      *Type // array element
}
```

`Kind` is a closed set of thirteen values: `int`, `uint`, `float`,
`decimal`, `string`, `bytes`, `bool`, `date`, `datetime`, `uuid`,
`inet`, `json` and `array`. Every engine maps its types into this set
on the way out and back from it on the way in. The set is deliberately
small. Every Kind added is one more case that every engine has to
handle in both directions.

A `.dbschema` file is just this structure as JSON. Here is the
`orders` table from Chapter 1, reduced with `jq` to one line per table:

```
$ jq -c '.Tables[] | {Name, OrderKey, cols: [...]}' shop.dbschema
{"Name":"daily_units","OrderKey":["day"],"cols":["day:date","units:uint64"]}
{"Name":"orders","OrderKey":["product_id","order_date","id"],"cols":["id:uint64","order_date:date","product_id:uint32","qty:uint16","customer:string?"]}
{"Name":"products","OrderKey":["id"],"cols":["id:uint32","name:string","price:decimal"]}
```

(`?` marks a nullable column.) Being readable is a feature. You can
check what the program inferred, and if you must, you can edit it
before restoring.

A Postgres partitioned table is carried as one table. The portable
schema has no notion of partitioning, so the parent is read whole and
its partitions are left out of both the schema and the data. Restored,
it is an ordinary table on either engine.

## Mapping types

Each engine has one function for each direction:

| | ClickHouse | Postgres |
|---|---|---|
| native type → `Type` | `ParseCHType` | `ParsePGType` |
| `Type` → native type | `Type.RenderCH` | `Type.RenderPG` |

They are plain functions of strings, and that's why the IR is easy to
test. `schema_test.go` is a list of strings in and results out. A few
mappings reveal the judgment calls behind them:

| Source | Becomes | Why |
|---|---|---|
| CH `Nullable(T)`, `LowCardinality(T)` | `T`, with `Nullable` set or ignored | wrappers, not types |
| CH `Enum8(...)` | `string` | labels survive, codes don't; no portable enum |
| CH `UInt128`, `Int256` | `string`, with a warning | no Kind holds them, and 64 bits would cut them |
| CH `DateTime` | `datetime` of width 32 | whole seconds from 1970 to 2106; `DateTime64(p)` and `timestamp` have width 64 and a precision |
| PG `numeric` with no precision | `decimal` with no precision | `numeric` again in Postgres, `String` in ClickHouse, which has no `Decimal` for it |
| `uint` 8 → PG | `smallint` | 0..255 fits |
| `uint` 16 → PG | `integer` | 0..65535 doesn't fit `smallint` |
| `uint` 32 → PG | `bigint` | doesn't fit `integer` |
| `uint` 64 → PG | `numeric(20,0)` | doesn't fit anything else |
| `json`, `inet` → CH | `String` | the value survives, the type doesn't |

A type that neither parser recognizes becomes `string` with a warning
on standard error, and its values are the server's own text. The dump goes
on. Losing a type is better than losing a column.

Some types cannot be read off the column. Postgres calls an array of
arrays `integer[]` too. So the query that counts a table's rows
(`portableFacts` in `xvalues.go`) also asks for the fewest and most
dimensions of each array column, whether an element is NULL, and the first
and last date. The answers decide the type, and the format version of the
dump.

## Defaults and keys

Two fields carry SQL text rather than data, and both are handled
conservatively.

**`Default` is an `Expr`: the source dialect plus the text exactly as
introspected.** On the way in, `RenderDefault` translates only a short
list of expressions known to mean the same thing everywhere (`now()`,
`current_timestamp`, `true`, `false`, `0`, `1`). Anything else is
dropped with a warning:

```
warning: shop_from_pg.orders: column "id"'s DEFAULT "nextval('orders_id_seq'::regclass)" has no portable equivalent, dropped
```

A default that looks plausible but means something different on the
destination would be much worse than no default. Adding an expression
to the list is a one-line change, but it is a decision. Make it only
when you are sure the expression means the same thing on every engine.

**`OrderKey` is never rendered as a primary key.** A ClickHouse
`ORDER BY` sets the physical sort order. It isn't a uniqueness
constraint, and MergeTree tables routinely hold duplicate keys. So a
Postgres destination gets a plain `CREATE INDEX` on those columns, and
a ClickHouse destination uses them as its `ORDER BY`, in the same
order. A ClickHouse source takes that order from the table's own
sorting key (`orderKeyColumns`), because `system.columns` can only say
*whether* a column is in the key, not where. A table without
one falls back to its first column, because MergeTree requires
something.

## Origin markers

Some types can't survive a round trip on their own. A ClickHouse
`UInt64` becomes `numeric(20,0)` in Postgres. Dump that column again
and nothing in Postgres says it was ever unsigned, so it would come
back as `Decimal(20,0)`. That's numerically right and still the wrong
type.

The fix is in `internal/schema/origin.go`. When a destination creates a
column, it writes the column's original `Type` into the column comment:

```
dbdr:origin={"Kind":"uint","Width":64}
```

When the next dump reads the column, `DecodeComment` looks for the
marker. If it finds one, the marker wins over whatever type the engine
reports:

```go
func DecodeComment(raw string) (userComment string, origin *Type, ok bool) {
    idx := strings.LastIndex(raw, originCommentPrefix)
    if idx == -1 {
        return raw, nil, false
    }
    var t Type
    if err := json.Unmarshal([]byte(raw[idx+len(originCommentPrefix):]), &t); err != nil {
        return raw, nil, false
    }
    return strings.TrimSuffix(raw[:idx], "\n"), &t, true
}
```

Three properties make this safe. A user's own comment is kept, because
the marker is always appended after it on a new line. A marker that
fails to parse (someone edited it) is treated as ordinary comment text,
so nothing breaks. And it is always the *last* marker that counts, so
repeated round trips don't build up a stack of them.

In Chapter 1, `shop.orders` went from ClickHouse to Postgres and was
dumped again. `id` came back as `uint64`.

## The row format

`internal/portable` is a stream of bytes with single-byte markers and
no other framing:

```
stream := table* 0x00
table  := 0x01 name ncols column* row* 0x00
column := name kind width prec scale hasElem [column] nullable
row    := 0x01 value*                    one value per column
value  := 0x00                           NULL
        | 0x01 payload
name, kind := length bytes               length is a uvarint
width, prec, scale, ncols := uvarint
hasElem, nullable := one byte, 0 or 1
```

The payload depends on the column's kind:

| Kind | Payload |
|---|---|
| `int`, `uint` | 8 bytes, big-endian |
| `float` | 8 bytes, the IEEE 754 bits |
| `bool` | 1 byte |
| `datetime` | 8 bytes, nanoseconds since the Unix epoch (an instant); in format version 6, 8 bytes of seconds and 4 of nanoseconds |
| `date` | the same encoding, always at midnight UTC of the calendar date as the source saw it (`toDate`) |
| `string`, `bytes`, `uuid`, `inet`, `json`, `decimal` | uvarint length, then bytes |
| `array` | uvarint count, then each element's payload; in format version 6, each with the NULL marker of a value |

Two choices are worth noting. Every table header carries its own column
types, so a `.dbdata` file can be decoded without its `.dbschema`. And
a `uint64` larger than `math.MaxInt64` is stored through an `int64`
cast. It goes negative in between, but the cast is reversed exactly on
read. `portable_test.go` checks that with `math.MaxUint64`.

A `date` is a calendar date, not an instant, and is stored that way.
Drivers hand dates back in different timezones: clickhouse-go uses the
server's, pgx uses UTC. So the encoder first takes the date as the
source saw it, then stores midnight UTC of that date. Versions before
v0.5.1 stored the instant instead, and every date from a server east of
UTC came back a day early (issue #5). The test for it is in
`date_test.go`.

Nanoseconds in 64 bits reach from 1677 to 2262. Go's `UnixNano` wraps
around outside of that and does not say so, and `9999-12-31` was restored
as `1816-03-29` (bug 0027). `encodeMoment` now compares what it is about to
write with what it was given. A dump that needs more gets format version 6.

Decimals are stored as text, which is the only representation both
`shopspring/decimal` and `pgtype.Numeric` read back without loss.

## Canonical values

Each driver scans values into its own Go types: `uint32`, `int16`,
`pgtype.Numeric`, `*string`, and so on. If the row format had to
understand all of them, it would grow with every driver. Instead, the
dump side converts every value into one of a few *canonical* types
before encoding it. The helpers are in `convert.go`.

| Kind | Canonical Go type |
|---|---|
| any integer | `int64` |
| any float | `float64` |
| `date`, `datetime` | `time.Time`, or `pgtype.InfinityModifier` |
| text-like and decimal | `string` |
| `bool` | `bool` |
| `array` | `[]any`, with `nil` for an element that is NULL |

The load side does the reverse, for the destination's column type as
*rendered*, not as dumped. `pgColumn.value` turns a list of lists into
Postgres's one list with dimensions. `chColumnLoad.value` turns an `int64`
into the `int16` that `batch.Append` wants, and compares every date and
time with the type the destination's column has: the ClickHouse driver cuts
or wraps what does not fit, without an error. Values go straight into the destination's bulk
API, `CopyFrom` or a native batch, without any SQL text. That is why
the portable format is nearly as fast as the native one.

## Adding a Kind

1. Add the constant to `schema.go`.
2. Map it in `ParseCHType`, `ParsePGType`, `RenderCH` and `RenderPG`.
3. Add its encode and decode cases to `portable.go`, and its
   canonical conversion to `convert.go`.
4. Handle it in `chColumnLoad.value` and `pgColumn.value`.
5. Test each step: parse and render cases in `schema_test.go`, a value
   round trip in `portable_test.go`, and a load conversion in each
   backend's `xvalues_test.go`.

Never change an existing kind's payload. Every `.dbdata` file already
written depends on it. If you must, add a new version to `formatver`: the
stream's header carries that number, and a `dbdr` that knows only the
old one refuses the file before it changes anything (Appendix A.10).

## Naming a table

A section, and the file of a large table, is named after the table. For a
dump whose tables are all in `public`, or that comes from ClickHouse, that
is the table's own name. As soon as one table is elsewhere, two tables can
have the same name, so every name gets its schema: `audit.log`,
`public.orders`. A dot inside a name would make that ambiguous, and a
slash cannot be in a file's name, so `%`, `.`, `/` and `\` are escaped as
in a URL. `SectionName` and `ParseSectionName` in `names.go` are the only
code that makes and reads these names, and `VersionFor` decides which kind
a dump gets. The second kind is format version 3: an older `dbdr` would
look for a table called `audit.log` in `public`.

A file of version 1 does not say the schema. `resolverFor`
(`cmd/dbdr/portablefiles.go`) looks it up in the manifest or the
`.dbschema`, and the restore refuses if two tables fit.

## Exercises

**Exercise 6-1.** `.dbdata` streams start with a header that holds a
format version, and `.dbschema` has a `format_version` field
(`internal/formatver`). Read `Reader.Header` in `portable.go`: how does
it tell a stream written before the header existed from one that has
it? Why is the native archive's version in the zip comment and not in
an entry of its own?

**Exercise 6-2.** `OrderKey` follows the key's own order,
`product_id, order_date, id`, and not the table's column order. Read
`orderKeyColumns` in the ClickHouse `xportable.go` and find what it does
for a key like `toStartOfMonth(created_at), id`. Then construct a key
for which it falls back to the `is_in_primary_key` flags, and decide
whether that fallback is right.

**Exercise 6-3.** Add `KindTime` for a time of day with no date.
Postgres has `time`, and ClickHouse has none. What should `RenderCH`
produce, and does the column need an origin marker?

**Exercise 6-4.** Write a small `dbdata-dump` program that prints a
`.dbdata` file as JSON lines, one per row, using only
`internal/portable`. It is the most useful debugging tool this format
doesn't have yet.
