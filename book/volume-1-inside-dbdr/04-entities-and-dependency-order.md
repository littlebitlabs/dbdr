# Chapter 4 — Entities and Dependency Order

A dump is a list of things to create, in an order that works. This
chapter is about how each backend finds the things, how it orders
them, and how it decides which of them have rows worth writing.

## What an entity is

Each backend has its own `entity` type in `entity.go`, holding exactly
what that backend needs. The ClickHouse one looks like this, slightly
trimmed:

```go
type entity struct {
    Database    string
    Name        string
    Engine      string // "MergeTree", "View", "MaterializedView", ...
    EngineFull  string
    CreateQuery string // verbatim from system.tables
    SortingKey  string // "product_id, order_date, id"
    MVTarget    string // a materialized view's TO table in this database
    Elsewhere   dumper.TableRef // its TO table in another database
    dependsOn   map[string]struct{}
}
```

The ClickHouse backend doesn't build `CREATE` statements itself. The
server already has the exact text in `system.tables.create_table_query`,
so the backend copies it. Postgres has no such column, so its entity
holds columns, constraints, indexes, view definitions and sequence
state, and `ddl.go` builds the statements from those.

## Introspection in ClickHouse

All of it starts with one query:

```sql
SELECT name, engine, engine_full, create_table_query, sorting_key,
       dependencies_database, dependencies_table
FROM system.tables
WHERE database = $1
ORDER BY name
```

The two dependency columns have a catch, and the code points it out:
they list the objects that depend **on** the current row, not the
objects it depends on. `introspect` collects every row first, then
turns each edge around once all the entities are known.

ClickHouse records only one kind of edge there: a materialized view
reading from a table. The other edges `dbdr` needs have to be dug out
of DDL text, and `extraDependencies` does that:

| Engine | Edge found by |
|---|---|
| `MaterializedView` | the `TO <target>` clause (`readView`, see below) and the `FROM`/`JOIN` tables in its query |
| `View` | the `FROM`/`JOIN` tables in its query (`selectSourceRefs`) |
| `Distributed` | the local table named in `engine_full` |
| `Dictionary` | the `SOURCE(CLICKHOUSE(TABLE '...'))` table |

Except for `readView`, these are regular expressions, not a SQL parser. They are good enough
for the DDL ClickHouse itself produces, and they ignore references to
other databases, which are out of scope for a dump of this one. If a
view ever comes out before something it reads from, start here, and
add the offending `CREATE` text to `introspect_test.go` as a new case.

The target of a materialized view decides whether its rows are dumped, so
it is not left to a regular expression. `readView` (`viewstatement.go`)
goes through the `CREATE` statement clause by clause, in the order the
server writes them, and takes names and strings as units. The word "to" in
a comment, in the name of the view or in `TTL ... TO DISK` is then no
target (bug 0023). It gives one of three answers: a table of its own, a
target, or "cannot be read". The last stops the dump, names the view and
shows the statement as far as it was read.
Restore reads the server's views with the same function.
`testdata/views` holds what three server versions returned for some
40 views each; add the statement there if a new version writes one that
cannot be read.

One more rule applies during introspection. Tables named `.inner.` or
`.inner_id.` are skipped. They hold the storage of materialized views
that have no `TO` clause, and ClickHouse creates them afresh, with a
new UUID, whenever the view's `CREATE` runs. Dumping them separately
would leave an orphan table after every restore. One whose view is not
there is worth a line, though: it has rows that no dump holds. `leftout.go`
looks for those, and for everything else that a dump does not hold: detached
tables, stopped views, rows waiting in a `Buffer`. It writes the lines and
the manifest's `left_out`.

## Introspection in Postgres

Postgres keeps much more in its catalog, so `introspect` runs a series
of narrow queries, each one adding to the same slice of entities:

```go
entities, oidByKey, err := introspectRelations(ctx, conn)
introspectColumns(ctx, conn, entities)
introspectConstraintsAndIndexes(ctx, conn, entities)
introspectPrimaryKeys(ctx, conn, entities)
introspectViewDefs(ctx, conn, entities)
seqEntities, err := introspectOwnedSequences(ctx, conn, entities)
entities = append(entities, seqEntities...)
introspectDependencies(ctx, conn, entities, oidByKey)
introspectForeignKeyDependencies(ctx, conn, entities)
```

To capture something new, such as triggers or `COMMENT ON TABLE`, add
one more function to this list. Don't widen an existing query. Small
passes are easier to test and easier to reason about when one of them
breaks.

Postgres has namespaces, so entities are keyed by `schema.name`
(`entity.key()`), not by bare name. System schemas and the per-session
`pg_temp_*` schemas are excluded.

## Ordering

Both backends sort with the same algorithm, in `order.go`: Kahn's
topological sort with ties broken alphabetically.

```go
for len(ready) > 0 {
    sort.Strings(ready)
    name := ready[0]
    ready = ready[1:]
    ordered = append(ordered, byName[name])
    for _, dep := range dependents[name] {
        inDegree[dep]--
        if inDegree[dep] == 0 {
            ready = append(ready, dep)
        }
    }
}
```

