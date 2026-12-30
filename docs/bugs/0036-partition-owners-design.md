# 0036 — PostgreSQL: a partitioned table and its partitions lose their owner (design)

Research: [0036 research](0036-partition-owners-research.md).
**Approved** by the owner of the project on 2026-12-30.

## Fix

In `introspectOwners`, dependencies of type `a` and `i` leave out sequences only.
Members of an extension (`e`) are left out as before. Each partition gets its own
`ALTER TABLE ... OWNER TO`, because a partition may have another owner than its
parent, and the statement for the parent does not reach its partitions.

## Tests

- Integration: in `pg-schema-complete` a partitioned table and one of its two
  partitions belong to another role. The case compares `pg_dump --schema-only` of
  the source and of the restore, and fails without the fix.
