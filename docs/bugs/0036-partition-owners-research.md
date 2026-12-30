# 0036 — PostgreSQL: a partitioned table and its partitions lose their owner (research)

Found on 2026-12-30 with v0.25.2, while the databases of a real installation
were dumped and restored. Reproduced on PostgreSQL 17.10 and 18.7. The fix is
proposed in the [0036 design](0036-partition-owners-design.md).

## Symptom

A partitioned table and its partitions belong to a role `app`. After a restore
by `postgres` they belong to `postgres`. The dump and the restore exit 0, also
with `--strict-schema`, and nothing says so. Ordinary tables keep their owner.

`app` can then no longer do what only an owner may, such as adding a partition.
Where the owner had no grant of its own, it can no longer read or write either.

## Cause

`introspectOwners` (`internal/dumper/postgres/objects.go`) leaves out every
relation with a row in `pg_depend` of type `a`, `i` or `e`. That is meant for the
sequence that a column owns (`a`, `i`), which always has its table's owner, and
for the members of an extension (`e`). A partition also depends on its parent,
and a partitioned table on the columns of its key, with a row of type `a` or `i`.

## Severity

High. An application can stop working after a restore that reported no problem.
Way out: `ALTER TABLE ... OWNER TO` for each of them after the restore.
