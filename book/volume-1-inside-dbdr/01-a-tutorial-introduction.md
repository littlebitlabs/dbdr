# Chapter 1 — A Tutorial Introduction

The only way to learn a new program is to run it. So before we look at
any code, we will dump a database, restore it somewhere else, and then
do the same thing between two different engines. The rest of the book
explains what happened.

## Getting started

You need Go, a ClickHouse server, and a Postgres server. A container
for each is the easiest way to get them:

```bash
docker run -d --name ch -p 9000:9000 -p 8123:8123 clickhouse/clickhouse-server
docker run -d --name pg -p 5432:5432 -e POSTGRES_PASSWORD=pg postgres
```

Build the program from the root of the repository:

```bash
make build
```

This leaves a binary in `dist/`. For the rest of this chapter we will
call it `dbdr` and assume it is on your `PATH`. Check that it runs:

```
$ dbdr --version
dbdr v0.12.1 (commit f88e304, built 2026-12-25T14:38:10Z, go1.27.5)
```

A binary built by `scripts/build.sh` stamps in the tag, commit and
build time. A plain `go build` in a checkout, or `go install
...@v0.12.1`, has no such stamp and reports what the Go toolchain
recorded instead: the module version, and in a checkout the commit, its
time and `-dirty` if the tree had uncommitted changes. The last field is
the Go release the binary was built with.

Now load the example database. `shop-database.sql`, next to this
chapter, holds the same small bakery twice: once for ClickHouse and
once for Postgres. Load the first half into ClickHouse and the second
half into Postgres.

```bash
clickhouse client --multiquery < shop-clickhouse.sql
psql -U postgres -f shop-postgres.sql
```

The ClickHouse half has four products, 250,000 orders, a table called
`daily_units` that a materialized view keeps up to date, and a plain
view called `big_orders`. Keep those in mind, because each of them will
cause `dbdr` a different kind of trouble.

`dbdr` never takes a password on the command line. It reads one from
the environment, or prompts for it:

```bash
export DBDR_PASSWORD=...
```

It also encrypts every connection by default, and verifies the
server's certificate. The two containers above have no TLS, so every
command in this chapter adds `--tls=disable`, and `dbdr` warns each
time that it's sending everything in plain text. That's fine for
containers on your own machine. Across any network you don't control,
leave TLS on. The README's "Encryption in transit" section explains
`--tls-ca` for servers with their own CA. With `--tls=disable`,
ClickHouse's default ports are the plain ones the containers publish,
9000 and 8123. With TLS they would be 9440 and 8443.

## The first dump

The first thing to find out is what's on the server:

```
$ dbdr list-databases -un=default --tls=disable
warning: --tls=disable: the password and all data cross the network in plain text
connecting to clickhouse at localhost:9000 as "default"...
shop
```

Progress goes to the standard error and the answer goes to the standard
output, so `dbdr list-databases | wc -l` counts databases and nothing
else. `system`, `information_schema` and `default` are left out on
purpose.

Now dump the structure of `shop`, with no data:

```
$ dbdr -db=shop -un=default --only=schema -o=shop_schema.sql --tls=disable
warning: --tls=disable: the password and all data cross the network in plain text
connecting to clickhouse at localhost:9000 as "default"...
dumping database "shop" -> shop_schema.sql... done in 5ms
```

and look at what it wrote:

```sql
-- dbdr: ClickHouse dump of database "shop"
-- generated: 2026-11-27T08:45:41+05:30
-- entities: 5
-- mode: schema-only
-- mode: no DROP statements (see --add-drop-statement in the README).
-- CREATE will fail loudly on any object that already exists at the
-- destination, rather than silently replacing it.

CREATE DATABASE IF NOT EXISTS `shop`;

-- ----------------------------
-- Table: shop.daily_units (SummingMergeTree)
-- ----------------------------
CREATE TABLE shop.daily_units (`day` Date, `units` UInt64) ENGINE = SummingMergeTree ORDER BY day ...

-- ----------------------------
-- Table: shop.orders (MergeTree)
-- ----------------------------
CREATE TABLE shop.orders (`id` UInt64, ...) ENGINE = MergeTree ORDER BY (product_id, order_date, id) ...

-- ----------------------------
-- View: shop.big_orders (View)
-- ----------------------------
CREATE VIEW shop.big_orders (...) AS SELECT * FROM shop.orders WHERE qty >= 10;

-- ----------------------------
-- Materialized View: shop.daily_units_mv (MaterializedView)
-- ----------------------------
CREATE MATERIALIZED VIEW shop.daily_units_mv TO shop.daily_units (...) AS SELECT ...

-- ----------------------------
-- Table: shop.products (MergeTree)
-- ----------------------------
CREATE TABLE shop.products (...) ENGINE = MergeTree ORDER BY id ...
```

