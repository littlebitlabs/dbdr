# Chapter 7 — Running Unattended

A backup that someone has to remember to run isn't a backup. This
chapter turns everything in the earlier chapters into a job that runs
on a schedule and stops loudly when it fails. The script is
[`dbdr-backup.sh`](dbdr-backup.sh), next to this chapter. Copy it and
change the settings at the top.

## What the script does

```mermaid
graph TD
    L{"lock free?"} -->|no| X["exit 75"]
    L -->|yes| P["mkdir NAME-STAMP.partial"]
    P --> D["one dbdr run: schema and native data"]
    D --> V["dbdr verify: files against the manifest"]
    V --> C["SHA256SUMS"]
    C --> M["rename to NAME-STAMP"]
    M --> R["delete backups older than KEEP_DAYS"]
    D -->|fails| F["exit with dbdr's status; .partial kept, with its log"]
    V -->|fails| F
```
*Only a complete backup gets its final name. Old backups are deleted
only after a new one has succeeded.*

Each design choice is there for a reason from an earlier chapter:

| Line | Why |
|---|---|
| `set -euo pipefail` | any failure stops the run with a nonzero status |
| `umask 077` | owner-only files ([Chapter 3](03-protecting-dump-files.md)) |
| `DBDR_PASSWORD_FILE` | the password comes from a secret file, never the command line or the crontab |
| `TLS_MODE`, `TLS_CA` | TLS with certificate verification by default; `TLS_CA` for an internal CA ([Chapter 3](03-protecting-dump-files.md)) |
| `mkdir "$lock"` | two runs never write to the same place; `mkdir` is atomic, and works on macOS, where `flock` isn't installed |
| `$out.partial`, then `mv` | a directory without `.partial` is always complete; a `SIGKILL` can only ever leave a `.partial` behind |
| `ENCRYPT_TO` | the files are encrypted to a public key as they are written; the backup host can't read them back ([Chapter 3](03-protecting-dump-files.md)) |
| `--schema-output` | schema and data come from one run, and on Postgres from one snapshot |
| `--result-json` | a monitoring job reads the outcome, the error class and each table's row count without parsing log text |
| `dbdr verify` | the files are read back against the manifest dbdr wrote before the directory gets its final name |
| `SHA256SUMS` | the files can be checked before a restore, also without dbdr |
| retention last | a failing run never deletes the last good backups |
| exit `75` when locked | "temporary failure", so a scheduler can tell it apart from a real error |

## Running it

```
$ DB_NAME=shop BACKUP_ROOT=/var/backups/dbdr DBDR_PASSWORD_FILE=/run/secrets/dumper \
    TLS_CA=/etc/dbdr/ca.pem ./dbdr-backup.sh
2026-11-28T12:50:04Z dumping clickhouse database shop from localhost into /var/backups/dbdr/shop-20261128T125004Z
2026-11-28T12:50:05Z ok: 372K in /var/backups/dbdr/shop-20261128T125004Z
$ ls -l /var/backups/dbdr/shop-20261128T125004Z
-rw-------  SHA256SUMS
-rw-------  data.zip
-rw-------  dbdr.log
-rw-------  schema.sql
$ (cd /var/backups/dbdr/shop-20261128T125004Z && shasum -a 256 -c SHA256SUMS)
schema.sql: OK
data.zip: OK
```

For Postgres, set `ENGINE=postgres`. The same script, with the same
settings otherwise, was tested over verified TLS against both engines,
with a ClickHouse server on its secure ports and a Postgres role
allowed only `hostssl` connections.

To encrypt the backup, set `ENCRYPT_TO` to one or more public key files,
separated by spaces. The directory then holds `schema.sql.enc` and
`data.zip.enc`, and `SHA256SUMS` and the manifest cover those. No plain
file exists on the backup host at any time, not even in a `.partial`
directory. `dbdr verify` in the script needs no key.

When the password is wrong:

```
2026-11-28T12:50:17Z dumping clickhouse database shop from localhost into .../shop-20261128T125017Z
$ echo $?
1
$ ls /var/backups/dbdr
shop-20261128T125004Z
shop-20261128T125017Z.partial
$ tail -1 /var/backups/dbdr/shop-20261128T125017Z.partial/dbdr.log
dbdr: clickhouse: ping localhost:9000: code: 516, message: dumper: Authentication failed: ...
```

The good backup is untouched. The failed one is clearly marked, and
its log says why it failed. Delete `.partial` directories once you have
read them. The script leaves them alone on purpose.

## Scheduling

**cron.** Put the settings in a file only the backup user can read,
never in the crontab line itself:

```
# m h dom mon dow   command
15 2 * * *  . /etc/dbdr/shop.env && /usr/local/bin/dbdr-backup.sh >>/var/log/dbdr/shop.log 2>&1
```

**systemd.** A service unit plus a timer. `OnFailure=` gives you
alerting for free:

```ini
# /etc/systemd/system/dbdr-shop.service
[Unit]
OnFailure=notify-oncall@%n.service

[Service]
Type=oneshot
User=dbdr
EnvironmentFile=/etc/dbdr/shop.env
ExecStart=/usr/local/bin/dbdr-backup.sh
SuccessExitStatus=75

# /etc/systemd/system/dbdr-shop.timer
[Timer]
OnCalendar=*-*-* 02:15:00
Persistent=true
[Install]
WantedBy=timers.target
```

**Kubernetes.** A `CronJob` with `concurrencyPolicy: Forbid`, the
password mounted from a `Secret` as a file, and `DBDR_PASSWORD_FILE`
pointing at it. Write to a volume that outlives the pod, and give the
job's failure an alert like any other.

## Alerting

Alert on these three things, and nothing else:

1. **The job exited nonzero.** Any status other than 0 or 75.
2. **No new complete backup for longer than the interval.** This catches
   the job that silently stopped running, which an exit-status alert
   never sees.
3. **The backup shrank sharply** compared with the previous one. This
   catches the missing-privilege trap in
   [Chapter 2](02-least-privilege.md), where a dump succeeds without some
   of its tables.

## Ask before the first run

`--dry-run` connects, writes nothing, and says whether the job could
run: the login, the grants it needs, the server's version, and the
estimated size against the free space in `BACKUP_ROOT`. Run it once when
you set the job up, and again after any change to the user's grants:

```sh
dbdr -e=postgres -hn=db1 -un=dumper -db=shop --password-file=/run/secrets/dbdr \
  --only=data -fmt=native -o=/backups/shop/data.zip --dry-run
```

It exits with status 4 if a check fails. The same flag on `dbdr
restore` checks the destination: grants, that the tables to load are
empty, and that the destination is not older than the server the dump
came from.

## Test the restore, not just the backup

On a schedule, at least monthly, restore the latest backup into a
scratch server and run the checks from
[Chapter 6](06-proving-a-restore.md). For an encrypted backup, do it with
the key you would use in an emergency. A backup that has never been
restored is a hope, not a backup. Record the date and result of each
test. An auditor will ask (SOC 2 A1.2, FedRAMP CP-4 and CP-9).

## Exercises

**Exercise 7-1.** Set `ENCRYPT_TO` to two keys and run the script.
`SHA256SUMS` covers the encrypted files. What would you lose if it
covered the plain ones instead? Then write the monthly check that each
of the two private keys still opens the newest backup.

**Exercise 7-2.** Add the "backup shrank" check from the alerting
section to the script itself: compare the new `data.zip` with the last
complete backup, and exit with a distinct status if it is under half
the size.

**Exercise 7-3.** Write the monthly restore test as a second script
that picks the newest complete backup, restores it into a scratch
database, profiles one table, and drops the database again.
