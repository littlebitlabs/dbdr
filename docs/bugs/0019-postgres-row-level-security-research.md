# 0019 — A Postgres dump taken by a role under row-level security holds only the rows its policies allow, and exits 0 (research)

Found on 2026-12-25 while writing the `--dry-run` grant check, and
reproduced the same day with dbdr built from `87f438e` (v0.14.1)
against PostgreSQL 17.10; see "Reproduction" below.

## Symptom

A table has row-level security enabled, and the dumping role is neither
its owner nor a superuser nor a role with `BYPASSRLS`. The role has
`SELECT` on the table.

- The dump exits 0.
- The archive holds only the rows the table's policies let that role
  see. With no policy that applies to the role, it holds no rows.
- The manifest records the smaller number as the table's row count,
  with `rows_exact: true`.
- `--manifest-checksums` agrees with it: the checksum is computed by the
  same role, over the same visible rows.
- `--dry-run` reports `ok grants`: the role does hold `SELECT`.
- `dbdr verify` of a database restored from that dump passes.

Nothing says rows were left out. The schema dump does print that the
database has a row-level policy it does not write (the left-out report
from v0.13.1), but that line is about the policy's definition, not
about rows missing from the data.

## Root cause

dbdr reads a table with ordinary queries on a session that leaves
`row_security` at the server's default, `on`:

- native: `COPY (SELECT ... FROM <table>) TO STDOUT (FORMAT binary)`,
  sent at `internal/dumper/postgres/native.go:442`;
- portable: `SELECT` at `internal/dumper/postgres/xportable.go:283` and
  `:390`;
- the manifest's profile: `internal/dumper/postgres/profile.go:72` and
  `:87`.

With `row_security = on`, PostgreSQL applies the table's policies to
those queries and returns the rows that pass, without an error or a
notice. That is the setting's documented purpose. No statement in
`internal/` or `cmd/` sets `row_security` (searched for `row_security`,
`relrowsecurity` and `BYPASSRLS`; no match), and the snapshot
transaction opened at `internal/dumper/postgres/postgres.go:151` does
not either.

PostgreSQL's own answer for backup tools is `SET row_security = off`:
a query that a policy would filter then fails with `query would be
affected by row-level security policy for table "..."`. `pg_dump` does
this by default (its `--enable-row-security` flag turns it back on).
dbdr does not.

The `--dry-run` grant check (`internal/dumper/postgres/preflight.go:78`)
asks `has_table_privilege(..., 'SELECT')`, which is true for this role.

## Reproduction

```sql
CREATE TABLE accounts (id int PRIMARY KEY, tenant text);
INSERT INTO accounts SELECT g, CASE WHEN g % 4 = 0 THEN 'a' ELSE 'b' END
  FROM generate_series(1, 1000) g;
ALTER TABLE accounts ENABLE ROW LEVEL SECURITY;
CREATE POLICY p ON accounts USING (tenant = 'a');
CREATE ROLE dumper LOGIN PASSWORD '...';
GRANT SELECT ON accounts TO dumper;
```

```
$ dbdr -e=postgres -un=dumper -db=rlsdb --only=data -fmt=native \
    --schema-output=rls.sql -o=rls.zip
...
dumping database "rlsdb" (native) -> rls.zip... 1 table(s) in 25ms
manifest -> rls.zip.manifest.json
$ echo $?
0
```

The manifest lists `public.accounts` with 250 rows. The table holds
1000. `--dry-run` with the same login prints `ok   grants [rlsdb]: the
login may read all 1 selected object(s) of database "rlsdb"`.

Not checked in this reproduction: `FORCE ROW LEVEL SECURITY`, which
applies policies to the table's owner as well. By PostgreSQL's rules an
owner dumping such a table is filtered the same way.

## What is affected

- Every Postgres data dump (native and portable), in every release,
  when the dumping role is subject to a policy on a table it dumps.
- Not affected: dumps taken by a superuser, by a role with `BYPASSRLS`,
  or by the table's owner when the table does not `FORCE` row security.
  ClickHouse is not affected by this bug; its own row policies are a
  separate question that this note does not answer.

## Severity

High, for the deployments it applies to. The result is a backup that is
missing rows, with exit status 0, a manifest that agrees with it, and a
verify that passes. It is found only when the missing rows are needed.
A least-privilege backup role, which
`book/volume-2-dbdr-in-production/02-least-privilege.md` recommends, is
the kind of role that is not a superuser, so the recommended setup is
the exposed one wherever row-level security is in use.

It is the Postgres counterpart of the ClickHouse case that #21 closed
with `--require-table`: a login that sees less produces a smaller dump.
`--require-table` does not help here, because the table is visible and
readable; only some of its rows are not.
