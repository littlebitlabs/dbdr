# Chapter 6 — Proving a Restore

A restore that finished without an error has proved one thing: nothing
failed loudly. It hasn't proved the copy is right. This chapter is
about how to prove that, and why counting rows isn't enough.

## Counting rows isn't enough

Here is a ClickHouse table copied into Postgres with the portable
format, then checked the way most people check: rows and a sum.

```
                 source (ClickHouse)    copy (Postgres)
rows             250000                 250000
sum_qty          1749985                1749985
```

Both match. Now the rest of the column profile:

```
                 source (ClickHouse)    copy (Postgres)
null_customer    35715                  35715
sum_product      625000                 625000
min_id           1                      1
max_id           250000                 250000
min_date         2026-01-01             2025-12-31   ← wrong
max_date         2026-09-07             2026-09-06   ← wrong
distinct_cust    500                    500
customer_chars   809999                 809999
```

Every date in the copy is a day early. This was issue #5: before
v0.5.1, portable dumps from a ClickHouse server whose timezone is ahead
of UTC shifted dates back by one day. It was found exactly this way,
with this profile, after counts and sums had already said the copy was
fine. Only checking the date column itself shows a bug like this, and
the next one will be just as quiet.

So the rule is: **check every column**, with a check that suits its
type.

## A column profile

For each column, compute a small set of aggregates on both sides and
compare them:

| Column type | Compare |
|---|---|
| any | `count(*)`, number of NULLs |
| integer, decimal | `sum`, `min`, `max` |
| float | `min`, `max`, and `sum` with a tolerance |
| date, time | `min`, `max`, and the count of distinct values |
| text | the count of distinct values, `sum(length(...))` |
| key columns | `min`, `max`, and the count of distinct values (equal to the row count for a unique key) |

These are the queries behind the table above. The same profile is
written once per engine:

```sql
-- ClickHouse
SELECT count()                  AS rows,
       countIf(customer IS NULL) AS null_customer,
       sum(qty)                 AS sum_qty,
       sum(product_id)          AS sum_product,
       min(id), max(id),
       min(order_date), max(order_date),
       uniqExact(customer)      AS distinct_customer,
       sum(length(customer))    AS customer_chars
FROM shop.orders;

-- Postgres
SELECT count(*),
       count(*) FILTER (WHERE customer IS NULL),
       sum(qty),
       sum(product_id),
       min(id), max(id),
       min(order_date), max(order_date),
       count(DISTINCT customer),
       sum(length(customer))
FROM orders;
```

A profile is cheap: one scan of each table, on each side. It works
across engines, because it compares values, not bytes. And it fails
when one value in one column is wrong in a way that shifts an
aggregate. It isn't a proof that every row is identical. For that you
need a checksum.

## Checksums, for copies within one engine

When the source and the copy are on the same engine, compare an
order-independent hash of every row:

```sql
SELECT 'source', count(), sum(cityHash64(*)) FROM shop.orders
UNION ALL
SELECT 'copy',   count(), sum(cityHash64(*)) FROM shop_r.orders;
```
```
source  250000  7262196896336314414
copy    250000  2097887919754310651
```

The hashes differ, so the copies differ. To see *which* rows differ,
when both are on one server or you can join across them:

```sql
SELECT id, order_date FROM shop.orders
EXCEPT
SELECT id, order_date FROM shop_r.orders
ORDER BY id LIMIT 3;
```
```
1  2026-01-01
2  2026-01-01
3  2026-01-01
```

On Postgres, the same idea is
`SELECT sum(hashtext(t::text)::bigint) FROM orders t`. This only works
between two Postgres databases, because the text form of a row is
specific to each engine.

A same-engine *native* restore should always produce identical
checksums, because native data is copied as raw bytes. If it doesn't,
something is wrong.

## What dbdr checks for you

Every dump writes a manifest beside its output,
`<output>.manifest.json`: each table with its row count, and each file
with its size and SHA-256. Two commands use it.

```sh
# Before the restore: are these the files the dump wrote?
dbdr verify /backups/shop/data.zip.manifest.json

# After it: does the restored database hold what the manifest says?
dbdr verify /backups/shop/data.zip.manifest.json -e=postgres -hn=replica -un=checker
```

The first needs no server. It catches a truncated or altered copy
before a restore loads it. The second compares every table's row count
with the manifest and, if the dump was taken with
`--manifest-checksums`, a checksum of every table's content computed by
the server. A difference exits with status 7.

That covers items 1, 3 and 5 of the list below for a same-engine copy.
The rest is still yours: the manifest holds counts and checksums, not
the profile of each column, and a checksum means something only on the
engine that computed it. On ClickHouse, a native dump's row count is
taken just before the table is read; on a table that is being written
to, `verify` reports a difference from it as a note unless you pass
`--strict`.

## What to check after every restore

1. **The exit status** of the restore: `0`.
2. **The object count:** tables, views, and materialized views, against
   the source. (Remember what each format leaves out:
   [Chapter 1](01-choosing-a-format.md).)
3. **The row count** of every table.
4. **A column profile** of every table, or at least of the large and
   important ones.
5. **A checksum** for same-engine copies.
6. **Sequences** on Postgres: an `INSERT` that uses each sequence
   should get the next id, not collide with a restored row.
7. **Materialized views:** their totals against the source.
   ClickHouse restores their rows from the dump (or rebuilds them by
   trigger, with `--rebuild-mv-data`), and Postgres refreshes them after
   loading.

Write these down once, as a script, and run it after every restore.
Then a restore that "finished" can't quietly become the copy everyone
relies on.

## Exercises

**Exercise 6-1.** Write a program that generates both profile queries,
ClickHouse and Postgres, for any table, from its column list in
`system.columns` or `information_schema.columns`.

**Exercise 6-2.** Restore `shop` from ClickHouse into Postgres on a
ClickHouse server set to `Asia/Kolkata`, then again on one set to UTC.
Profile both copies, first with a version before v0.5.1 and then with a
current one. Which checks catch issue #5, and which ones don't?

**Exercise 6-3.** Prove a same-engine native restore of one of your own
databases with checksums. How long does `sum(cityHash64(*))` take on
your largest table, compared with the dump itself?