The order matters. `big_orders` reads from `orders`, so `orders` must
exist first. `daily_units_mv` reads from `orders` and writes to
`daily_units`, so both of those must come before it. `products`
depends on nothing and nothing depends on it, so it falls to the end in
alphabetical order. Working out this order is the first thing `dbdr`
does, and [Chapter 4](04-entities-and-dependency-order.md) shows how.

## Adding the data

Drop `--only=schema` and you get data as well:

```
$ dbdr -db=shop -un=default --split-insert-size=10000 -o=shop.sql --tls=disable
warning: --tls=disable: the password and all data cross the network in plain text
connecting to clickhouse at localhost:9000 as "default"...
dumping database "shop" -> shop.sql... done in 266ms
$ grep -c '^INSERT' shop.sql
27
```

Twenty-five statements of up to 10,000 rows each cover `orders`, one
covers `products`, and one covers `daily_units`. That last one is the
most important idea in this chapter. `daily_units` is filled by a
materialized view, so its rows could also be rebuilt on replay: create
the view first, load `orders`, and the view fills the table again. But
the two must never both happen. If the file carried `daily_units` *and*
the view fired while `orders` loaded, every unit would be counted
twice.

`dbdr` carries the rows, and keeps the view from firing by the order of
the file: each table's `CREATE` is followed at once by its own rows, and
`daily_units_mv` is created only after `orders` and `daily_units` are
both loaded. Replay the file into a copy of the database and count:

```
orders    250000
units     1749985
```

which matches the source exactly.

Why carry the rows instead of rebuilding them? Because a rollup usually
outlives its source. Give `orders` a TTL of a week and `daily_units`
still holds every day there ever was; rebuilt from `orders`, it would
hold seven. `--rebuild-mv-data` asks for the rebuild anyway. `dbdr` then
writes every `CREATE` first, leaves `daily_units` out, and says so:

```
  shop.daily_units: data not dumped (--rebuild-mv-data: filled on restore by materialized view daily_units_mv)
```

`--split-insert-size` matters more than it looks. Without it every row
becomes its own `INSERT`, and ClickHouse turns each `INSERT` into a new
part on disk. The same 250,000 rows as single-row statements replay
more than a thousand times slower. Always batch.

## A faster way

Text is a slow way to move numbers. `--format=native` asks the server
for its own binary format and copies the bytes straight into a zip,
without decoding them:

```
$ dbdr -db=shop -un=default --only=data -fmt=native -o=data.zip --tls=disable
warning: --tls=disable: the password and all data cross the network in plain text
connecting to clickhouse at localhost:9000 as "default"...
dumping database "shop" (native) -> data.zip...
  shop.orders: computing 1 range boundaries on product_id... done in 3ms
  shop.orders: range 1/2... done in 18ms
  shop.orders: range 2/2... done in 16ms
 2 table(s) in 43ms
done in 43ms (2 table(s) total)
$ unzip -l data.zip
  Length      Date    Time    Name
---------  ---------- -----   ----
  5310677  11-27-2026 08:49   shop/orders.native
      142  11-27-2026 08:49   shop/products.native
```

A native file holds data only, which is why `--only=data` is required.
You pair it with the schema dump from before. To restore both into a
second server:

```
$ dbdr restore -un=default -hn=target -s=shop_schema.sql -d=data.zip --tls=disable
warning: --tls=disable: the password and all data cross the network in plain text
connecting to clickhouse at target:9000 as "default"...
applying schema from shop_schema.sql (6 statement(s))...
schema applied in 9ms
loading 2 table(s) from data.zip...
loading shop.orders... done in 92ms
loading shop.products... done in 55ms
done in 147ms
```

Count on the target and you get the same 250,000 orders and the same
1,749,985 units. The materialized view rebuilt its table during the
load, just as it did when the SQL was replayed.

## Between engines

