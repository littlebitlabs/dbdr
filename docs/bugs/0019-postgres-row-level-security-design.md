# 0019 — A Postgres dump taken by a role under row-level security holds only the rows its policies allow (design)

Research: [0019 research](0019-postgres-row-level-security-research.md).
**Approved on 2026-12-26 with the recommended options (1a, 2a) and
implemented; see "As implemented" at the end.**

## Fix: turn row security off for the dump's session

Right after a dump connects to a database, and before it reads
anything, dbdr runs `SET row_security = off` on that connection. From
then on PostgreSQL refuses any query a policy would filter:

```
ERROR: query would be affected by row-level security policy for table "accounts"
```

dbdr reports that as the dump's error, names the table, and says what
to do: dump as a role that owns the table or has `BYPASSRLS`, or leave
the table out with `--exclude-table`. The dump writes no file. For a
role the policies do not apply to, nothing changes.

This is what `pg_dump` does by default, and the setting needs no
privilege: any role may set `row_security` to `off`; it only turns
silent filtering into an error.

It applies to every read a dump makes of table rows: the native `COPY`,
the portable `SELECT`, and the manifest's profile. `dbdr verify` sets it
too, so a verifying role under a policy gets an error rather than a
count of the rows it happens to see.

The exit status is 4 (`refused`) when the refusal is found before any
file is written, which the next section makes the normal case.

## Found before the dump starts

Reading a table to find out is too late for a large database: the error
would come when the dump reaches that table. So before the first table
is read, dbdr asks the catalog which selected tables would filter this
role:

```sql
SELECT n.nspname, c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relrowsecurity
  AND NOT (SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user)
  AND (c.relforcerowsecurity OR NOT pg_has_role(c.relowner, 'USAGE'))
```

and stops with one message that lists them all. `--dry-run` runs the
same query and reports it under `grants`.

The catalog check is the early warning; `row_security = off` is what
guarantees the result, including for a case the query misjudges.

## Decisions for the reviewer

1. **An opt-in to dump the filtered rows.** `pg_dump` has
   `--enable-row-security` for someone who wants exactly the rows a
   role may see (for example a per-tenant export).
   - (a) No such flag. A dbdr dump is a backup; a table it cannot read
     in full is an error. *Recommended:* the smaller surface, and a
     per-tenant export is not what dbdr claims to be.
   - (b) Add `--enable-row-security`. The dump then holds the visible
     rows, the manifest marks each such table as filtered, and the dump
     prints which tables were filtered. Costs a flag, a manifest field
     and a `verify` rule for it.

2. **Restore.** Loading into a table whose policies apply to the
   loading role: `COPY FROM` is checked against `WITH CHECK` policies,
   and a row that fails is an error, not a silent skip, so a restore
   cannot lose rows this way.
   - (a) Leave the restore as it is, and add the policy check to
     `restore --dry-run` only, as a note. *Recommended.*
   - (b) Also set `row_security = off` on restore, so the load fails at
     once instead of at the first row a policy rejects.

## Tests

- Integration case `pg-row-security`: the reproduction from the
  research note. As the policy-bound role the dump exits non-zero,
  names the table, and leaves no file and no manifest; `--dry-run`
  fails its `grants` check with the same table; with
  `--exclude-table=accounts` the dump of the rest succeeds; as the owner
  it succeeds with all 1000 rows; with `FORCE ROW LEVEL SECURITY` the
  owner is refused too.
- Unit test for the message that turns the server's error into dbdr's.
- The existing cases run as a superuser and must be unaffected.

## Documentation

README "Known limitations" and the least-privilege chapter: a backup
role needs `BYPASSRLS`, or ownership, for tables with row-level
security; what the error looks like; `--exclude-table` as the way to
leave such a table out on purpose.

## As implemented

- `checkRowSecurity` and `rowSecurityOff` in
  `internal/dumper/postgres/load.go`; both data formats call the check
  before they create a file. A schema dump reads no row and is not
  refused.
- `dbdr verify` by a role under a policy fails that table with the
  server's message and exits 7 (`verify_failed`), like every other
  difference it finds, and not 4.
- `--dry-run` of a restore says when policies apply to the login on a
  table it would load, as a note.
- Checked by the integration case `pg-row-security` and by
  `TestExplainRowSecurity`.
