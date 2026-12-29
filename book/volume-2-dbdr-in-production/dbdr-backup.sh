#!/usr/bin/env bash
#
# dbdr-backup.sh -- a scheduled backup of one database with dbdr.
#
# The example script for Volume II, Chapter 6 (Running Unattended). Copy
# it, then change the settings below. It:
#   - takes a schema dump and a native data dump into a new,
#     timestamped directory, readable only by the user running it;
#   - encrypts both to the public keys in ENCRYPT_TO, if that is set, as
#     they are written: no plain file ever exists on this host;
#   - writes a SHA-256 manifest of everything it produced;
#   - refuses to run while another copy of itself is running;
#   - removes backups older than KEEP_DAYS, but only after this run has
#     succeeded;
#   - exits non-zero on any failure, so the scheduler (cron, systemd, a
#     Kubernetes CronJob) can alert on it.
#
# The password is never on the command line: it is read from the file
# named by DBDR_PASSWORD_FILE (for example, a mounted secret) by dbdr
# itself (--password-file), so it is not in this script's environment
# either. The file must be readable by its owner only.

set -euo pipefail
umask 077                         # dumps contain real data: owner-only files

# --- settings -------------------------------------------------------
ENGINE="${ENGINE:-clickhouse}"    # clickhouse | postgres
DB_HOST="${DB_HOST:-localhost}"
DB_PORT="${DB_PORT:-}"            # empty: dbdr's default for ENGINE
DB_USER="${DB_USER:-dumper}"      # a read-only user; see Chapter 2
DB_NAME="${DB_NAME:?set DB_NAME}"
HTTP_PORT="${HTTP_PORT:-}"        # ClickHouse native data; empty: 8443 with TLS
TLS_MODE="${TLS_MODE:-verify-full}" # verify-full | require | disable
TLS_CA="${TLS_CA:-}"              # PEM file of the CA that signed the server cert
BACKUP_ROOT="${BACKUP_ROOT:?set BACKUP_ROOT}"
KEEP_DAYS="${KEEP_DAYS:-14}"
ENCRYPT_TO="${ENCRYPT_TO:-}"      # public key files (PEM), separated by spaces; empty: plain files
DBDR="${DBDR:-dbdr}"
: "${DBDR_PASSWORD_FILE:?set DBDR_PASSWORD_FILE}"
# ---------------------------------------------------------------------

log() { printf '%s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" >&2; }

mkdir -p "$BACKUP_ROOT"
lock="$BACKUP_ROOT/.lock"
if ! mkdir "$lock" 2>/dev/null; then
	log "another backup is running (lock $lock exists); exiting"
	exit 75 # EX_TEMPFAIL: the scheduler can retry later
fi
trap 'rmdir "$lock"' EXIT

stamp="$(date -u +%Y%m%dT%H%M%SZ)"
out="$BACKUP_ROOT/$DB_NAME-$stamp"
work="$out.partial"
mkdir "$work"

conn=(-e="$ENGINE" -hn="$DB_HOST" -un="$DB_USER" -db="$DB_NAME" --tls="$TLS_MODE" --password-file="$DBDR_PASSWORD_FILE")
[[ -n "$DB_PORT" ]] && conn+=(-pn="$DB_PORT")
[[ -n "$TLS_CA" ]] && conn+=(--tls-ca="$TLS_CA")
native=(--only=data -fmt=native --compress=zip)
[[ "$ENGINE" == clickhouse && -n "$HTTP_PORT" ]] && native+=(--http-port="$HTTP_PORT")
enc=""
for key in $ENCRYPT_TO; do
	native+=(--encrypt-to="$key")
	enc=".enc"
done

log "dumping $ENGINE database $DB_NAME from $DB_HOST into $out"
# One run writes schema and data: on Postgres both then come from one
# snapshot. dbdr writes data.zip.manifest.json beside them, with each
# table's row count and each file's size and SHA-256, and
# result.json, which a monitoring job can read.
"$DBDR" "${conn[@]}" "${native[@]}" --schema-output="$work/schema.sql" -o="$work/data.zip" \
	--result-json="$work/result.json" 2>>"$work/dbdr.log"

# Read the files back against the manifest before calling this a backup.
"$DBDR" verify "$work/data.zip.manifest.json" >>"$work/dbdr.log" 2>&1

(cd "$work" && shasum -a 256 "schema.sql$enc" "data.zip$enc" data.zip.manifest.json >SHA256SUMS)

# Only a complete backup gets its final name. A directory still ending in
# .partial was interrupted, and is never mistaken for a good one.
mv "$work" "$out"
log "ok: $(du -sh "$out" | cut -f1) in $out"

# Retention, last: a failed run above never deletes older good backups.
find "$BACKUP_ROOT" -maxdepth 1 -type d -name "$DB_NAME-*" ! -name '*.partial' \
	-mtime +"$KEEP_DAYS" -print -exec rm -rf {} + | sed 's/^/pruned: /' >&2