The native format belongs to one engine. To move data between engines,
`dbdr` has a third format of its own, `portable`. The schema goes to
one small JSON file and the rows go to a compact binary file:

```
$ dbdr -db=shop -un=default --only=schema -fmt=portable -o=shop.dbschema --tls=disable
$ dbdr -db=shop -un=default --only=data -fmt=portable -o=shop.dbdata --tls=disable
warning: --tls=disable: the password and all data cross the network in plain text
connecting to clickhouse at localhost:9000 as "default"...
dumping database "shop" (portable) -> shop.dbdata...
  shop.daily_units: 250 row(s)
  shop.orders: 250000 row(s) -> shop_orders.dbdata
  shop.products: 4 row(s)
  2 file(s) in 172ms
```

Neither file mentions Postgres. The destination is chosen when you
restore, not when you dump:

```
$ DBDR_PASSWORD=pg dbdr restore -e=postgres -un=postgres -s=shop.dbschema -d=shop.dbdata --tls=disable
warning: --tls=disable: the password and all data cross the network in plain text
connecting to postgres at localhost:5432 as "postgres"...
applying portable schema from shop.dbschema (database "shop", 3 table(s)) -> postgres...
schema applied in 9ms
loading portable data (2 file(s)) for database "shop"...
  shop.dbdata...
  daily_units: 250 row(s)
  products: 4 row(s)
  shop_orders.dbdata...
  orders: 250000 row(s)
done in 579ms
```

As with every command, the default port follows the engine, so a
Postgres destination means 5432 unless you pass `-pn`.

Now look at the table Postgres was given:

```
$ psql -d shop -c '\d orders'
 id         | numeric(20,0) | not null
 order_date | date          | not null
 product_id | bigint        | not null
 qty        | integer       | not null
 customer   | text          |
```

ClickHouse's `UInt64` has no Postgres equivalent, because `bigint` is
signed and too small, so it became `numeric(20,0)`. That loses nothing
in Postgres, but it would make the next dump wrong. A later dump of this
table back to ClickHouse would see a decimal and produce
`Decimal(20,0)`. `dbdr` prevents this by leaving itself a note in the
column's comment:

```
$ psql -d shop -Atc "select col_description('orders'::regclass, 1)"
dbdr:origin={"Kind":"uint","Width":64}
```

Dump this Postgres table back out and `id` comes back as `uint64`.
[Chapter 6](06-portable.md) explains how.

Notice one difference from the earlier dumps. The portable dump wrote
`daily_units` *and* left out the two views. It has to work that way,
because a Postgres destination has no materialized view to rebuild
those rows. The portable format moves tables and their rows. It doesn't
move views. In each format, which entities get their rows written is a
policy decision, and [Chapter 4](04-entities-and-dependency-order.md)
looks at those decisions closely.

## What we have seen

In a few commands we have used every major part of the program:

```mermaid
graph LR
    A["dbdr (dump)"] --> B[config.Parse]
    B --> C{"--format"}
    C -->|sql| D["Dumper.Dump"]
    C -->|native| E["Dumper.DumpNative"]
    C -->|portable| F["Dumper.DumpPortable*"]
    G["dbdr restore"] --> H{"file extension"}
    H -->|".sql + .zip"| I["Exec + RestoreNative"]
    H -->|".dbschema + .dbdata"| J["ApplyPortableSchema + LoadPortableData"]
```
*Every path through the program goes through one interface, `Dumper`,
which each engine implements once.*

The rest of the book takes these paths one at a time.

## Exercises

**Exercise 1-1.** Dump `shop` with `--rebuild-mv-data` and compare the
data section with the default dump. Which tables lost their `INSERT`s,
and what does `dbdr` print about them? In what order do `CREATE` and
`INSERT` appear in each file, and why does that order matter?

**Exercise 1-2.** Dump with `--split-insert-size=2 --data-compact=false`
and read the output. Then find the code that decides between the two
layouts. (Hint: look for `compact` in `internal/dumper/clickhouse/data.go`.)

**Exercise 1-3.** Restore the Postgres half of `shop` into ClickHouse
using the portable format. Two columns lose their defaults on the way.
Which ones, and why didn't `dbdr` translate them?

**Exercise 1-4.** Run `dbdr` with no arguments at all, then run
`dbdr restore --help`. The two help screens are produced by different
functions. Find both.
