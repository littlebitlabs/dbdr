# Bug records

Each bug gets two documents, reviewed separately: a **research** note
(the root cause, evidence from the code, what is affected, and how
severe it is) and a **design** note (the proposed fix and how it is
tested). Each bug also has a GitHub issue.

| # | Issue | Bug | Status | Research | Design |
|---|---|---|---|---|---|
| 1 | [#1](https://github.com/littlebitlabs/dbdr/issues/1) | Chunked native and portable dumps fail on a `Date`-leading sort key, and a failed dump leaves artifacts that look complete | fixed | [research](0001-date-sort-key-ranges-research.md) | [design](0001-date-sort-key-ranges-design.md) |
| 2 | [#2](https://github.com/littlebitlabs/dbdr/issues/2) | The portable schema records ClickHouse sort-key columns in column order, not key order | fixed | [research](0002-portable-orderkey-order-research.md) | [design](0002-portable-orderkey-order-design.md) |
| 3 | [#3](https://github.com/littlebitlabs/dbdr/issues/3) | `restore -db=<new database>` fails before the database can be created | fixed | [research](0003-restore-db-new-database-research.md) | [design](0003-restore-db-new-database-design.md) |
| 4 | [#4](https://github.com/littlebitlabs/dbdr/issues/4) | `restore` defaults to port 9000 for every engine | fixed | [research](0004-restore-default-port-research.md) | [design](0004-restore-default-port-design.md) |
| 5 | [#5](https://github.com/littlebitlabs/dbdr/issues/5) | Portable `Date` values shift back one day when the ClickHouse server's timezone is ahead of UTC | fixed | [research](0005-portable-date-timezone-shift-research.md) | [design](0005-portable-date-timezone-shift-design.md) |
| 6 | [#6](https://github.com/littlebitlabs/dbdr/issues/6) | Security: ClickHouse connections are never encrypted; native data sends the password in plain text | fixed | [research](0006-clickhouse-no-tls-research.md) | [design](0006-clickhouse-no-tls-design.md) |
| 7 | [#7](https://github.com/littlebitlabs/dbdr/issues/7) | Security: Postgres TLS silently falls back to plain text and never verifies the certificate | fixed | [research](0007-postgres-sslmode-prefer-research.md) | [design](0007-postgres-sslmode-prefer-design.md) |
| 8 | [#8](https://github.com/littlebitlabs/dbdr/issues/8) | Security: dump files are created readable by every local user (0644) | fixed | [research](0008-dump-files-world-readable-research.md) | [design](0008-dump-files-world-readable-design.md) |
| 9 | [#13](https://github.com/littlebitlabs/dbdr/issues/13) | Security: releases are built with an unsupported Go (1.25.3) and outdated dependencies; 55 known vulnerabilities in the shipped binary | fixed (v0.10.1) | [research](0009-vulnerable-toolchain-and-dependencies-research.md) | [design](0009-vulnerable-toolchain-and-dependencies-design.md) |
| 10 | [#14](https://github.com/littlebitlabs/dbdr/issues/14) | A retried native load stores the rows twice | fixed (v0.11.1) | [research](0010-retried-native-load-doubles-rows-research.md) | [design](0010-retried-native-load-doubles-rows-design.md) |
| 11 | [#15](https://github.com/littlebitlabs/dbdr/issues/15) | A native fetch trusts HTTP 200, and retries failures the server reported | fixed (v0.11.1) | [research](0011-native-fetch-trusts-http-200-research.md) | [design](0011-native-fetch-trusts-http-200-design.md) |
| 12 | [#16](https://github.com/littlebitlabs/dbdr/issues/16) | Chunked dumps skip rows whose leading key is NULL | fixed (v0.11.1) | [research](0012-null-leading-key-rows-skipped-research.md) | [design](0012-null-leading-key-rows-skipped-design.md) |
| 13 | [#17](https://github.com/littlebitlabs/dbdr/issues/17) | Materialized-view target tables restore short by default, and doubled with `--dump-mv-data` | fixed (v0.11.1) | [research](0013-materialized-view-targets-lost-or-doubled-research.md) | [design](0013-materialized-view-targets-lost-or-doubled-design.md) |
| 14 | [#18](https://github.com/littlebitlabs/dbdr/issues/18) | A native dump holds a whole range, or a whole table, in memory | fixed (v0.11.1) | [research](0014-native-dump-memory-unbounded-research.md) | [design](0014-native-dump-memory-unbounded-design.md) |
| 15 | [#19](https://github.com/littlebitlabs/dbdr/issues/19) | A same-engine restore ignores `--database` and appends to existing rows | fixed (v0.11.1) | [research](0015-same-engine-restore-destination-research.md) | [design](0015-same-engine-restore-destination-design.md) |
| 16 | [#20](https://github.com/littlebitlabs/dbdr/issues/20) | A partitioned Postgres table is dumped twice and restored unpartitioned | fixed (v0.11.1) | [research](0016-postgres-partitioned-tables-research.md) | [design](0016-postgres-partitioned-tables-design.md) |
| 17 | [#41](https://github.com/littlebitlabs/dbdr/issues/41) | A Postgres generated column is dumped as a `DEFAULT`, and its table cannot be restored | fixed (v0.12.1) | [research](0017-postgres-generated-columns-research.md) | [design](0017-postgres-generated-columns-design.md) |
| 18 | [#42](https://github.com/littlebitlabs/dbdr/issues/42) | A Postgres schema with a foreign-key cycle cannot be restored | fixed (v0.12.1) | [research](0018-postgres-foreign-key-cycle-research.md) | [design](0018-postgres-foreign-key-cycle-design.md) |
| 19 | [#44](https://github.com/littlebitlabs/dbdr/issues/44) | A Postgres dump taken by a role under row-level security holds only the rows its policies allow, and exits 0 | fixed | [research](0019-postgres-row-level-security-research.md) | [design](0019-postgres-row-level-security-design.md) |
| 20 | [#45](https://github.com/littlebitlabs/dbdr/issues/45) | A portable restore does not notice a missing data file: the table stays empty, and it exits 0 | fixed (v0.21.1) | [research](0020-portable-restore-missing-file-research.md) | [design](0020-portable-restore-missing-file-design.md) |
| 21 | [#46](https://github.com/littlebitlabs/dbdr/issues/46) | A portable PostgreSQL dump leaves out the schema of a table's name: rows are lost, or loaded into the wrong table | fixed (v0.22.1) | [research](0021-portable-schema-names-research.md) | [design](0021-portable-schema-names-design.md) |
| 22 | [#47](https://github.com/littlebitlabs/dbdr/issues/47) | A native ClickHouse restore fails if a materialized view has no `TO` table | fixed (v0.23.1) | [research](0022-native-restore-inner-table-view-research.md) | [design](0022-native-restore-inner-table-view-design.md) |
| 23 | [#48](https://github.com/littlebitlabs/dbdr/issues/48) | The table a materialized view writes to is misread: its rows are left out of the dump, or loaded twice | fixed (v0.23.1) | [research](0023-view-target-misread-research.md) | [design](0023-view-target-misread-design.md) |
| 24 | [#49](https://github.com/littlebitlabs/dbdr/issues/49) | v0.21.1: a portable restore from `./<file>` without `--schema` loads large tables twice | fixed (v0.21.2) | [research](0024-portable-file-loaded-twice-research.md) | [design](0024-portable-file-loaded-twice-design.md) |
| 25 | [#50](https://github.com/littlebitlabs/dbdr/issues/50) | ClickHouse: a restore doubles, replaces or sends out rows around materialized views, and a dump does not say what it leaves out | fixed (v0.24.1) | [research](0025-views-on-restore-research.md) | [design](0025-views-on-restore-design.md) |
| 26 | [#54](https://github.com/littlebitlabs/dbdr/issues/54) | Dumps leave something out, or change it, without a word: ClickHouse values in SQL, PostgreSQL comments, constraints, sequence values and more, tables with one name | fixed (v0.24.1) | [research](0026-silent-omissions-research.md) | [design](0026-silent-omissions-design.md) |
| 27 | [#55](https://github.com/littlebitlabs/dbdr/issues/55) | The portable format changes dates, times and arrays of arrays without a message | fixed (v0.24.1) | [research](0027-portable-values-research.md) | [design](0027-portable-values-design.md) |
| 28 | [#56](https://github.com/littlebitlabs/dbdr/issues/56) | Dumps that exit 0 and cannot be restored (`bytea`, arrays, `NOT VALID`), and `MATERIALIZED` columns that are computed anew | fixed (v0.24.1) | [research](0028-unrestorable-dumps-research.md) | [design](0028-unrestorable-dumps-design.md) |
| 29 | [advisory](https://github.com/littlebitlabs/dbdr/security/advisories/GHSA-pgj4-72v4-pwx8) | Security: a table's or column's name can put its own SQL into a dump, which runs when the dump is replayed; names with a backslash lose rows | fixed (v0.23.2) | [research](0029-name-quoting-research.md) | [design](0029-name-quoting-design.md) |
| 30 | [#51](https://github.com/littlebitlabs/dbdr/issues/51), [#53](https://github.com/littlebitlabs/dbdr/issues/53) | A ClickHouse dump with `--format=sql` leaves out rows that share a sorting key; `native` and `portable` hold some rows twice | fixed (v0.23.2) | [research](0030-sql-dump-skips-duplicate-keys-research.md) | [design](0030-sql-dump-skips-duplicate-keys-design.md) |
| 31 | [#52](https://github.com/littlebitlabs/dbdr/issues/52) | A portable dump of PostgreSQL changes `numeric` values of 20 digits and more | fixed (v0.23.2) | [research](0031-portable-decimals-inexact-research.md) | [design](0031-portable-decimals-inexact-design.md) |
| 32 | [#57](https://github.com/littlebitlabs/dbdr/issues/57) | PostgreSQL: a schema dump also writes the views and tables of an extension, such as `pg_stat_statements`, and cannot be restored | fixed (v0.24.1) | [research](0032-extension-objects-research.md) | [design](0032-extension-objects-design.md) |
| 33 | [#58](https://github.com/littlebitlabs/dbdr/issues/58) | PostgreSQL: large objects are in no dump. The columns that hold their numbers are, and point at nothing after a restore | fixed (v0.25.1) | [research](0033-large-objects-research.md) | [design](0033-large-objects-design.md) |
| 34 | [#59](https://github.com/littlebitlabs/dbdr/issues/59) | PostgreSQL: a table load whose line is cut hangs, and one that is run again can double its rows, also on ClickHouse | fixed (v0.25.1) | [research](0034-interrupted-table-load-research.md) | [design](0034-interrupted-table-load-design.md) |
| 35 | [#60](https://github.com/littlebitlabs/dbdr/issues/60) | PostgreSQL 18.7: a schema dump of a database with a view cannot be restored | fixed (v0.25.3) | [research](0035-server-column-option-research.md) | [design](0035-server-column-option-design.md) |
| 36 | [#61](https://github.com/littlebitlabs/dbdr/issues/61) | PostgreSQL: a partitioned table and its partitions lose their owner, without a message | fixed (v0.25.3) | [research](0036-partition-owners-research.md) | [design](0036-partition-owners-design.md) |
| 37 | [#62](https://github.com/littlebitlabs/dbdr/issues/62) | A damaged or crafted dump file can crash a restore, or make it take all memory | fixed (v0.25.4) | [research](0037-unchecked-lengths-research.md) | [design](0037-unchecked-lengths-design.md) |

Bugs 1 to 4 were found on 2026-11-27, while every transcript in the
`book/` was checked against real ClickHouse 26.6 and Postgres 16
servers loaded with `book/volume-1-inside-dbdr/shop-database.sql`. Bug
5 was found on 2026-11-28, while checking the fix for bug 1. Bugs 6
to 8 were found the same day, while writing Volume II of the book. Bug
9 was found on 2026-12-03, while adding a `govulncheck` job to CI.
Bugs 10 to 16 were reported by a user on 2026-12-24, from runs of
v0.10.1 against ClickHouse 26.10.4 and PostgreSQL 18. All seven were
reproduced the same day against ClickHouse 26.10.39.10 and PostgreSQL
18.7.


The seven designs were approved the same day, with the recommended
option for each open decision: dump materialized-view data by default,
refuse to load into tables that hold rows unless `--append` is given,
and honour `--database` for a native archive. The fixes were
implemented and checked on 2026-12-24 by `go test ./...` and by
`scripts/integration.sh`, which gained one case per bug and passes all
16 of its cases on the same two server versions. Each design note ends
with an "As implemented" section that lists where the code differs from
the design and what was not tested.

Bugs 17 and 18 were found on 2026-12-25 by reading the code while a
list of requested features was checked against it, and reproduced the
same day against PostgreSQL 18.7. Both designs were approved that day
with their recommended options, and both fixes are checked by the
integration script (`pg-generated`, `pg-fk-cycle`) on PostgreSQL 17.10
and 18.

Bug 19 was found on 2026-12-25 while the dump's own report of what it
leaves out was checked, and reproduced on PostgreSQL 17.10. Its design
was approved on 2026-12-26 with the recommended options, and the fix is
checked by the integration case `pg-row-security` on PostgreSQL 17.10
and 18.

Bug 20 was found on 2026-12-29 by reading the code while encryption was
added, and reproduced the same day on ClickHouse 26.10.40.7 and
PostgreSQL 17.10. Its design was approved that day with the recommended
options, and the fix is checked by the integration case
`portable-missing-file` on both engines.

Bug 21 was found on 2026-12-29 while bug 20 was researched, and bug 22
the same day while incremental backups were tested. Both were reproduced
on ClickHouse 26.10.40.7 and PostgreSQL 17.10. Bug 23 was found while bug 22
was researched, and reproduced on ClickHouse 26.10.40.7, 24.8 and 22.8. The
three designs were approved that day after independent reviews. The fixes are
checked by the integration cases `portable-schemas`, `ch-mv-inner` and
`ch-mv-target`.

Bug 24 came with the fix for bug 20 and was found on 2026-12-29, by an
integration case run on macOS. Three independent reviews approved its
design that day.

Bug 29 was found on 2026-12-29 while bug 25 was researched, and reproduced
on ClickHouse 26.10.40.7 and 24.8 and PostgreSQL 17.10. Three independent
reviews approved its design that day, with changes. The fix is checked by
the integration case `hostile-names`.

Bug 30 was found on 2026-12-29 by an independent review of another design,
and reproduced that day on ClickHouse 26.10.40.7. The fix is checked by the
integration case `ch-duplicate-keys`. Bug 31 was found the same way, by two
reviews; it is checked by `pg-decimals`.

Bugs 27 and 28 were found on 2026-12-29 by restoring small tables of every
type in all directions. Two independent reviews of each design approved it
that day with changes. The fixes are checked by the integration cases
`portable-values`, `pg-not-valid` and `ch-materialized`.

Bug 26 was found on 2026-12-29 by checking two entries of "Known limitations",
and reproduced that day on ClickHouse 26.10.40.7 and PostgreSQL 17.10. Its
design was approved that day by three independent reviews, and the fix is
checked by the integration cases `ch-sql-types`, `pg-dotted-names`,
`pg-schema-complete` and `pg-reported`, on PostgreSQL 17.10 and 18.

Bug 32 was found on 2026-12-29 while bug 26 was fixed, and reproduced that day
on PostgreSQL 17.10. Three independent reviews approved its design that day,
with changes. The fix is checked by the integration case `pg-extension`, and
its part about `--add-drop-statement` by `pg-schema-complete`, on PostgreSQL
17.10 and 18.

Bug 25 was found on 2026-12-29 while bugs 22 and 23 were fixed, and
reproduced on ClickHouse 26.10.40.7 and 24.8. Three independent reviews
approved its design that day, with changes. The fix is checked by the
integration cases `ch-view-through`, `ch-view-refresh`, `ch-view-renamed`,
`ch-detached`, `ch-engines` and `portable-views`, which CI runs on both.

Bug 33 was found on 2026-12-29 while bug 26 was researched, and reproduced that
day on PostgreSQL 17.10 and 18. v0.24.1 names what is missing. Three independent
reviews approved the design that day, with changes. The fix is checked by the
integration cases `pg-large-objects` and, for what two more reviews found in it,
`pg-large-objects-faults`, on PostgreSQL 17.10 and 18.

Bug 34 was found on 2026-12-29 by the reviews of bug 33, and reproduced that day
on PostgreSQL 17.10. Three independent reviews approved its design on 2026-12-30,
with changes. The fix is checked by the integration cases `pg-load-cut`, on
PostgreSQL 17.10 and 18, and `ch-load-cut`, on ClickHouse
26.10.40.7 and 24.8.

Bugs 35 and 36 were found on 2026-12-30 by dumping and restoring the databases of a
real installation on PostgreSQL 18.7. The owner of the project approved both
fixes that day. They are checked by the integration case `pg-schema-complete` and,
for bug 35, by a unit test.

Bug 37 was found on 2026-12-30 while a dependency update was reviewed, and
reproduced that day. The owner of the project approved its design. The fix is
checked by the integration case `damaged-files`, by unit tests and by a fuzz test.