Sorting `ready` on every iteration costs a little time and buys
something worth much more. The same database always produces the same
file, byte for byte, apart from the timestamp, so two dumps can be
compared with `diff`. For `shop` the sort gives:

```mermaid
graph LR
    DU[daily_units] --> MV[daily_units_mv]
    O[orders] --> MV
    O --> BO[big_orders]
    P[products]
```
*Arrows point from a dependency to the object that needs it. The
output order is `daily_units`, `orders`, `big_orders`,
`daily_units_mv`, `products`. At each step it takes the
alphabetically first object whose dependencies are all done.*

A dependency on something outside the dump, such as a system table or
another database, is ignored. If the sort can't finish because of a
cycle, the leftover entities are appended alphabetically, and `Dump`
writes a `-- warning: dependency cycle detected among: ...` line in the
header instead of failing. A dump with a warning in it is still more
use than no dump.

Postgres adds one extra edge that the catalog doesn't record. A
`SERIAL` column's sequence must exist before the table, because the
column's default calls `nextval`. But `ALTER SEQUENCE ... OWNED BY`
needs the table to exist already. So the sequence is created early,
and every `OWNED BY` goes in a block at the end of the schema. You can
see both in the Postgres schema dump of `shop`.

## Which entities carry rows

Ordering decides when an entity is created. A separate decision is
whether its rows get written at all. In ClickHouse this comes down to
two small functions, and most surprising behaviour traces back to one
of them.

`hasData` asks whether the engine stores rows of its own:

```go
func (e *entity) hasData() bool {
    switch e.Engine {
    case "View", "Distributed", "Dictionary", "Merge", "Buffer",
        "LiveView", "WindowView", "GenerateRandom", "Null", "Alias":
        return false
    }
    if e.NotReadable || e.NoFile { // the server cannot read it
        return false
    }
    if e.Engine == "MaterializedView" &&
        (e.MVTarget != "" || e.Elsewhere.Table != "" || e.Unread) {
        return false
    }
    // Kafka, RabbitMQ, NATS, S3Queue: data comes from outside
    ...
    return true
}
```

`shouldDumpData` adds the policy:

```go
func shouldDumpData(e *entity, dumpMVData bool, mvTargets map[string]bool) bool {
    if !e.hasData() {
        return false
    }
    if e.Engine == "MaterializedView" {
        return dumpMVData
    }
    if mvTargets[e.Name] && !dumpMVData {
        return false
    }
    return true
}
```

With the default settings `dumpMVData` is true, and a materialized view
and the table it writes to are dumped like any other table. With
`--rebuild-mv-data` it is false: neither gets its rows dumped, and they
are rebuilt by the view's trigger when the source rows are loaded again.
A view with `REFRESH` is the exception. It has a schedule and no trigger, so
its rows and its target's are dumped in both cases.

A view may write to a table of another database. Its rows are in a dump of
that database, not in this one, and `leaveElsewhere` says so in the
manifest's `left_out`. On restore such a view is detached while its source
is loaded.

Each choice needs its own order of statements. Dumped rows must be
loaded while the view does not yet exist, or it fires and the target
holds them twice. Rebuilt rows need the view to exist before any source
row arrives. So `Dump` has three layouts, chosen by flags:

| Flags | Layout |
|---|---|
| `--only=schema` or `--only=data` | a single pass of whichever was asked for |
| (default) | each entity's `CREATE` followed at once by its own rows: an exact snapshot, with no trigger involved |
| `--rebuild-mv-data` | every `CREATE`, then a `-- Data` banner, then every `INSERT`, then the views that would fill nothing the dump left out (`lateViews`); materialized views and their targets have no rows and are rebuilt by the views |

If you change either predicate, think through all three layouts, and
run `entity_shoulddumpdata_test.go`.

The portable format has a different policy, and with good reason. It
can't count on the destination having a trigger to rebuild anything,
so it keeps every table that stores rows, including a materialized
view's target table, and leaves out views and materialized views
altogether. It prints a warning for each one it leaves out:

```
warning: shop.big_orders (View) has no portable equivalent, not included -- ...
```

Postgres needs none of this machinery. A Postgres materialized view
has no trigger, and Postgres refuses `COPY` into one. So it is always
created `WITH NO DATA` and refreshed after loading, as described in
[Chapter 7](07-restore.md).

## Exercises

**Exercise 4-1.** Add a ClickHouse view that reads from another view,
and a third view that joins the first two. Confirm the sort puts them
in order. Then write the same case as a test in `order_test.go`, using
hand-built entities and no server.

**Exercise 4-2.** Write three `CREATE MATERIALIZED VIEW` statements
without a `TO` table that would fool the expression `\bTO\s+(\w+)`. Then
check with a test that `readView` takes none of them for a target.

**Exercise 4-3.** Postgres records view dependencies in `pg_depend`
through `pg_rewrite`, but a function used in a column default can
depend on a table too. Design the extra pass that would capture such an
edge. What query would you write?

**Exercise 4-4.** Make `topoSort` report *which* edge closes a cycle,
not just which entities are involved, and print it in the dump header.
