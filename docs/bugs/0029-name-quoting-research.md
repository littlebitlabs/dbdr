# 0029 — Security: a name can put its own SQL into a dump (research)

Issue: none, on purpose, until the fix is released. Found while bug 0025 was
researched. Reproduced on 2026-12-29 with dbdr built from `8cde15d`
(v0.23.1) on ClickHouse 26.10.40.7 and 24.8, and PostgreSQL 17.10. Line
numbers are of that commit.

## Summary

**Severity: high (security).** The names of tables and columns, and some
strings, go into dump files and into dbdr's own statements without all the
escapes they need.

- **Who can use it:** anyone who may create or rename a table or a column at
  the source.
- **Against whom:** whoever replays or restores the dump, with that person's
  rights at the destination. With `psql` it is worse: a name can run a shell
  command on the computer where `psql` runs.
- **What it looks like:** the dump and the replay exit 0.

The same faults lose rows without any bad intent, if a ClickHouse name has a
backslash.

| Fault | Seen |
|---|---|
| 1. ClickHouse: a backslash in a name is not escaped | a table was dropped at the replay; 100 rows lost with exit 0; dumps and restores that fail |
| 2. Both engines: a line break in a name ends a `--` comment | ClickHouse: a table was dropped. PostgreSQL: `psql` ran a shell command |
| 3. PostgreSQL: a backslash in a string, if the server has `standard_conforming_strings` off | the string ends early; seen on the server, not run as an attack |
| 4. ClickHouse: a String that is not UTF-8 is changed in an SQL dump | `FF 80` came back as `EF BF BD EF BF BD`, exit 0 |
| 5. ClickHouse: the driver misreads names | portable restores fail; for some names the values would go by position |
| 6. A `/` in the name of a database | wrong entries in a native archive; a file in another directory |

## 1. A backslash in a ClickHouse name

A backslash is an escape inside backticks. `quoteIdent`
(`internal/dumper/clickhouse/schema.go:87`) only doubled backticks, so the
server read another name:

| Name | native | sql | portable |
|---|---|---|---|
| table `a\b` | dump fails | dump fails | dump fails |
| tables `x\y` (3 rows) and `x\\y` (100 rows) | **exit 0; 6 and 0 rows restored, 100 lost** | dump exit 0; the replay fails | dump exit 0; the restore fails |
| column `c\n`, sort key `k\t` | correct | dump exit 0, **replay fails** | dump exit 0, **restore fails** |
| table `tail\` | dump fails | dump fails | dump fails |

A column called ``c\`) VALUES (5,5); DROP TABLE h3.victim SYNC; --`` ends its
quotes early. The dump exits 0 and holds

```sql
INSERT INTO `h3`.`z` (`n`, `c\``) VALUES (5,5); DROP TABLE h3.victim SYNC; --`) VALUES (1,1,1);
```

and `clickhouse-client` dropped the table. dbdr's own statements were built
the same way.

- `quoteLiteralCH` (`xportable.go:516`) escaped only quotes. A comment
  `back\slash \n quote' end\` came back changed, with dbdr's origin mark
  stuck to it, and could end early in the same way.
- `unquoteIdent` (`introspect.go:174`) and `schemaDatabase`
  (`cmd/dbdr/restore.go:377`) undid only doubled backticks: `--database=h\d`
  would be refused for a schema file of that database.
- `splitTopLevelExpressions` (`data.go:58`) did not know quotes: a key column
  `a,b` was cut in two.

**What the server writes and reads.** The same on both versions, tried for
every byte. Between backticks it writes `\0 \b \t \n \f \r \\` and `` \` ``,
and every other byte as it is, also one that is not UTF-8. It reads these,
`\a \e \v`, `\xHH`, and `\N` as nothing; before a control character or one of
`` " ' / = \ ` `` the backslash falls away; before anything else it stays.

## 2. Line breaks in comments

The comment above each statement held the name as it is
(`clickhouse/schema.go:53`; `banner` in `postgres/schemafile.go`), and so did
the notes on cycles (`clickhouse/clickhouse.go:262`,
`postgres/schemafile.go:366`, `:371`). What follows a line break in the name
is then a line of its own:

```sql
-- Table: s29.nl
DROP TABLE default.canary;-- (MergeTree)
```

`clickhouse-client` dropped the table. On PostgreSQL a table called
`"nl⏎\! touch /tmp/canary29⏎--"` made `psql` run `touch`: a line that starts
with `\!` goes to the shell. Two places (`:306`, `:317`) replaced `\n` but
not `\r`, which also ends a comment for PostgreSQL.

## 3. PostgreSQL strings

`quoteLiteral` (`postgres/ddl.go:247`) doubled quotes and left backslashes.
That is right only if `standard_conforming_strings` is on, which the schema
file did not say. If it is off, `'a\''` does not end where dbdr meant.
`quoteIdent` is right: a backslash has no meaning in a PostgreSQL name.

## 4. Strings that are not UTF-8

`quoteString` (`clickhouse/format.go:104`) went through a string by
characters, and a byte that is not part of one became U+FFFD. It also writes
the values of String columns in an SQL dump, so **binary data in String
columns was changed without a word**. Native and portable data do not use it.

## 5. What the ClickHouse driver does with names

- It finds the column list of an `INSERT` with a pattern that knows neither
  quotes nor escapes. A portable restore of a column with a backtick failed
  (``missing columns in requested order: [b`q]``); a column `a(b` hides the
  list, and the values would go by position.
- It replaces `$1`, `?`, `@name` and `{name:type}` anywhere in a query with
  parameters, in a quoted name too. The SQL dump had such queries.

## 6. Names in paths and archives

- `<database>/<table>.native` in an archive was cut at the first `/`: the
  rows of database `a/b` were taken for database `a`.
- The name of a database went into file names as it is
  (`compress.InsertSuffix`, the default `--output`), so `../b` led to another
  directory. The files are written with the rights of whoever dumps.
- PostgreSQL tables are named `schema.table` in archives: `"x"."y.z"` and
  `"x.y"."z"` are the same entry, and a restore looked for the first.

## Other places looked at

| Place | Result |
|---|---|
| HTTP query parameters | safe: `url.Values` |
| `ATTACH`, `DETACH`, `TRUNCATE`, `EXISTS`, grants checks | through `quoteIdent`: part of fault 1 |
| Partition and query ids | safe: `quoteString` |
| Look-ups in `system.*` and `pg_catalog` | safe: parameters or `quoteString` |
| Settings | safe: numbers only |
| `ON CLUSTER` | not used |
| Definitions that a server writes itself | safe |
| `CREATE DATABASE "a""b"` read back by dbdr | wrong name; fixed |
| Names of portable data files | `/` and `\` were escaped; NUL was not |
| Entries of an archive | never unpacked to disk |
| Messages on the terminal | names as they are, with escape sequences |
| JSON files | safe, but JSON has no bytes that are not UTF-8 |

## Dumps made before the fix

**A restore cannot notice them.** What a name put into a file is well formed
SQL, like the rest. An SQL file with data is replayed by `clickhouse-client`
or `psql`, and dbdr never sees it.
