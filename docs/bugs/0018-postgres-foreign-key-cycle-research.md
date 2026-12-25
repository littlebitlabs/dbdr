# 0018 — A Postgres schema with a foreign-key cycle cannot be restored (research)

Found on 2026-12-25 by reading the code while checking a list of
requested features, then reproduced the same day with dbdr built from
`9a94f39`, against PostgreSQL 18.7; see "Reproduction" below.

## Symptom

Two tables that reference each other (`a.b_id -> b.id`,
`b.a_id -> a.id`):

- The schema dump exits 0 and prints nothing about it. The schema file
  itself has a comment, `-- warning: dependency cycle detected among:
  [...]`, which an operator sees only by reading the file.
- `dbdr restore --schema` stops at the first table:
  `ERROR: relation "b" does not exist (SQLSTATE 42P01)`.

A table that references only itself restores correctly.

## Root cause

Foreign keys are read together with the other constraints
(`postgres/introspect.go:234-245`) and written inside the table's own
`CREATE TABLE` (`postgres/ddl.go:52-54`). That works only if every
referenced table is created first. `topoSort` orders tables by their
foreign keys, and when it finds a cycle it appends the tables that are
left in alphabetical order and returns them as `cyclic`
(`postgres/order.go:58-70`); `dumpSchema` writes that list as a comment
(`postgres/postgres.go:295-297`). The first of them is then created with a
foreign key to a table that does not exist yet. No order can work while
the constraint is inside `CREATE TABLE`.

## Affected

- Every Postgres database with a foreign-key cycle of two or more
  tables, in the same-engine schema dump. A cycle is ordinary in real
  schemas (a team with a lead who is a member, an order with a current
  shipment).
- The native data of such tables: even with the schema in place, the
  tables are loaded one after another with the foreign keys active, so
  a row that points at a table not loaded yet is refused unless the
  key is nullable and empty or the constraint is deferred. **From
  reading, not run.** That part is issue #24 (load data before foreign
  keys).
- `--add-drop-statement`: a table is dropped with `DROP TABLE IF EXISTS`
  and no `CASCADE` (`postgres/schema.go:82`), which Postgres refuses
  while another table's foreign key points at it. In a cycle that is
  true of every table. **From reading, not run.**
- Not affected: a self-reference; the portable format, which carries no
  foreign keys; ClickHouse.

## Severity

**Medium.** The dump exits 0 and its schema file cannot be applied, but
the failure is loud, nothing is lost, and the file can be repaired by
hand by moving one constraint into an `ALTER TABLE`.

## Reproduction

PostgreSQL 18.7 (`pgvector/pgvector:pg18`), dbdr from `9a94f39`.

```
CREATE TABLE a (id int PRIMARY KEY, b_id int);
CREATE TABLE b (id int PRIMARY KEY, a_id int REFERENCES a(id));
ALTER TABLE a ADD CONSTRAINT a_b_fk FOREIGN KEY (b_id) REFERENCES b(id);

dbdr -e=postgres -db=b_cycle --only=schema -o=b_cycle.sql      exit 0
    CREATE TABLE "public"."a" ( ... CONSTRAINT "a_b_fk" FOREIGN KEY (b_id) REFERENCES b(id), ...);
    CREATE TABLE "public"."b" ( ... CONSTRAINT "b_a_id_fkey" FOREIGN KEY (a_id) REFERENCES a(id), ...);
dbdr restore -e=postgres --schema=b_cycle.sql   (database dropped first)
    statement 2/3: ERROR: relation "b" does not exist (SQLSTATE 42P01)      exit 1

CREATE TABLE emp (id int PRIMARY KEY, boss int REFERENCES emp(id));
    dump and restore: exit 0, table created
```
