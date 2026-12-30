#!/usr/bin/env bash
# Integration harness for dbdr: real servers, real round trips.
#
# Loads the book's shop fixture (book/volume-1-inside-dbdr/shop-database.sql)
# into a throwaway ClickHouse and Postgres source, dumps it every way dbdr
# supports, restores each dump into a fresh throwaway destination, and
# compares row counts, sums and (same engine) a checksum on both sides.
# See book Volume I, Chapter 8.
#
# Needs: bash, docker, go, python3, openssl, curl. Run from anywhere:
#
#   scripts/integration.sh            # run every case, remove containers
#   scripts/integration.sh --keep     # leave the containers up afterwards
#   scripts/integration.sh ch-sql pg-portable-ch   # run only these cases
#
# Cases: ch-sql ch-native ch-portable-ch ch-portable-pg
#        pg-native pg-portable-pg pg-portable-ch
#   and one per fixed bug, each with its own small databases (it_*):
#        ch-native-memory ch-native-failed-read        (bugs 0014, 0011)
#        ch-null-key pg-null-key                       (bug 0012)
#        ch-duplicate-keys                             (bug 0030)
#        pg-decimals                                   (bug 0031)
#        ch-native-faults                              (bug 0010)
#        ch-mv-history                                 (bug 0013)
#        ch-mv-inner                                   (bug 0022)
#        ch-mv-target                                  (bug 0023)
#        hostile-names                                 (bug 0029)
#        ch-view-through ch-view-refresh ch-view-renamed
#        ch-detached ch-engines portable-views         (bug 0025)
#        ch-restore-beside pg-restore-beside           (bug 0015)
#        pg-partitions                                 (bug 0016)
#        pg-generated                                  (bug 0017)
#        pg-fk-cycle                                   (bug 0018)
#        portable-missing-file                         (bug 0020)
#        portable-schemas                              (bug 0021)
#        portable-values                               (bugs 0027, 0028)
#        pg-not-valid ch-materialized                  (bug 0028)
#   and one per feature:
#        pg-password-file                              (issue #26)
#        pg-left-out                                   (issue #39)
#        ch-writes-during-dump                         (issue #25)
#        table-filter                                  (issue #27)
#        pg-snapshot                                   (issue #22)
#        manifest-verify                               (issue #21)
#        exit-codes                                    (issue #31)
#        dry-run                                       (issue #29)
#        pg-objects                                    (issue #23)
#        pg-load-order                                 (issue #24)
#        pg-row-security                               (bug 0019)
#        ch-encrypt pg-encrypt                         (issue #28)
#        s3-formats s3-failures                        (issue #37)
#        resume-dump resume-restore                    (issue #36)
#        ch-incremental pg-incremental                 (issue #35)
#        ch-sql-types pg-dotted-names pg-schema-complete
#        pg-reported                                   (bug 0026)
#        pg-extension                                  (bug 0032)
#        pg-large-objects pg-large-objects-faults      (bug 0033)
#        pg-not-owner                                  (bugs 0026, 0032)
#        pg-load-cut ch-load-cut                       (bug 0034)
#        damaged-files                                 (bug 0037)
#        tls-client-cert                               (--tls-cert, --tls-key)
#        pg-vector   (needs pgvector in the Postgres image; issue #32)
#
# Environment overrides:
#   CH_IMAGE   ClickHouse image   (default clickhouse/clickhouse-server:26.10.40.7)
#   PG_IMAGE   Postgres image     (default postgres:17.10-alpine)
#   PG_DST_IMAGE  that of the destination (default PG_IMAGE); pg-not-owner
#                 also checks a source of 18 with a destination of 17
#   IT_REQUIRE_VECTOR=1  fail pg-vector, not skip it, if the Postgres
#                        image has no pgvector (CI sets it for the
#                        pgvector/pgvector image)
#   IT_PORT_BASE  first of 10 host ports to use (default 19000); the 7th is
#                 the fault proxy's (scripts/faultproxy), used by some cases,
#                 the 8th the S3 server's, the last two those of the
#                 servers of tls-client-cert
#   IT_OLD_DBDR   a dbdr v0.23.1, for the checks that an older one loads or
#                 refuses new dumps; without it they are skipped
#   MINIO_BIN     the MinIO program the s3 cases run (default: built from
#                 its source, version MINIO_VERSION below, which takes a
#                 minute or two the first time; its publisher no longer
#                 offers container images)
#   IT_NAME       prefix of the container names (default dbdr-it). With
#                 another prefix and port base, two runs can go side by
#                 side, as scripts/ci-local.sh does
#
# Containers are named $IT_NAME-*; only those are ever started or removed.
# Every server listens on 127.0.0.1 only and has no TLS, so dbdr runs with
# --tls=disable (tls-client-cert starts its own, which have). The password
# below is a throwaway test value.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
FIXTURE="$ROOT/book/volume-1-inside-dbdr/shop-database.sql"

CH_IMAGE="${CH_IMAGE:-clickhouse/clickhouse-server:26.10.40.7}"
PG_IMAGE="${PG_IMAGE:-postgres:17.10-alpine}"
PG_DST_IMAGE="${PG_DST_IMAGE:-$PG_IMAGE}"
# Below the ports Linux (32768 and up) and macOS (49152 and up) hand to
# outgoing connections: one of those, even closed a minute ago, keeps a
# server from listening on its port.
BASE="${IT_PORT_BASE:-19000}"
IT_NAME="${IT_NAME:-dbdr-it}"

CH_SRC_TCP=$((BASE + 0)); CH_SRC_HTTP=$((BASE + 1))
CH_DST_TCP=$((BASE + 2)); CH_DST_HTTP=$((BASE + 3))
PG_SRC=$((BASE + 4));     PG_DST=$((BASE + 5))
PROXY=$((BASE + 6));      S3_PORT=$((BASE + 7))
TLS_PORT=$((BASE + 8));   TLS_HTTPS=$((BASE + 9))
MINIO_VERSION="v0.0.0-20260212201848-7aac2a2c5b7c"

PASSWORD="dbdr-it-throwaway"
export DBDR_PASSWORD="$PASSWORD"

KEEP=0
CASES=()
for arg in "$@"; do
  case "$arg" in
    --keep) KEEP=1 ;;
    -h|--help) sed -n '2,80p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) CASES+=("$arg") ;;
  esac
done
ALL_CASES=(ch-sql ch-native ch-portable-ch ch-portable-pg pg-native pg-portable-pg pg-portable-ch
  ch-native-memory ch-native-failed-read ch-null-key pg-null-key ch-duplicate-keys pg-decimals ch-native-faults
  ch-mv-history ch-restore-beside pg-restore-beside pg-partitions
  pg-generated pg-fk-cycle pg-password-file pg-left-out ch-writes-during-dump table-filter pg-snapshot manifest-verify exit-codes dry-run
  pg-objects pg-load-order pg-row-security load-limits pg-vector ch-encrypt pg-encrypt
  s3-formats s3-failures resume-dump resume-restore ch-incremental pg-incremental
  portable-missing-file portable-schemas ch-mv-inner ch-mv-target hostile-names
  portable-values pg-not-valid ch-materialized
  ch-sql-types pg-dotted-names pg-schema-complete pg-reported pg-extension pg-not-owner pg-large-objects pg-large-objects-faults pg-load-cut ch-load-cut
  ch-view-through ch-view-refresh ch-view-renamed ch-detached ch-engines portable-views portable-again tls-client-cert damaged-files)
[ ${#CASES[@]} -eq 0 ] && CASES=("${ALL_CASES[@]}")
for c in "${CASES[@]}"; do
  [[ " ${ALL_CASES[*]} " == *" $c "* ]] || { echo "unknown case: $c" >&2; exit 2; }
done

WORK="$(mktemp -d "${TMPDIR:-/tmp}/dbdr-it.XXXXXX")"
CONTAINERS=($IT_NAME-ch-src $IT_NAME-ch-dst $IT_NAME-pg-src $IT_NAME-pg-dst $IT_NAME-tls)

PROXY_PID=""
stop_proxy() {
  if [ -n "$PROXY_PID" ]; then
    kill "$PROXY_PID" 2>/dev/null || true
    wait "$PROXY_PID" 2>/dev/null || true
    PROXY_PID=""
  fi
}

S3_PID=""
stop_s3() {
  if [ -n "$S3_PID" ]; then
    kill "$S3_PID" 2>/dev/null || true
    wait "$S3_PID" 2>/dev/null || true
    S3_PID=""
  fi
}

cleanup() {
  stop_proxy
  stop_s3
  if [ "$KEEP" -eq 0 ]; then
    docker rm -fv "${CONTAINERS[@]}" >/dev/null 2>&1 || true
    rm -rf "$WORK"
  else
    echo "kept containers ${CONTAINERS[*]} and work dir $WORK"
  fi
}
trap cleanup EXIT

log() { printf '\n==> %s\n' "$*"; }

# ---------------------------------------------------------------- servers

start_servers() {
  docker rm -fv "${CONTAINERS[@]}" >/dev/null 2>&1 || true
  for side in src dst; do
    local tcp http
    if [ "$side" = src ]; then tcp=$CH_SRC_TCP http=$CH_SRC_HTTP; else tcp=$CH_DST_TCP http=$CH_DST_HTTP; fi
    docker run -d --name "$IT_NAME-ch-$side" \
      -p "127.0.0.1:$tcp:9000" -p "127.0.0.1:$http:8123" \
      -e CLICKHOUSE_USER=default -e CLICKHOUSE_PASSWORD="$PASSWORD" \
      -e CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT=1 \
      --ulimit nofile=262144:262144 "$CH_IMAGE" >/dev/null
  done
  docker run -d --name $IT_NAME-pg-src -p "127.0.0.1:$PG_SRC:5432" \
    -e POSTGRES_PASSWORD="$PASSWORD" "$PG_IMAGE" >/dev/null
  docker run -d --name $IT_NAME-pg-dst -p "127.0.0.1:$PG_DST:5432" \
    -e POSTGRES_PASSWORD="$PASSWORD" "$PG_DST_IMAGE" >/dev/null

  for c in $IT_NAME-ch-src $IT_NAME-ch-dst; do wait_for "$c" ch_q "$c" "SELECT 1"; done
  for c in $IT_NAME-pg-src $IT_NAME-pg-dst; do wait_for "$c" pg_q "$c" postgres "SELECT 1"; done
}

wait_for() {
  local name="$1"; shift
  for _ in $(seq 1 60); do
    if "$@" >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  echo "server $name did not become ready" >&2
  docker logs "$name" 2>&1 | tail -20 >&2
  exit 1
}

# ch_q <container> <query>    -- one value per line, tab-separated
# (stdin is closed: with it open, an INSERT ... VALUES waits for more rows)
ch_q() { docker exec -i "$1" clickhouse-client --password "$PASSWORD" --query "$2" </dev/null; }
# ch_multi <container> < file
ch_multi() { docker exec -i "$1" clickhouse-client --password "$PASSWORD" --multiquery; }
# pg_q <container> <database> <query>
pg_q() { docker exec -i "$1" psql -X -v ON_ERROR_STOP=1 -U postgres -d "$2" -Atc "$3"; }

# ---------------------------------------------------------------- fixture

load_fixture() {
  log "loading the shop fixture"
  # The fixture holds both halves; split it at the Postgres banner.
  awk '/^-- Postgres$/{exit} {print}' "$FIXTURE" | sed '$d' > "$WORK/shop-clickhouse.sql"
  awk 'p{print} /^-- Postgres$/{p=1}' "$FIXTURE" | sed '1d' > "$WORK/shop-postgres.sql"
  ch_multi $IT_NAME-ch-src < "$WORK/shop-clickhouse.sql"
  docker exec -i $IT_NAME-pg-src psql -X -q -v ON_ERROR_STOP=1 -U postgres -d postgres \
    < "$WORK/shop-postgres.sql" >/dev/null
}

# ---------------------------------------------------------------- dbdr

build_dbdr() {
  log "building dbdr"
  (cd "$ROOT" && go build -o "$WORK/dbdr" ./cmd/dbdr && go build -o "$WORK/faultproxy" ./scripts/faultproxy)
}

# start_proxy <upstream port> <mode> [after bytes] [argument...] -- listens on $PROXY.
# Only ever one at a time; stop_proxy ends the one this script started.
start_proxy() {
  stop_proxy
  local args=(-listen="$PROXY" -upstream="$1" -mode="$2")
  [ -n "${3:-}" ] && args+=(-after="$3" "${@:4}")
  "$WORK/faultproxy" "${args[@]}" 2>>"$WORK/faultproxy.log" &
  PROXY_PID=$!
  for _ in $(seq 1 50); do
    kill -0 "$PROXY_PID" 2>/dev/null || break # another one may have the port
    if (exec 3<>"/dev/tcp/127.0.0.1/$PROXY") 2>/dev/null; then return 0; fi
    sleep 0.1
  done
  echo "fault proxy did not start; its log:" >&2; cat "$WORK/faultproxy.log" >&2; return 1
}

# expect_fail <label> <text the output must contain> <command...>
# The command must exit non-zero and say why.
expect_fail() {
  local label="$1" needle="$2"; shift 2
  local out rc=0
  out="$("$@" 2>&1)" || rc=$?
  if [ $rc -eq 0 ]; then echo "FAIL $label: expected a non-zero exit, got 0" >&2; return 1; fi
  if [[ "$out" != *"$needle"* ]]; then
    echo "FAIL $label: output does not mention [$needle]:" >&2; echo "$out" | tail -5 >&2; return 1
  fi
  echo "ok   $label (refused: $needle)"
}

# peak_mib <command...> -- runs the command and prints its peak resident
# memory in MiB. /usr/bin/time reports bytes on macOS and KiB on Linux.
peak_mib() {
  local log="$WORK/time.log"
  if [ "$(uname)" = Darwin ]; then
    /usr/bin/time -l "$@" >/dev/null 2>"$log" || { tail -5 "$log" >&2; return 1; }
    awk '/maximum resident set size/ {printf "%d\n", $1/1048576}' "$log"
  else
    /usr/bin/time -v "$@" >/dev/null 2>"$log" || { tail -5 "$log" >&2; return 1; }
    awk -F: '/Maximum resident set size/ {printf "%d\n", $2/1024}' "$log"
  fi
}

# dbdr wrappers: every server here is local and has no TLS.
dbdr_ch_src() { "$WORK/dbdr" -un=default -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable "$@"; }
dbdr_pg_src() { "$WORK/dbdr" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable "$@"; }
restore_ch_dst() { "$WORK/dbdr" restore -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable "$@"; }
restore_pg_dst() { "$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable "$@"; }

reset_destinations() {
  ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS shop SYNC" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS shop WITH (FORCE)" >/dev/null
}

# ---------------------------------------------------------------- totals
#
# Each "totals" function prints name=value lines, one per total, so a
# mismatch names exactly which total is wrong.

# Same-engine ClickHouse: counts, sums, and a whole-table checksum.
ch_totals_full() {
  ch_q "$1" "
    SELECT 'products.count', toString(count()) FROM shop.products
    UNION ALL SELECT 'products.checksum', toString(sum(cityHash64(*))) FROM shop.products
    UNION ALL SELECT 'orders.count', toString(count()) FROM shop.orders
    UNION ALL SELECT 'orders.units', toString(sum(qty)) FROM shop.orders
    UNION ALL SELECT 'orders.null_customers', toString(countIf(customer IS NULL)) FROM shop.orders
    UNION ALL SELECT 'orders.checksum', toString(sum(cityHash64(*))) FROM shop.orders
    UNION ALL SELECT 'daily_units.days', toString(uniqExact(day)) FROM shop.daily_units
    UNION ALL SELECT 'daily_units.units', toString(sum(units)) FROM shop.daily_units
    UNION ALL SELECT 'big_orders.count', toString(count()) FROM shop.big_orders
  " | tr '\t' '=' | sort
}

# ClickHouse source as seen through the portable format: values only,
# since column types change on the way through another engine.
ch_totals_portable() {
  ch_q "$1" "
    SELECT 'products.count', toString(count()) FROM shop.products
    UNION ALL SELECT 'products.price_sum', toString(sum(price)) FROM shop.products
    UNION ALL SELECT 'orders.count', toString(count()) FROM shop.orders
    UNION ALL SELECT 'orders.units', toString(sum(qty)) FROM shop.orders
    UNION ALL SELECT 'orders.id_sum', toString(sum(id)) FROM shop.orders
    UNION ALL SELECT 'orders.null_customers', toString(countIf(customer IS NULL)) FROM shop.orders
    UNION ALL SELECT 'daily_units.days', toString(uniqExact(day)) FROM shop.daily_units
    UNION ALL SELECT 'daily_units.units', toString(sum(units)) FROM shop.daily_units
  " | tr '\t' '=' | sort
}

pg_totals_portable_from_ch() {
  pg_q "$1" shop "
    SELECT 'products.count=' || count(*) FROM products
    UNION ALL SELECT 'products.price_sum=' || trim_scale(sum(price)) FROM products
    UNION ALL SELECT 'orders.count=' || count(*) FROM orders
    UNION ALL SELECT 'orders.units=' || sum(qty) FROM orders
    UNION ALL SELECT 'orders.id_sum=' || sum(id) FROM orders
    UNION ALL SELECT 'orders.null_customers=' || count(*) FILTER (WHERE customer IS NULL) FROM orders
    UNION ALL SELECT 'daily_units.days=' || count(DISTINCT day) FROM daily_units
    UNION ALL SELECT 'daily_units.units=' || sum(units) FROM daily_units
  " | sort
}

# Same-engine Postgres: counts, sums, an md5 over ordered rows, and the
# sequence/identity counters (the next id must not collide).
pg_totals_full() {
  pg_q "$1" shop "
    SELECT 'products.count=' || count(*) FROM products
    UNION ALL SELECT 'products.checksum=' || md5(string_agg(t::text, '|' ORDER BY id)) FROM products t
    UNION ALL SELECT 'customers.count=' || count(*) FROM customers
    UNION ALL SELECT 'customers.checksum=' || md5(string_agg(t::text, '|' ORDER BY id)) FROM customers t
    UNION ALL SELECT 'orders.count=' || count(*) FROM orders
    UNION ALL SELECT 'orders.units=' || sum(qty) FROM orders
    UNION ALL SELECT 'orders.checksum=' || md5(string_agg(t::text, '|' ORDER BY id)) FROM orders t
    UNION ALL SELECT 'daily_units.days=' || count(*) FROM daily_units
    UNION ALL SELECT 'daily_units.units=' || sum(units) FROM daily_units
    UNION ALL SELECT 'big_orders.count=' || count(*) FROM big_orders
    UNION ALL SELECT 'seq.products=' || last_value FROM products_id_seq
    UNION ALL SELECT 'seq.orders=' || last_value FROM orders_id_seq
    UNION ALL SELECT 'seq.customers=' || last_value FROM customers_id_seq
  " | sort
}

# Postgres source as seen through the portable format. Portable moves
# tables and rows, not views, so only tables are compared.
pg_totals_portable() {
  pg_q "$1" shop "
    SELECT 'products.count=' || count(*) FROM products
    UNION ALL SELECT 'products.price_sum=' || trim_scale(sum(price)) FROM products
    UNION ALL SELECT 'customers.count=' || count(*) FROM customers
    UNION ALL SELECT 'customers.id_sum=' || sum(id) FROM customers
    UNION ALL SELECT 'orders.count=' || count(*) FROM orders
    UNION ALL SELECT 'orders.units=' || sum(qty) FROM orders
    UNION ALL SELECT 'orders.id_sum=' || sum(id) FROM orders
    UNION ALL SELECT 'orders.customer_id_sum=' || sum(customer_id) FROM orders
    UNION ALL SELECT 'orders.epoch_sum=' || sum(extract(epoch FROM placed_at))::bigint FROM orders
  " | sort
}

ch_totals_portable_from_pg() {
  ch_q "$1" "
    SELECT 'products.count', toString(count()) FROM shop.products
    UNION ALL SELECT 'products.price_sum', toString(sum(price)) FROM shop.products
    UNION ALL SELECT 'customers.count', toString(count()) FROM shop.customers
    UNION ALL SELECT 'customers.id_sum', toString(sum(id)) FROM shop.customers
    UNION ALL SELECT 'orders.count', toString(count()) FROM shop.orders
    UNION ALL SELECT 'orders.units', toString(sum(qty)) FROM shop.orders
    UNION ALL SELECT 'orders.id_sum', toString(sum(id)) FROM shop.orders
    UNION ALL SELECT 'orders.customer_id_sum', toString(sum(customer_id)) FROM shop.orders
    UNION ALL SELECT 'orders.epoch_sum', toString(sum(toUnixTimestamp(placed_at))) FROM shop.orders
  " | tr '\t' '=' | sort
}

# The fixture's documented totals (book, Chapter 8). Checked on the
# sources so a broken fixture load can't pass as a matching round trip.
check_fixture_totals() {
  local got
  got="$(ch_q $IT_NAME-ch-src "SELECT count(), sum(qty), uniqExact(order_date), uniqExact(product_id), uniqExact(customer) FROM shop.orders" | tr '\t' ' ')"
  expect_eq "fixture (clickhouse) orders/units/days/products/customers" "250000 1749985 250 4 500" "$got"
  got="$(pg_q $IT_NAME-pg-src shop "SELECT count(*) || ' ' || sum(qty) || ' ' || count(DISTINCT placed_at::date) || ' ' || count(DISTINCT product_id) || ' ' || count(DISTINCT customer_id) FROM orders")"
  expect_eq "fixture (postgres) orders/units/days/products/customers" "250000 1749985 250 4 500" "$got"
}

FAILED=()
PASSED=()

expect_eq() {
  if [ "$2" != "$3" ]; then
    echo "FAIL $1: expected [$2], got [$3]" >&2
    return 1
  fi
}

# compare <case> <source totals> <destination totals>
compare() {
  local name="$1" want="$2" got="$3"
  if [ "$want" = "$got" ]; then
    echo "ok   $name ($(echo "$want" | wc -l | tr -d ' ') totals match)"
    return 0
  fi
  echo "FAIL $name: totals differ (< source, > destination):" >&2
  diff <(echo "$want") <(echo "$got") | grep '^[<>]' >&2 || true
  return 1
}

# ---------------------------------------------------------------- cases

case_ch-sql() {
  dbdr_ch_src -db=shop --split-insert-size=10000 -o="$WORK/ch.sql"
  ch_multi $IT_NAME-ch-dst < "$WORK/ch.sql"
  compare ch-sql "$(ch_totals_full $IT_NAME-ch-src)" "$(ch_totals_full $IT_NAME-ch-dst)"
}

case_ch-native() {
  dbdr_ch_src -db=shop --only=schema -o="$WORK/ch_schema.sql"
  dbdr_ch_src -db=shop --only=data -fmt=native --fetch-batch-size=50000 -o="$WORK/ch_data.zip"
  restore_ch_dst -s="$WORK/ch_schema.sql" -d="$WORK/ch_data.zip"
  compare ch-native "$(ch_totals_full $IT_NAME-ch-src)" "$(ch_totals_full $IT_NAME-ch-dst)"
}

ch_portable_dump() {
  dbdr_ch_src -db=shop --only=schema -fmt=portable -o="$WORK/ch.dbschema"
  dbdr_ch_src -db=shop --only=data -fmt=portable -o="$WORK/ch.dbdata"
}

case_ch-portable-ch() {
  ch_portable_dump
  restore_ch_dst -s="$WORK/ch.dbschema" -d="$WORK/ch.dbdata"
  compare ch-portable-ch "$(ch_totals_portable $IT_NAME-ch-src)" "$(ch_totals_portable $IT_NAME-ch-dst)"
}

case_ch-portable-pg() {
  ch_portable_dump
  restore_pg_dst -s="$WORK/ch.dbschema" -d="$WORK/ch.dbdata"
  compare ch-portable-pg "$(ch_totals_portable $IT_NAME-ch-src)" "$(pg_totals_portable_from_ch $IT_NAME-pg-dst)"
}

case_pg-native() {
  dbdr_pg_src -db=shop --only=schema -o="$WORK/pg_schema.sql"
  dbdr_pg_src -db=shop --only=data -fmt=native -o="$WORK/pg_data.zip"
  restore_pg_dst -s="$WORK/pg_schema.sql" -d="$WORK/pg_data.zip"
  compare pg-native "$(pg_totals_full $IT_NAME-pg-src)" "$(pg_totals_full $IT_NAME-pg-dst)"
}

pg_portable_dump() {
  dbdr_pg_src -db=shop --only=schema -fmt=portable -o="$WORK/pg.dbschema"
  dbdr_pg_src -db=shop --only=data -fmt=portable -o="$WORK/pg.dbdata"
}

case_pg-portable-pg() {
  pg_portable_dump
  restore_pg_dst -s="$WORK/pg.dbschema" -d="$WORK/pg.dbdata"
  compare pg-portable-pg "$(pg_totals_portable $IT_NAME-pg-src)" "$(pg_totals_portable $IT_NAME-pg-dst)"
}

case_pg-portable-ch() {
  pg_portable_dump
  restore_ch_dst -s="$WORK/pg.dbschema" -d="$WORK/pg.dbdata"
  compare pg-portable-ch "$(pg_totals_portable $IT_NAME-pg-src)" "$(ch_totals_portable_from_pg $IT_NAME-ch-dst)"
}

# ------------------------------------------------- cases for fixed bugs
#
# Each of these builds its own small source database (it_*), so it can be
# run alone, and drops it at the destination before it starts.

ch_fresh() { # ch_fresh <database>...  -- drop on both sides, create at the source
  for db in "$@"; do
    ch_q $IT_NAME-ch-src "DROP DATABASE IF EXISTS $db SYNC"; ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS $db SYNC"
    ch_q $IT_NAME-ch-src "CREATE DATABASE $db"
  done
}
pg_fresh() { # pg_fresh <database>...
  for db in "$@"; do
    pg_q $IT_NAME-pg-src postgres "DROP DATABASE IF EXISTS $db WITH (FORCE)" >/dev/null
    pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS $db WITH (FORCE)" >/dev/null
    pg_q $IT_NAME-pg-src postgres "CREATE DATABASE $db" >/dev/null
  done
}
pg_load() { docker exec -i "$1" psql -X -q -v ON_ERROR_STOP=1 -U postgres -d "$2" >/dev/null; }

# Bug 0014: memory must not grow with the size of a range. Three tables of
# about 150 MiB each that cannot be split into small ranges: a text key, a
# numeric key with two distinct values, and (for contrast) a good key.
case_ch-native-memory() {
  ch_fresh it_mem
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_mem.textkey (k String, id UInt64, pad String) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_mem.twovalues (k UInt8, id UInt64, pad String) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_mem.goodkey (id UInt64, pad String) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_mem.textkey SELECT concat('k', toString(number % 20)), number, repeat(toString(cityHash64(number)), 8) FROM numbers(1000000);
INSERT INTO it_mem.twovalues SELECT number % 2, number, repeat(toString(cityHash64(number)), 8) FROM numbers(1000000);
INSERT INTO it_mem.goodkey SELECT number, repeat(toString(cityHash64(number)), 8) FROM numbers(1000000);
SQL
  dbdr_ch_src -db=it_mem --only=schema -o="$WORK/mem.sql"
  local mib
  mib="$(peak_mib "$WORK/dbdr" -un=default -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable \
    -db=it_mem --only=data -fmt=native -o="$WORK/mem.zip")"
  echo "     peak memory of the dump: $mib MiB for $(du -m "$WORK/mem.zip" | cut -f1) MiB of data"
  [ "$mib" -lt 128 ] || { echo "FAIL ch-native-memory: peak memory $mib MiB, want under 128" >&2; return 1; }
  [ -z "$(ls -A "$WORK" | grep '\.range\.tmp$' || true)" ] || { echo "FAIL ch-native-memory: spool file left behind" >&2; return 1; }
  restore_ch_dst -s="$WORK/mem.sql" -d="$WORK/mem.zip"
  local q="SELECT * FROM (SELECT 'textkey', count(), sum(cityHash64(*)) FROM it_mem.textkey UNION ALL SELECT 'twovalues', count(), sum(cityHash64(*)) FROM it_mem.twovalues UNION ALL SELECT 'goodkey', count(), sum(cityHash64(*)) FROM it_mem.goodkey) ORDER BY 1"
  compare ch-native-memory "$(ch_q $IT_NAME-ch-src "$q")" "$(ch_q $IT_NAME-ch-dst "$q")"
}

# Bug 0011: a read the server fails part-way must fail the dump, at once,
# with the server's message, and leave no archive -- directly, and through
# a proxy hop that speaks HTTP/1.0 to the server.
case_ch-native-failed-read() {
  ch_fresh it_read
  ch_multi $IT_NAME-ch-src <<SQL
CREATE TABLE it_read.t (id UInt64, pad String) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_read.t SELECT number, repeat(toString(cityHash64(number)), 6) FROM numbers(300000);
DROP USER IF EXISTS it_limited;
CREATE USER it_limited IDENTIFIED BY '$PASSWORD' SETTINGS max_result_rows = 40000, result_overflow_mode = 'throw', max_block_size = 1000;
GRANT SELECT ON it_read.* TO it_limited;
GRANT SELECT ON system.* TO it_limited;
SQL
  start_proxy "$CH_SRC_HTTP" http10
  local how port start took
  for how in direct http10; do
    port=$CH_SRC_HTTP; [ "$how" = http10 ] && port=$PROXY
    start=$(date +%s)
    expect_fail "ch-native-failed-read ($how)" "TOO_MANY_ROWS_OR_BYTES" \
      "$WORK/dbdr" -un=it_limited -pn="$CH_SRC_TCP" --http-port="$port" --tls=disable \
      -db=it_read --only=data -fmt=native --fetch-batch-size=1000000 -o="$WORK/read_$how.zip"
    took=$(( $(date +%s) - start ))
    # Before the fix this took 31 s of retries. 10 s leaves room for a slow host.
    [ "$took" -le 10 ] || { echo "FAIL ch-native-failed-read ($how): took ${took}s, want no retries" >&2; return 1; }
    [ ! -e "$WORK/read_$how.zip" ] || { echo "FAIL ch-native-failed-read ($how): an archive was left behind" >&2; return 1; }
  done
  stop_proxy
}

# Bug 0012: rows whose key is NULL or NaN must be dumped, by every path.
# Counts are compared, not a hash of the rows: a hash hides this loss.
case_ch-null-key() {
  ch_fresh it_null
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_null.n (k Nullable(UInt32), v UInt32) ENGINE = MergeTree ORDER BY k SETTINGS allow_nullable_key = 1;
CREATE TABLE it_null.f (k Float64, v UInt32) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_null.two (a UInt32, b Nullable(UInt32), v UInt32) ENGINE = MergeTree ORDER BY (a, b) SETTINGS allow_nullable_key = 1;
INSERT INTO it_null.n SELECT if(number % 10 = 0, NULL, number), number FROM numbers(300000);
INSERT INTO it_null.f SELECT if(number % 10 = 0, nan, toFloat64(number)), number FROM numbers(300000);
INSERT INTO it_null.two SELECT number, if(number % 10 = 0, NULL, number), number FROM numbers(3000);
SQL
  local q="SELECT * FROM (SELECT 'n', count(), countIf(k IS NULL), sum(v) FROM it_null.n UNION ALL SELECT 'f', count(), countIf(isNaN(k)), sum(v) FROM it_null.f UNION ALL SELECT 'two', count(), countIf(b IS NULL), sum(v) FROM it_null.two) ORDER BY 1"
  local want; want="$(ch_q $IT_NAME-ch-src "$q")"
  expect_eq "ch-null-key fixture" "f 300000 30000 44999850000|n 300000 30000 44999850000|two 3000 300 4498500" "$(echo "$want" | tr '\t' ' ' | paste -sd'|' -)"

  dbdr_ch_src -db=it_null --only=schema -o="$WORK/null.sql"
  dbdr_ch_src -db=it_null --only=data -fmt=native --fetch-batch-size=50000 -o="$WORK/null.zip"
  restore_ch_dst -s="$WORK/null.sql" -d="$WORK/null.zip"
  compare "ch-null-key (native)" "$want" "$(ch_q $IT_NAME-ch-dst "$q")"

  ch_q $IT_NAME-ch-dst "DROP DATABASE it_null SYNC"
  dbdr_ch_src -db=it_null --only=schema -fmt=portable -o="$WORK/null.dbschema"
  dbdr_ch_src -db=it_null --only=data -fmt=portable --fetch-batch-size=50000 -o="$WORK/null.dbdata"
  restore_ch_dst -s="$WORK/null.dbschema" -d="$WORK/null.dbdata"
  compare "ch-null-key (portable)" "$want" "$(ch_q $IT_NAME-ch-dst "$q")"

  # Small tables: an SQL dump is
  # replayed one statement at a time.
  ch_fresh it_nullsql
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_nullsql.n (k Nullable(UInt32), v UInt32) ENGINE = MergeTree ORDER BY k SETTINGS allow_nullable_key = 1;
CREATE TABLE it_nullsql.f (k Float64, v UInt32) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_nullsql.two (a UInt32, b Nullable(UInt32), v UInt32) ENGINE = MergeTree ORDER BY (a, b) SETTINGS allow_nullable_key = 1;
INSERT INTO it_nullsql.n SELECT if(number % 10 = 0, NULL, number), number FROM numbers(3000);
INSERT INTO it_nullsql.f SELECT if(number % 10 = 0, nan, toFloat64(number)), number FROM numbers(3000);
INSERT INTO it_nullsql.two SELECT intDiv(number, 100), if(number % 10 = 0, NULL, number), number FROM numbers(3000);
SQL
  local qs="${q//it_null./it_nullsql.}"
  dbdr_ch_src -db=it_nullsql --fetch-batch-size=500 --split-insert-size=500 -o="$WORK/nullsql.sql"
  ch_multi $IT_NAME-ch-dst < "$WORK/nullsql.sql"
  compare "ch-null-key (sql)" "$(ch_q $IT_NAME-ch-src "$qs")" "$(ch_q $IT_NAME-ch-dst "$qs")"
}

# Decimals of more digits than a float has, through portable (bug 0031).
case_pg-decimals() {
  pg_fresh it_dec
  pg_load $IT_NAME-pg-src it_dec <<'SQL'
CREATE TABLE t (id int PRIMARY KEY, money numeric(24,4), fine numeric(38,24), whole numeric(38,0));
INSERT INTO t SELECT g, (g::numeric * 7919 + 91234567890123456789) / 10000, (g::numeric * 104729 + 12345678901234567890123456789012345678) / 1e24,
  g::numeric * 100000000000000000000000000000000 FROM generate_series(1, 2000) g;
INSERT INTO t SELECT -id, -money, -fine, -whole FROM t;
ANALYZE t;
SQL
  local want; want="$(pg_q $IT_NAME-pg-src it_dec "SELECT id, money, fine, whole FROM t ORDER BY id" | md5sum)"
  dbdr_pg_src -db=it_dec --only=schema -fmt=portable -o="$WORK/dec.dbschema"
  dbdr_pg_src -db=it_dec --only=data -fmt=portable -o="$WORK/dec.dbdata"
  restore_pg_dst -s="$WORK/dec.dbschema" -d="$WORK/dec.dbdata"
  compare "pg-decimals (PostgreSQL)" "$want" "$(pg_q $IT_NAME-pg-dst it_dec "SELECT id, money, fine, whole FROM t ORDER BY id" | md5sum)"
  restore_ch_dst -s="$WORK/dec.dbschema" -d="$WORK/dec.dbdata"
  compare "pg-decimals (ClickHouse)" "$want" "$(ch_q $IT_NAME-ch-dst "SELECT concat(toString(id), '|', toDecimalString(money, 4), '|', toDecimalString(fine, 24), '|', toDecimalString(whole, 0)) FROM it_dec.t ORDER BY id" | md5sum)"
}

# Sorting keys that many rows share, across the ends of the ranges (bug
# 0030), in every format.
case_ch-duplicate-keys() {
  ch_fresh it_dup
  local desc="" # not on 24.8
  [ "$(ch_q $IT_NAME-ch-src "SELECT toUInt32(splitByChar('.', version())[1])")" -lt 25 ] || desc=" DESC SETTINGS allow_experimental_reverse_key = 1"
  ch_multi $IT_NAME-ch-src <<SQL
CREATE TABLE it_dup.one (k Date, v UInt32) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_dup.days (k Date, v UInt32) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_dup.ms (k DateTime64(3), v UInt32) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_dup.dst (k DateTime('Europe/Berlin'), v UInt32) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_dup.dst64 (k DateTime64(3, 'Europe/Berlin'), v UInt32) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_dup.oper (k UInt8, v UInt32) ENGINE = MergeTree ORDER BY (k OR v % 3 = 0, v);
CREATE TABLE it_dup.big (k Int64, v UInt32) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_dup.ubig (k UInt64, v UInt32) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_dup.nan (k Float64, v UInt32) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_dup.str (k String, v UInt32) ENGINE = MergeTree ORDER BY (k, v % 3);
CREATE TABLE it_dup.low (k LowCardinality(String), v UInt32) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_dup.expr (k DateTime, v UInt32) ENGINE = MergeTree ORDER BY toStartOfHour(k);
CREATE TABLE it_dup.nul (k Nullable(Int32), v UInt32) ENGINE = MergeTree ORDER BY k SETTINGS allow_nullable_key = 1;
CREATE TABLE it_dup.dec (k Decimal(9, 4), v UInt32) ENGINE = MergeTree ORDER BY k;
CREATE TABLE it_dup.rev (k DateTime, v UInt32) ENGINE = MergeTree ORDER BY k$desc;
CREATE TABLE it_dup.none (k Date, v UInt32) ENGINE = MergeTree ORDER BY tuple();
INSERT INTO it_dup.one SELECT '2026-01-01', number FROM numbers(3000);
INSERT INTO it_dup.days SELECT toDate('2026-01-01') + intDiv(number, 270), number FROM numbers(3000);
INSERT INTO it_dup.ms SELECT toDateTime64('2026-01-01 00:00:00', 3) + intDiv(number, 7) / 1000, number FROM numbers(3000);
INSERT INTO it_dup.dst SELECT toDateTime(1792879200 + number * 3, 'Europe/Berlin'), number FROM numbers(3000);
INSERT INTO it_dup.dst64 SELECT toDateTime64(1792879200 + number * 3, 3, 'Europe/Berlin'), number FROM numbers(3000);
INSERT INTO it_dup.oper SELECT number % 2, number FROM numbers(3000);
INSERT INTO it_dup.big SELECT 9223372036854775807 - number, number FROM numbers(3000);
INSERT INTO it_dup.ubig SELECT 18446744073709551615 - number * 100, number FROM numbers(3000);
INSERT INTO it_dup.nan SELECT if(number % 2 = 0, nan, if(number % 5 = 0, inf, toFloat64(number))), number FROM numbers(3000);
INSERT INTO it_dup.str SELECT toString(number % 7), number FROM numbers(3000);
INSERT INTO it_dup.low SELECT toString(number % 7), number FROM numbers(3000);
INSERT INTO it_dup.expr SELECT toDateTime('2026-01-01 00:00:00') + number * 5, number FROM numbers(3000);
INSERT INTO it_dup.nul SELECT if(number % 10 = 0, NULL, number % 5), number FROM numbers(3000);
INSERT INTO it_dup.dec SELECT (number % 9) / 10000, number FROM numbers(3000);
INSERT INTO it_dup.rev SELECT toDateTime('2026-01-01 00:00:00') + intDiv(number, 9), number FROM numbers(3000);
INSERT INTO it_dup.none SELECT '2026-01-01', number FROM numbers(3000);
SQL
  local t q=""
  for t in one days ms dst dst64 oper big ubig nan str low expr nul dec rev none; do
    q="$q${q:+ UNION ALL }SELECT '$t' AS t, count(), uniqExact(v), sum(cityHash64(toString(k), v)) FROM it_dup.$t"
  done
  q="SELECT * FROM ($q) ORDER BY t"
  local want; want="$(ch_q $IT_NAME-ch-src "$q")"

  dbdr_ch_src -db=it_dup --fetch-batch-size=250 --split-insert-size=500 -o="$WORK/dup.sql"
  expect_eq "ch-duplicate-keys (rows in the manifest)" 48000 "$(sed -n 's/^ *"rows": \([0-9]*\),*$/\1/p' "$WORK/dup.sql.manifest.json" | awk '{ n += $1 } END { print n }')"
  ch_multi $IT_NAME-ch-dst < "$WORK/dup.sql"
  compare "ch-duplicate-keys (sql)" "$want" "$(ch_q $IT_NAME-ch-dst "$q")"

  local fmt ext schema
  for fmt in native portable; do
    [ "$fmt" = native ] && ext=zip schema=sql || ext=dbdata schema=dbschema
    ch_q $IT_NAME-ch-dst "DROP DATABASE it_dup SYNC"
    dbdr_ch_src -db=it_dup --only=data -fmt=$fmt --fetch-batch-size=250 --schema-output="$WORK/dup-$fmt.$schema" -o="$WORK/dup.$ext"
    restore_ch_dst -s="$WORK/dup-$fmt.$schema" -d="$WORK/dup.$ext"
    if [ "$fmt" = portable ]; then # it leaves out the time zone, which k is written in
      q="${q//cityHash64(toString(k), v)) FROM it_dup.dst/v) FROM it_dup.dst}"
      want="$(ch_q $IT_NAME-ch-src "$q")"
    fi
    compare "ch-duplicate-keys ($fmt)" "$want" "$(ch_q $IT_NAME-ch-dst "$q")"
  done
}

case_pg-null-key() {
  pg_fresh it_null
  pg_load $IT_NAME-pg-src it_null <<'SQL'
CREATE TABLE t (k int UNIQUE, v int NOT NULL);
INSERT INTO t SELECT CASE WHEN g % 10 = 0 THEN NULL ELSE g END, g FROM generate_series(1, 300000) g;
ANALYZE t;
SQL
  local q="SELECT count(*) || ' ' || count(*) FILTER (WHERE k IS NULL) || ' ' || sum(v) FROM t"
  local want; want="$(pg_q $IT_NAME-pg-src it_null "$q")"
  expect_eq "pg-null-key fixture" "300000 30000 45000150000" "$want"

  dbdr_pg_src -db=it_null --only=schema -o="$WORK/pgnull.sql"
  dbdr_pg_src -db=it_null --only=data -fmt=native --fetch-batch-size=50000 -o="$WORK/pgnull.zip"
  restore_pg_dst -s="$WORK/pgnull.sql" -d="$WORK/pgnull.zip"
  compare "pg-null-key (native)" "$want" "$(pg_q $IT_NAME-pg-dst it_null "$q")"

  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_null WITH (FORCE)" >/dev/null
  dbdr_pg_src -db=it_null --only=schema -fmt=portable -o="$WORK/pgnull.dbschema"
  dbdr_pg_src -db=it_null --only=data -fmt=portable --fetch-batch-size=50000 -o="$WORK/pgnull.dbdata"
  restore_pg_dst -s="$WORK/pgnull.dbschema" -d="$WORK/pgnull.dbdata"
  compare "pg-null-key (portable)" "$want" "$(pg_q $IT_NAME-pg-dst it_null "$q")"
}

# Bug 0010: a load that hits a network fault ends with every row exactly
# once, or with a non-zero exit. Never with success and doubled rows.
case_ch-native-faults() {
  ch_fresh it_fault
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_fault.big (id UInt64, pad String) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_fault.big SELECT number, repeat(toString(cityHash64(number)), 2) FROM numbers(2000000);
SQL
  dbdr_ch_src -db=it_fault --only=schema -o="$WORK/fault.sql"
  dbdr_ch_src -db=it_fault --only=data -fmt=native -o="$WORK/fault.zip"
  local want="2000000 2000000" q="SELECT count(), uniqExact(id) FROM it_fault.big"
  local through_proxy=("$WORK/dbdr" restore -un=default -pn="$CH_DST_TCP" --http-port="$PROXY" --tls=disable)
  restore_ch_dst -s="$WORK/fault.sql"

  : > "$WORK/faultproxy.log"
  start_proxy "$CH_DST_HTTP" drop-reply
  "${through_proxy[@]}" -d="$WORK/fault.zip"
  grep -q "dropped the server's reply" "$WORK/faultproxy.log" || { echo "FAIL ch-native-faults: the proxy injected no fault" >&2; return 1; }
  expect_eq "ch-native-faults (reply dropped)" "$want" "$(ch_q $IT_NAME-ch-dst "$q" | tr '\t' ' ')"
  echo "ok   ch-native-faults (reply dropped: emptied, retried, every row once)"

  ch_q $IT_NAME-ch-dst "TRUNCATE TABLE it_fault.big"
  : > "$WORK/faultproxy.log"
  start_proxy "$CH_DST_HTTP" cut-mid 20000000
  "${through_proxy[@]}" -d="$WORK/fault.zip"
  grep -q "cut the connection" "$WORK/faultproxy.log" || { echo "FAIL ch-native-faults: the proxy injected no fault" >&2; return 1; }
  expect_eq "ch-native-faults (cut mid-load)" "$want" "$(ch_q $IT_NAME-ch-dst "$q" | tr '\t' ' ')"
  echo "ok   ch-native-faults (cut mid-load: emptied, retried, every row once)"

  ch_q $IT_NAME-ch-dst "TRUNCATE TABLE it_fault.big"
  start_proxy "$CH_DST_HTTP" cut-mid 20000000
  expect_fail "ch-native-faults (cut mid-load, no retries)" "may now hold part of this load" \
    "${through_proxy[@]}" --fetch-retries=0 -d="$WORK/fault.zip"

  # A table that held rows before the load cannot be put back, so the
  # fault is not retried: non-zero exit, not doubled rows.
  ch_q $IT_NAME-ch-dst "TRUNCATE TABLE it_fault.big"
  ch_q $IT_NAME-ch-dst "INSERT INTO it_fault.big VALUES (9000000000, 'kept')"
  start_proxy "$CH_DST_HTTP" drop-reply
  expect_fail "ch-native-faults (reply dropped, --append onto rows)" "held rows before the load" \
    "${through_proxy[@]}" --append -d="$WORK/fault.zip"
  stop_proxy
}

# Bug 0013: rollups that hold history their source no longer has. This is
# the reporter's own acceptance test: every table must match after a
# native dump and restore, and the views must still work afterwards.
case_ch-mv-history() {
  ch_fresh it_mv
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_mv.src (ts DateTime, k UInt32, v UInt64) ENGINE = MergeTree ORDER BY (ts, k);
CREATE TABLE it_mv.hourly (h DateTime, k UInt32, v UInt64) ENGINE = SummingMergeTree ORDER BY (h, k);
CREATE TABLE it_mv.daily (d Date, v UInt64) ENGINE = SummingMergeTree ORDER BY d;
CREATE MATERIALIZED VIEW it_mv.mv_hourly TO it_mv.hourly AS SELECT toStartOfHour(ts) AS h, k, sum(v) AS v FROM it_mv.src GROUP BY h, k;
CREATE MATERIALIZED VIEW it_mv.mv_daily TO it_mv.daily AS SELECT toDate(h) AS d, sum(v) AS v FROM it_mv.hourly GROUP BY d;
INSERT INTO it_mv.src SELECT toDateTime('2026-01-01 00:00:00') + number * 60, number % 7, 1 FROM numbers(43200);
SQL
  # 30 days went in; keep only the last one in the source, as a TTL would.
  # (No real TTL on the table: it would also expire the restored rows.)
  ch_q $IT_NAME-ch-src "ALTER TABLE it_mv.src DELETE WHERE ts < toDateTime('2026-01-30 00:00:00') SETTINGS mutations_sync = 2"
  ch_q $IT_NAME-ch-src "OPTIMIZE TABLE it_mv.hourly FINAL"; ch_q $IT_NAME-ch-src "OPTIMIZE TABLE it_mv.daily FINAL"

  local q="SELECT * FROM (SELECT 'src', count(), sum(v), sum(cityHash64(toString(tuple(*)))) FROM it_mv.src UNION ALL SELECT 'hourly', count(), sum(v), sum(cityHash64(toString(tuple(*)))) FROM (SELECT h, k, sum(v) AS v FROM it_mv.hourly GROUP BY h, k) UNION ALL SELECT 'daily', count(), sum(v), sum(cityHash64(toString(tuple(*)))) FROM (SELECT d, sum(v) AS v FROM it_mv.daily GROUP BY d)) ORDER BY 1"
  local want; want="$(ch_q $IT_NAME-ch-src "$q")"
  expect_eq "ch-mv-history fixture (rows, sum per table)" "daily 30 43200|hourly 5040 43200|src 1440 1440" \
    "$(echo "$want" | cut -f1-3 | tr '\t' ' ' | paste -sd'|' -)"

  dbdr_ch_src -db=it_mv --only=schema -o="$WORK/mv.sql"
  dbdr_ch_src -db=it_mv --only=data -fmt=native -o="$WORK/mv.zip"
  restore_ch_dst -s="$WORK/mv.sql" -d="$WORK/mv.zip" 2>"$WORK/mv.log" || { cat "$WORK/mv.log" >&2; return 1; }
  grep -q "detached materialized view it_mv.mv_hourly" "$WORK/mv.log" && grep -q "attached materialized view it_mv.mv_daily again" "$WORK/mv.log" \
    || { echo "FAIL ch-mv-history: the views were not detached and attached again" >&2; cat "$WORK/mv.log" >&2; return 1; }
  compare ch-mv-history "$want" "$(ch_q $IT_NAME-ch-dst "$q")"

  # The views work again: one new row reaches each rollup exactly once.
  ch_q $IT_NAME-ch-dst "INSERT INTO it_mv.src VALUES ('2026-02-02 10:00:00', 1, 1000)"
  expect_eq "ch-mv-history (one new row reaches each rollup once)" "44200 44200" \
    "$(ch_q $IT_NAME-ch-dst "SELECT (SELECT sum(v) FROM it_mv.hourly), (SELECT sum(v) FROM it_mv.daily)" | tr '\t' ' ')"
  echo "ok   ch-mv-history (views fire once after the restore)"

  # --rebuild-mv-data: the rollups are left out, said so, and rebuilt
  # from what the source still holds.
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_mv SYNC"
  dbdr_ch_src -db=it_mv --only=data -fmt=native --rebuild-mv-data -o="$WORK/mvr.zip" 2>"$WORK/mvr.log"
  grep -q "it_mv.hourly: data not dumped" "$WORK/mvr.log" && grep -q "it_mv.daily: data not dumped" "$WORK/mvr.log" \
    || { echo "FAIL ch-mv-history: --rebuild-mv-data did not name the tables it left out" >&2; cat "$WORK/mvr.log" >&2; return 1; }
  restore_ch_dst -s="$WORK/mv.sql" -d="$WORK/mvr.zip"
  expect_eq "ch-mv-history (--rebuild-mv-data rebuilds from the source)" "1440 1440 1440" \
    "$(ch_q $IT_NAME-ch-dst "SELECT (SELECT sum(v) FROM it_mv.src), (SELECT sum(v) FROM it_mv.hourly), (SELECT sum(v) FROM it_mv.daily)" | tr '\t' ' ')"
  echo "ok   ch-mv-history (--rebuild-mv-data)"
}

# in_totals <container> <database> -- rows and checksum of every table and
# of every view with a table of its own.
in_totals() {
  local t
  for t in $(ch_q "$1" "SELECT name FROM system.tables WHERE database = '$2' AND NOT startsWith(name, '.inner') ORDER BY name"); do
    echo "$t $(ch_q "$1" "SELECT count(), sum(cityHash64(*)) FROM $2.$t")"
  done
}
# Bug 0022: a view with no TO table is loaded while it is detached, into
# the hidden table that holds its rows.
case_ch-mv-inner() {
  local d="$WORK/inner" src=$IT_NAME-ch-src dst=$IT_NAME-ch-dst db want; rm -rf "$d"; mkdir -p "$d"
  ch_fresh it_in
  ch_multi $src <<'SQL'
CREATE TABLE it_in.src (ts DateTime, v UInt64) ENGINE = MergeTree ORDER BY ts;
CREATE MATERIALIZED VIEW it_in.mv ENGINE = SummingMergeTree ORDER BY h AS SELECT toStartOfHour(ts) AS h, sum(v) AS v FROM it_in.src GROUP BY h;
CREATE MATERIALIZED VIEW it_in.void ENGINE = MergeTree ORDER BY ts AS SELECT ts FROM it_in.src WHERE v = 77;
INSERT INTO it_in.src SELECT toDateTime('2026-01-01 00:00:00') + number * 60, 1 FROM numbers(2880);
OPTIMIZE TABLE it_in.mv FINAL;
CREATE MATERIALIZED VIEW it_in.pop ENGINE = MergeTree ORDER BY ts POPULATE AS SELECT ts, v FROM it_in.src;
CREATE MATERIALIZED VIEW it_in.reads_mv ENGINE = MergeTree ORDER BY d POPULATE AS SELECT toDate(h) AS d, v FROM it_in.mv;
CREATE TABLE it_in.zz (id UInt64) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_in.zz SELECT number FROM numbers(10);
ALTER TABLE it_in.src DELETE WHERE ts < toDateTime('2026-01-02 00:00:00') SETTINGS mutations_sync = 2;
SQL
  want="$(in_totals $src it_in)"
  expect_eq "ch-mv-inner fixture (rows per table)" "mv 48 pop 2880 reads_mv 48 src 1440 void 0 zz 10" "$(echo "$want" | awk '{print $1, $2}' | paste -sd' ' -)"
  local dump=(dbdr_ch_src -db=it_in --only=data -fmt=native --manifest-checksums) sum="SELECT (SELECT sum(v) FROM it_in.src), (SELECT sum(v) FROM it_in.mv)"
  "${dump[@]}" --schema-output="$d/s.sql" -o="$d/full.zip"
  restore_ch_dst -s="$d/s.sql" -d="$d/full.zip"
  compare "ch-mv-inner (full dump)" "$want" "$(in_totals $dst it_in)"
  rc_is "ch-mv-inner (verify)" 0 "checksum as recorded" verify_ "$d/full.zip.manifest.json" -un=default -pn="$CH_DST_TCP" --tls=disable
  ch_q $dst "INSERT INTO it_in.src VALUES ('2026-02-02 10:00:00', 1000)"
  expect_eq "ch-mv-inner (one new row reaches the view once)" "2440 3880" "$(ch_q $dst "$sum" | tr '\t' ' ')"
  restore_ch_dst -d="$d/full.zip" --append
  expect_eq "ch-mv-inner (--append)" "3880 6760" "$(ch_q $dst "$sum" | tr '\t' ' ')"

  # One table at a time.
  ch_q $dst "DROP DATABASE it_in SYNC"; restore_ch_dst -s="$d/s.sql"
  restore_ch_dst -d="$d/full.zip" --include-table=src
  expect_eq "ch-mv-inner (--include-table=src loads src only)" "1440 0" "$(ch_q $dst "$sum" | tr '\t' ' ')"
  restore_ch_dst -d="$d/full.zip" --include-table=mv
  expect_eq "ch-mv-inner (then --include-table=mv)" "1440 2880" "$(ch_q $dst "$sum" | tr '\t' ' ')"
  "${dump[@]}" --rebuild-mv-data -o="$d/rebuild.zip"
  ch_q $dst "DROP DATABASE it_in SYNC"; restore_ch_dst -s="$d/s.sql" -d="$d/rebuild.zip"
  expect_eq "ch-mv-inner (--rebuild-mv-data)" "1440 1440" "$(ch_q $dst "$sum" | tr '\t' ' ')"

  # Logins: with grants on the database, and on the view alone.
  ch_q $dst "TRUNCATE TABLE it_in.src"; ch_q $dst "TRUNCATE TABLE it_in.mv"
  ch_q $dst "DROP USER IF EXISTS it_in_lim"; ch_q $dst "CREATE USER it_in_lim IDENTIFIED BY '$PASSWORD'"
  local lim=("$WORK/dbdr" restore -un=it_in_lim -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -d="$d/full.zip" --include-table=mv)
  ch_q $dst "GRANT INSERT, SELECT, TRUNCATE, CREATE VIEW, CREATE TABLE, DROP VIEW ON it_in.mv TO it_in_lim"
  ch_q $dst "GRANT SELECT ON it_in.src TO it_in_lim" # to count the rows of the view
  rc_is "ch-mv-inner (grants on the view alone)" 4 "this login has no grant on it" "${lim[@]}"
  expect_eq "ch-mv-inner (the view is still there)" "0 0" "$(ch_q $dst "$sum" | tr '\t' ' ')"
  ch_q $dst "GRANT INSERT, SELECT, TRUNCATE, CREATE VIEW, CREATE TABLE, DROP VIEW ON it_in.* TO it_in_lim"
  "${lim[@]}"
  expect_eq "ch-mv-inner (grants on the database)" "0 2880" "$(ch_q $dst "$sum" | tr '\t' ' ')"
  ch_q $dst "DROP USER it_in_lim"

  # Two increments; the view changes in the first only.
  ch_q $src "INSERT INTO it_in.src VALUES ('2026-01-05 10:00:00', 5)"
  "${dump[@]}" -o="$d/1.zip" --base="$d/full.zip.manifest.json"
  ch_q $src "INSERT INTO it_in.zz VALUES (99)"
  "${dump[@]}" --schema-output="$d/2.sql" -o="$d/2.zip" --base="$d/1.zip.manifest.json"
  expect_eq "ch-mv-inner (which archives hold the view)" "full.zip 1.zip" \
    "$(cd "$d"; for f in full.zip 1.zip 2.zip; do ! python3 -m zipfile -l $f | grep -q "it_in/mv.native" || echo $f; done | paste -sd' ' -)"
  ch_q $dst "DROP DATABASE it_in SYNC"
  restore_ch_dst -s="$d/2.sql" -d="$d/full.zip" --increment="$d/1.zip" --increment="$d/2.zip"
  compare "ch-mv-inner (full and two increments)" "$(in_totals $src it_in)" "$(in_totals $dst it_in)"

  # A database of the old kind names the hidden table after the view.
  local engine
  for engine in Atomic Ordinary; do
    for db in $src $dst; do ch_q $db "DROP DATABASE IF EXISTS it_ino SYNC"; done
    ch_multi $src <<'SQL'
SET allow_deprecated_database_ordinary = 1;
CREATE DATABASE it_ino ENGINE = Ordinary;
CREATE TABLE it_ino.src (id UInt64) ENGINE = MergeTree ORDER BY id;
CREATE MATERIALIZED VIEW it_ino.mv ENGINE = MergeTree ORDER BY id AS SELECT id FROM it_ino.src;
INSERT INTO it_ino.src SELECT number FROM numbers(100);
TRUNCATE TABLE it_ino.src;
INSERT INTO it_ino.src VALUES (500);
SQL
    echo "SET allow_deprecated_database_ordinary = 1; CREATE DATABASE it_ino ENGINE = $engine;" | ch_multi $dst
    dbdr_ch_src -db=it_ino --only=data -fmt=native --schema-output="$d/o.sql" -o="$d/o.zip"
    restore_ch_dst -s="$d/o.sql" -d="$d/o.zip"
    compare "ch-mv-inner (from an Ordinary database into an $engine one)" "$(in_totals $src it_ino)" "$(in_totals $dst it_ino)"
  done

  # Large enough to be cut off: by the network, and by a kill.
  ch_fresh it_in
  ch_multi $src <<'SQL'
CREATE TABLE it_in.src (id UInt64, v String) ENGINE = MergeTree ORDER BY id;
CREATE MATERIALIZED VIEW it_in.mv ENGINE = MergeTree ORDER BY id AS SELECT id, v FROM it_in.src;
INSERT INTO it_in.src SELECT number, randomPrintableASCII(200) FROM numbers(40000);
ALTER TABLE it_in.src DELETE WHERE id < 1000 SETTINGS mutations_sync = 2;
SQL
  want="$(in_totals $src it_in)"
  dbdr_ch_src -db=it_in --only=data -fmt=native --schema-output="$d/b.sql" -o="$d/b.zip"
  restore_ch_dst -s="$d/b.sql"; restore_ch_dst -d="$d/b.zip" --include-table=src
  : > "$WORK/faultproxy.log"; start_proxy "$CH_DST_HTTP" cut-mid 4000000
  rc_is "ch-mv-inner (cut off while the view is loaded)" 0 "retrying it_in.mv" \
    "$WORK/dbdr" restore -un=default -pn="$CH_DST_TCP" --http-port="$PROXY" --tls=disable -d="$d/b.zip" --include-table=mv
  stop_proxy
  grep -q "cut the connection" "$WORK/faultproxy.log" || { echo "FAIL ch-mv-inner: the proxy injected no fault" >&2; return 1; }
  compare "ch-mv-inner (cut off, emptied and loaded again)" "$want" "$(in_totals $dst it_in)"
  local t st="$WORK/res.state" cmd=("$WORK/dbdr" restore -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable --resume="$WORK/res.state" -s="$d/b.sql" -d="$d/b.zip")
  for t in src mv; do
    ch_q $dst "DROP DATABASE it_in SYNC"; rm -f "$st"*
    res_kill "ch-mv-inner (killed at $t)" KILL "$st" "s.get('current') == 'it_in/$t'" "${cmd[@]}" --max-rate=5MB
    expect_eq "ch-mv-inner (killed at $t: the view is off)" 0 "$(ch_q $dst "SELECT count() FROM system.tables WHERE database = 'it_in' AND name = 'mv'")"
    # As in resume-restore: make sure that the load has left something.
    db=$t; [ $t = src ] || db="$(ch_q $dst "SELECT name FROM system.tables WHERE database = 'it_in' AND startsWith(name, '.inner')")"
    ch_q $dst "INSERT INTO it_in.\`$db\` SELECT * FROM generateRandom() LIMIT 10"
    rc_is "ch-mv-inner (killed at $t, resumed)" 0 "it_in.$t: emptied" "${cmd[@]}"
    compare "ch-mv-inner (killed at $t, resumed)" "$want" "$(in_totals $dst it_in)"
  done
  ch_q $dst "INSERT INTO it_in.src VALUES (99999, 'x')"
  expect_eq "ch-mv-inner (the view is attached again)" 40001 "$(ch_q $dst "SELECT count() FROM it_in.mv")"

  # Views with a schedule of their own: one that replaces its rows at each
  # refresh, and one that adds to them.
  ch_fresh it_in
  ch_multi $src <<'SQL'
CREATE TABLE it_in.src (id UInt64) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_in.src SELECT number FROM numbers(20);
CREATE MATERIALIZED VIEW it_in.adds REFRESH EVERY 1 YEAR APPEND ENGINE = MergeTree ORDER BY id AS SELECT id FROM it_in.src;
CREATE MATERIALIZED VIEW it_in.redo REFRESH EVERY 1 YEAR ENGINE = MergeTree ORDER BY id AS SELECT id FROM it_in.src;
SYSTEM WAIT VIEW it_in.adds;
SYSTEM WAIT VIEW it_in.redo;
ALTER TABLE it_in.src DELETE WHERE id < 10 SETTINGS mutations_sync = 2;
SQL
  want="$(in_totals $src it_in)"
  expect_eq "ch-mv-inner fixture (refreshable views)" "adds 20 redo 20 src 10" "$(echo "$want" | awk '{print $1, $2}' | paste -sd' ' -)"
  dbdr_ch_src -db=it_in --only=data -fmt=native --schema-output="$d/r.sql" -o="$d/r.zip"
  # Neither refreshes during the load (bug 0025).
  restore_ch_dst -s="$d/r.sql" -d="$d/r.zip"
  compare "ch-mv-inner (views with REFRESH)" "$want" "$(in_totals $dst it_in)"
  for db in it_in it_ino; do ch_q $src "DROP DATABASE $db SYNC"; ch_q $dst "DROP DATABASE $db SYNC"; done
}

# mt_totals <container> <database> -- rows, sum(v) and checksum of every
# table and of every view with a table of its own, whatever its name.
mt_totals() {
  local t
  ch_q "$1" "SELECT concat(char(96), replaceAll(replaceAll(name, char(92), char(92, 92)), char(96), char(92, 96)), char(96)) FROM system.tables WHERE database = '$2' AND NOT startsWith(name, '.inner') AND NOT (engine = 'MaterializedView' AND create_table_query LIKE '% TO $2.%') ORDER BY name FORMAT TSVRaw" |
    while IFS= read -r t; do printf '%s %s\n' "$t" "$(ch_q "$1" "SELECT count(), sum(v), sum(cityHash64(*)) FROM $2.$t" | tr '\t' ' ')"; done
}
mt_drop() { local db; for db in "$@"; do ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS $db SYNC"; done; }
# mt_zip <in> <out> <python statement on e, a dict of name and bytes> --
# rewrites an archive, as a dbdr from before format versions.
mt_zip() {
  python3 - "$@" <<'PY'
import sys, zipfile
z = zipfile.ZipFile(sys.argv[1]); e = {n: z.read(n) for n in z.namelist()}
exec(sys.argv[3])
with zipfile.ZipFile(sys.argv[2], "w") as o:
    for n, b in e.items(): o.writestr(n, b)
PY
}
# mt_version <archive> -- the format version in it and in its manifest.
mt_version() { python3 -c 'import json, sys, zipfile; print(json.loads(zipfile.ZipFile(sys.argv[1]).comment)["format_version"], json.load(open(sys.argv[1] + ".manifest.json"))["format_version"])' "$1"; }
# mt_said <label> <text> <file>
mt_said() { grep -qF "$2" "$3" || { echo "FAIL $1: the output does not say [$2]:" >&2; cat "$3" >&2; return 1; }; echo "ok   $1 (said: $2)"; }

# Bug 0023: the table that a view writes to is read from its statement,
# and a "to" elsewhere in it is not taken for one.
case_ch-mv-target() {
  local d="$WORK/target" src=$IT_NAME-ch-src dst=$IT_NAME-ch-dst db want v; rm -rf "$d"; mkdir -p "$d"
  ch_fresh it_mt
  ch_multi $src <<'SQL'
CREATE TABLE it_mt.src (ts DateTime, `to` UInt8, v Int64) ENGINE = MergeTree PARTITION BY toDate(ts) ORDER BY ts;
CREATE MATERIALIZED VIEW it_mt.plain ENGINE = SummingMergeTree ORDER BY h AS SELECT toStartOfHour(ts) AS h, sum(v) AS v FROM it_mt.src GROUP BY h;
CREATE MATERIALIZED VIEW it_mt.ttl_disk ENGINE = SummingMergeTree ORDER BY h TTL h + INTERVAL 1 DAY TO DISK 'default' AS SELECT toStartOfHour(ts) AS h, sum(v) AS v FROM it_mt.src GROUP BY h;
CREATE MATERIALIZED VIEW it_mt.ttl_vol ENGINE = SummingMergeTree ORDER BY h TTL h + INTERVAL 1 DAY TO VOLUME 'default' AS SELECT toStartOfHour(ts) AS h, sum(v) AS v FROM it_mt.src GROUP BY h;
CREATE MATERIALIZED VIEW it_mt.colcomment (h DateTime COMMENT 'rounded to hour', v Int64) ENGINE = SummingMergeTree ORDER BY h AS SELECT toStartOfHour(ts) AS h, sum(v) AS v FROM it_mt.src GROUP BY h;
CREATE MATERIALIZED VIEW it_mt.viewcomment ENGINE = SummingMergeTree ORDER BY h AS SELECT toStartOfHour(ts) AS h, sum(v) AS v FROM it_mt.src GROUP BY h COMMENT 'moved to cold storage';
CREATE MATERIALIZED VIEW it_mt.keycol ENGINE = SummingMergeTree PARTITION BY `to` ORDER BY h AS SELECT toStartOfHour(ts) AS h, `to`, sum(v) AS v FROM it_mt.src GROUP BY h, `to`;
INSERT INTO it_mt.src SELECT toDateTime('2026-01-01 00:00:00') + number * 60, 1, 1 FROM numbers(2880);
ALTER TABLE it_mt.src DROP PARTITION '2026-01-01';
SQL
  local views="colcomment keycol plain ttl_disk ttl_vol viewcomment"
  for v in $views; do ch_q $src "OPTIMIZE TABLE it_mt.$v FINAL"; done
  want="$(mt_totals $src it_mt)"
  expect_eq "ch-mv-target fixture (sum per table)" '`colcomment` 2880 `keycol` 2880 `plain` 2880 `src` 1440 `ttl_disk` 2880 `ttl_vol` 2880 `viewcomment` 2880' \
    "$(echo "$want" | awk '{print $1, $3}' | paste -sd' ' -)"

  # Every format holds every view.
  dbdr_ch_src -db=it_mt --only=data -fmt=native --manifest-checksums --schema-output="$d/s.sql" -o="$d/full.zip"
  restore_ch_dst -s="$d/s.sql" -d="$d/full.zip"
  compare "ch-mv-target (native)" "$want" "$(mt_totals $dst it_mt)"
  expect_eq "ch-mv-target (format version of the archive and its manifest)" "4 4" "$(mt_version "$d/full.zip")"
  rc_is "ch-mv-target (verify)" 0 "table it_mt.viewcomment: 48 rows, checksum as recorded" verify_ "$d/full.zip.manifest.json" -un=default -pn="$CH_DST_TCP" --tls=disable
  ch_q $dst "INSERT INTO it_mt.src VALUES ('2026-02-02 10:00:00', 1, 1000)"
  for v in $views; do expect_eq "ch-mv-target (one new row reaches $v once)" 3880 "$(ch_q $dst "SELECT sum(v) FROM it_mt.$v")"; done
  mt_drop it_mt
  dbdr_ch_src -db=it_mt -o="$d/all.sql"
  ch_multi $dst < "$d/all.sql"
  compare "ch-mv-target (SQL)" "$want" "$(mt_totals $dst it_mt)"
  mt_drop it_mt
  dbdr_ch_src -db=it_mt --only=data -fmt=portable --schema-output="$d/p.dbschema" -o="$d/p.dbdata"
  restore_ch_dst -s="$d/p.dbschema" -d="$d/p.dbdata"
  compare "ch-mv-target (portable)" "$want" "$(mt_totals $dst it_mt)"

  # An increment holds the views too, also one that did not change.
  dbdr_ch_src -db=it_mt --only=data -fmt=native -o="$d/0.zip" --base="$d/full.zip.manifest.json"
  expect_eq "ch-mv-target (format version of an increment without a change)" "4 4" "$(mt_version "$d/0.zip")"
  ch_q $src "INSERT INTO it_mt.src VALUES ('2026-01-02 10:00:00', 1, 5)"
  for v in $views; do ch_q $src "OPTIMIZE TABLE it_mt.$v FINAL"; done
  dbdr_ch_src -db=it_mt --only=data -fmt=native -o="$d/1.zip" --base="$d/0.zip.manifest.json"
  mt_drop it_mt
  restore_ch_dst -s="$d/s.sql" -d="$d/full.zip" --increment="$d/0.zip" --increment="$d/1.zip"
  compare "ch-mv-target (full and two increments)" "$(mt_totals $src it_mt)" "$(mt_totals $dst it_mt)"
  # A base made before the fix lacks a view: the increment holds it whole.
  python3 - "$d" <<'PY'
import json, sys, zipfile
d = sys.argv[1]
m = json.load(open(d + "/full.zip.manifest.json")); t = m["databases"][0]
t["tables"] = [x for x in t["tables"] if x["name"] != "ttl_disk"]
json.dump(m, open(d + "/base.zip.manifest.json", "w"))
z = zipfile.ZipFile(d + "/full.zip")
with zipfile.ZipFile(d + "/base.zip", "w") as o:
    for n in z.namelist():
        if n != "it_mt/ttl_disk.native": o.writestr(n, z.read(n))
    o.comment = z.comment
PY
  dbdr_ch_src -db=it_mt --only=data -fmt=native -o="$d/2.zip" --base="$d/base.zip.manifest.json"
  mt_drop it_mt
  restore_ch_dst -s="$d/s.sql" -d="$d/base.zip" --increment="$d/2.zip"
  compare "ch-mv-target (an increment on a base that lacks a view)" "$(mt_totals $src it_mt)" "$(mt_totals $dst it_mt)"
  # A dump made before the fix: the restore says what it lacks.
  mt_zip "$d/full.zip" "$d/old.zip" 'del e["it_mt/ttl_disk.native"]'
  mt_drop it_mt; restore_ch_dst -s="$d/s.sql" -d="$d/old.zip" 2>"$d/old.log"
  mt_said "ch-mv-target (an old dump)" "it_mt.ttl_disk: its rows are not in the dump; it holds what its source gives" "$d/old.log"
  expect_eq "ch-mv-target (an old dump: the view and another)" "1440 2880" "$(ch_q $dst "SELECT (SELECT sum(v) FROM it_mt.ttl_disk), (SELECT sum(v) FROM it_mt.plain)" | tr '\t' ' ')"

  # Logins: one whose statements have UUIDs in them, and one with grants on
  # single tables.
  ch_q $src "DROP USER IF EXISTS it_mt_uuid, it_mt_lim"; ch_q $dst "DROP USER IF EXISTS it_mt_uuid"
  for db in $src $dst; do
    ch_q $db "CREATE USER it_mt_uuid IDENTIFIED BY '$PASSWORD' SETTINGS show_table_uuid_in_table_create_query_if_not_nil = 1"
    ch_q $db "GRANT SELECT, INSERT, CREATE TABLE, CREATE VIEW, DROP TABLE, DROP VIEW ON it_mt.* TO it_mt_uuid"
    ch_q $db "GRANT SELECT ON system.parts TO it_mt_uuid"
  done
  want="$(mt_totals $src it_mt)"
  "$WORK/dbdr" -un=it_mt_uuid -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable -db=it_mt --only=data -fmt=native --schema-output="$d/uuid.sql" -o="$d/uuid.zip"
  mt_said "ch-mv-target (this login's statements have UUIDs)" "TO INNER UUID" "$d/uuid.sql"
  mt_drop it_mt; restore_ch_dst -s="$d/s.sql"
  "$WORK/dbdr" restore -un=it_mt_uuid -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -d="$d/uuid.zip"
  compare "ch-mv-target (statements with UUIDs, dump and restore)" "$want" "$(mt_totals $dst it_mt)"
  ch_q $src "CREATE USER it_mt_lim IDENTIFIED BY '$PASSWORD'"
  for v in src $views; do ch_q $src "GRANT SELECT ON it_mt.$v TO it_mt_lim"; done
  "$WORK/dbdr" -un=it_mt_lim -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable -db=it_mt --only=data -fmt=native -o="$d/lim.zip"
  mt_drop it_mt; restore_ch_dst -s="$d/s.sql" -d="$d/lim.zip"
  compare "ch-mv-target (grants on single tables)" "$want" "$(mt_totals $dst it_mt)"
  ch_q $src "DROP USER it_mt_uuid, it_mt_lim"; ch_q $dst "DROP USER it_mt_uuid"

  # Targets and names that were misread: each target is loaded once.
  ch_fresh it_mt
  ch_multi $src <<'SQL'
CREATE TABLE it_mt.src (ts DateTime, v Int64) ENGINE = MergeTree ORDER BY ts;
CREATE TABLE it_mt.a0 (h DateTime, v Int64) ENGINE = SummingMergeTree ORDER BY h;
CREATE TABLE it_mt.`a1``y` AS it_mt.a0;
CREATE TABLE it_mt.`a2\\z` AS it_mt.a0;
CREATE TABLE it_mt.`x.d` AS it_mt.a0;
CREATE TABLE it_mt.hour (ts DateTime, v Int64) ENGINE = MergeTree ORDER BY ts;
CREATE MATERIALIZED VIEW it_mt.`z copy to disk` TO it_mt.a0 AS SELECT toStartOfHour(ts) AS h, v FROM it_mt.src;
CREATE MATERIALIZED VIEW it_mt.`a copy to disk` TO it_mt.`x.d` AS SELECT toStartOfHour(ts) AS h, v FROM it_mt.src;
CREATE MATERIALIZED VIEW it_mt.z1 TO it_mt.`a1``y` AS SELECT toStartOfHour(ts) AS h, v FROM it_mt.src;
CREATE MATERIALIZED VIEW it_mt.z2 TO it_mt.`a2\\z` AS SELECT toStartOfHour(ts) AS h, v FROM it_mt.src;
CREATE MATERIALIZED VIEW it_mt.mv ENGINE = SummingMergeTree ORDER BY h AS SELECT toStartOfHour(ts) AS h, sum(v) AS v FROM it_mt.src GROUP BY h COMMENT 'rounded to hour';
INSERT INTO it_mt.src SELECT toDateTime('2026-01-01 00:00:00') + number * 60, 1 FROM numbers(2880);
INSERT INTO it_mt.hour SELECT ts, v FROM it_mt.src;
ALTER TABLE it_mt.src DELETE WHERE ts < toDateTime('2026-01-02 00:00:00') SETTINGS mutations_sync = 2;
SQL
  dbdr_ch_src -db=it_mt --only=data -fmt=native --schema-output="$d/t.sql" -o="$d/t.zip"
  restore_ch_dst -s="$d/t.sql" -d="$d/t.zip"
  expect_eq "ch-mv-target (misread targets, each loaded once)" '`a0` 2880 `a1\`y` 2880 `a2\\z` 2880 `hour` 2880 `mv` 2880 `src` 1440 `x.d` 2880' \
    "$(mt_totals $dst it_mt | awk '{print $1, $3}' | paste -sd' ' -)"
  mt_drop it_mt
  dbdr_ch_src -db=it_mt --only=data -fmt=native --rebuild-mv-data -o="$d/tr.zip"
  restore_ch_dst -s="$d/t.sql" -d="$d/tr.zip"
  expect_eq "ch-mv-target (misread targets, --rebuild-mv-data)" '`a0` 1440 `a1\`y` 1440 `a2\\z` 1440 `hour` 2880 `mv` 1440 `src` 1440 `x.d` 1440' \
    "$(mt_totals $dst it_mt | awk '{print $1, $3}' | paste -sd' ' -)"
  echo "ok   ch-mv-target (misread targets, also with --rebuild-mv-data)"

  # A view in it_mg that writes to it_mo, and one that only the destination
  # has, in it_mx, that reads it_mg.
  ch_fresh it_mg it_mo
  ch_multi $src <<'SQL'
CREATE TABLE it_mo.tgt (h DateTime, v Int64) ENGINE = MergeTree ORDER BY h;
CREATE TABLE it_mg.src (ts DateTime, v Int64) ENGINE = MergeTree ORDER BY ts;
CREATE MATERIALIZED VIEW it_mg.mv TO it_mo.tgt AS SELECT toStartOfHour(ts) AS h, v FROM it_mg.src;
INSERT INTO it_mg.src SELECT toDateTime('2026-01-01 00:00:00') + number * 60, 1 FROM numbers(2880);
ALTER TABLE it_mg.src DELETE WHERE ts < toDateTime('2026-01-02 00:00:00') SETTINGS mutations_sync = 2;
SQL
  local rows="SELECT (SELECT count() FROM it_mg.src), (SELECT count() FROM it_mo.tgt)"
  for db in it_mg it_mo; do dbdr_ch_src -db=$db --only=data -fmt=native --schema-output="$d/$db.sql" -o="$d/$db.zip" 2>"$d/$db.log"; done
  local said="it_mg.mv: writes to it_mo.tgt; its rows are not in this dump, dump database it_mo as well"
  mt_said "ch-mv-target (a target in another database)" "$said" "$d/it_mg.log"
  expect_eq "ch-mv-target (what the archive of it_mg holds, and its version)" "it_mg/src.native 1 1" \
    "$(python3 -c 'import sys, zipfile; print(*zipfile.ZipFile(sys.argv[1]).namelist())' "$d/it_mg.zip") $(mt_version "$d/it_mg.zip")"

  restore_ch_dst -s="$d/it_mo.sql" -d="$d/it_mo.zip"
  restore_ch_dst -s="$d/it_mg.sql"
  ch_q $dst "DROP DATABASE IF EXISTS it_mx SYNC"; ch_q $dst "CREATE DATABASE it_mx"
  ch_q $dst "CREATE MATERIALIZED VIEW it_mx.copy ENGINE = MergeTree ORDER BY ts AS SELECT ts FROM it_mg.src"
  # A login that is not shown the view in it_mx: it cannot turn it off.
  ch_q $dst "DROP USER IF EXISTS it_mt_lim"; ch_q $dst "CREATE USER it_mt_lim IDENTIFIED BY '$PASSWORD'"
  ch_q $dst "GRANT SELECT, INSERT, TRUNCATE, CREATE TABLE, CREATE VIEW, DROP TABLE, DROP VIEW ON it_mg.* TO it_mt_lim"
  rc_is "ch-mv-target (a view that the login is not shown)" 4 "materialized view(s) it_mx.copy write to" \
    "$WORK/dbdr" restore -un=it_mt_lim -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -d="$d/it_mg.zip"
  expect_eq "ch-mv-target (the refusal loaded nothing)" "0 2880" "$(ch_q $dst "$rows" | tr '\t' ' ')"
  # One that is shown it and may not put it back, or not take it off.
  local lim=("$WORK/dbdr" restore -un=it_mt_lim -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -d="$d/it_mg.zip")
  ch_q $dst "GRANT SHOW ON it_mx.* TO it_mt_lim"
  rc_is "ch-mv-target (a view that the login may not attach)" 4 "grant CREATE TABLE ON it_mx.copy" "${lim[@]}"
  ch_q $dst "GRANT CREATE TABLE ON it_mx.* TO it_mt_lim"
  rc_is "ch-mv-target (a view that the login may not detach)" 4 "grant DROP VIEW ON it_mx.copy" "${lim[@]}"
  expect_eq "ch-mv-target (both views are on, nothing is loaded)" "2 0 2880" \
    "$(ch_q $dst "SELECT count() FROM system.tables WHERE database IN ('it_mg', 'it_mx') AND engine = 'MaterializedView'") $(ch_q $dst "$rows" | tr '\t' ' ')"
  # With these grants it may.
  ch_q $dst "GRANT DROP VIEW ON it_mx.* TO it_mt_lim"
  "${lim[@]}" 2>"$d/g.log"
  ch_q $dst "DROP USER it_mt_lim"
  mt_said "ch-mv-target (the view is off)" "detached materialized view it_mg.mv for the load: it writes to database it_mo" "$d/g.log"
  mt_said "ch-mv-target (the view is on again)" "attached materialized view it_mg.mv again" "$d/g.log"
  expect_eq "ch-mv-target (it_mo, then it_mg)" "1440 2880 0" "$(ch_q $dst "$rows, (SELECT count() FROM it_mx.copy)" | tr '\t' ' ')"
  rc_is "ch-mv-target (verify names what is not in the dump)" 0 "$said" verify_ "$d/it_mg.zip.manifest.json" -un=default -pn="$CH_DST_TCP" --tls=disable
  ch_q $dst "INSERT INTO it_mg.src VALUES ('2026-02-02 10:00:00', 1)"
  expect_eq "ch-mv-target (one new row reaches the other databases once)" "1441 2881 1" "$(ch_q $dst "$rows, (SELECT count() FROM it_mx.copy)" | tr '\t' ' ')"
  mt_drop it_mx it_mg it_mo

  restore_ch_dst -s="$d/it_mo.sql"
  restore_ch_dst -s="$d/it_mg.sql" -d="$d/it_mg.zip"
  expect_eq "ch-mv-target (it_mg alone)" "1440 0" "$(ch_q $dst "$rows" | tr '\t' ' ')"
  restore_ch_dst -d="$d/it_mo.zip"
  expect_eq "ch-mv-target (it_mg, then it_mo)" "1440 2880" "$(ch_q $dst "$rows" | tr '\t' ' ')"
  echo "ok   ch-mv-target (it_mg and it_mo in either order, and it_mg alone)"

  dbdr_ch_src -db=it_mg --only=data -fmt=native --rebuild-mv-data -o="$d/gr.zip"
  mt_drop it_mg it_mo; restore_ch_dst -s="$d/it_mo.sql"; restore_ch_dst -s="$d/it_mg.sql" -d="$d/gr.zip"
  expect_eq "ch-mv-target (--rebuild-mv-data: nothing is written to it_mo)" "1440 0" "$(ch_q $dst "$rows" | tr '\t' ' ')"

  # An archive made before the fix holds the target's rows under the
  # view's name.
  mt_zip "$d/it_mg.zip" "$d/go.zip" "e['it_mg/mv.native'] = zipfile.ZipFile('$d/it_mo.zip').read('it_mo/tgt.native')"
  mt_drop it_mg it_mo; restore_ch_dst -s="$d/it_mo.sql"
  rc_is "ch-mv-target (old rows of another database, --dry-run)" 4 "--exclude-table=mv" restore_ch_dst -s="$d/it_mg.sql" -d="$d/go.zip" --dry-run
  rc_is "ch-mv-target (old rows of another database)" 4 "--exclude-table=mv" restore_ch_dst -s="$d/it_mg.sql" -d="$d/go.zip"
  expect_eq "ch-mv-target (the refusal changed nothing)" 0 "$(ch_q $dst "SELECT count() FROM system.databases WHERE name = 'it_mg'")"
  # What the refusal says to do.
  restore_ch_dst -s="$d/it_mg.sql"; restore_ch_dst -d="$d/go.zip" --exclude-table=mv
  expect_eq "ch-mv-target (the view left out)" "1440 0" "$(ch_q $dst "$rows" | tr '\t' ' ')"
  python3 -c 'import sys, zipfile; sys.stdout.buffer.write(zipfile.ZipFile(sys.argv[1]).read("it_mg/mv.native"))' "$d/go.zip" |
    docker exec -i $dst clickhouse-client --password "$PASSWORD" --query "INSERT INTO it_mo.tgt FORMAT Native"
  expect_eq "ch-mv-target (its rows loaded by hand)" "1440 2880" "$(ch_q $dst "$rows" | tr '\t' ' ')"
  echo "ok   ch-mv-target (old rows of another database, by hand)"

  # The same with a target in the view's own database (bug 0025): loaded
  # once if the archive has the target too, refused if it does not.
  ch_fresh it_ms
  ch_multi $src <<'SQL'
CREATE TABLE it_ms.src (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE TABLE it_ms.a_t (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE MATERIALIZED VIEW it_ms.v TO it_ms.a_t AS SELECT n FROM it_ms.src;
CREATE MATERIALIZED VIEW it_ms.own ENGINE = MergeTree ORDER BY n AS SELECT n FROM it_ms.src;
INSERT INTO it_ms.src SELECT number FROM numbers(100);
SQL
  local ms="SELECT (SELECT count() FROM it_ms.src), (SELECT count() FROM it_ms.a_t), (SELECT count() FROM it_ms.own)"
  dbdr_ch_src -db=it_ms --only=data -fmt=native --schema-output="$d/ms.sql" -o="$d/ms.zip"
  mt_zip "$d/ms.zip" "$d/ms2.zip" 'e["it_ms/v.native"] = e["it_ms/a_t.native"]'
  mt_zip "$d/ms.zip" "$d/ms1.zip" 'e["it_ms/v.native"] = e.pop("it_ms/a_t.native")'
  restore_ch_dst -s="$d/ms.sql" -d="$d/ms2.zip" 2>"$d/ms.log"
  mt_said "ch-mv-target (rows twice in an old archive)" "it_ms.v: the archive has its rows twice, also as it_ms.a_t; loaded once" "$d/ms.log"
  expect_eq "ch-mv-target (rows twice in an old archive)" "100 100 100" "$(ch_q $dst "$ms" | tr '\t' ' ')"
  mt_drop it_ms
  rc_is "ch-mv-target (rows only under the view's name, --dry-run)" 4 "the archive does not have them under that name" restore_ch_dst -s="$d/ms.sql" -d="$d/ms1.zip" --dry-run
  rc_is "ch-mv-target (rows only under the view's name)" 4 "the archive does not have them under that name" restore_ch_dst -s="$d/ms.sql" -d="$d/ms1.zip"
  expect_eq "ch-mv-target (this refusal changed nothing)" 0 "$(ch_q $dst "SELECT count() FROM system.databases WHERE name = 'it_ms'")"
  restore_ch_dst -s="$d/ms.sql"
  rc_is "ch-mv-target (rows twice, and the target left out)" 4 "leaves it out" restore_ch_dst -d="$d/ms2.zip" --exclude-table=a_t
  # A login that is not shown the hidden table: the dry run says so too.
  ch_q $dst "CREATE USER OR REPLACE it_ms_lim IDENTIFIED BY '$PASSWORD'"
  local t; for t in src a_t v own; do ch_q $dst "GRANT SELECT, INSERT, SHOW, CREATE TABLE, DROP VIEW ON it_ms.$t TO it_ms_lim"; done
  rc_is "ch-mv-target (no grant on a hidden table, --dry-run)" 4 "the server shows no table" \
    "$WORK/dbdr" restore -un=it_ms_lim -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -d="$d/ms.zip" --dry-run
  ch_q $dst "DROP USER it_ms_lim"
  mt_drop it_ms; ch_q $src "DROP DATABASE it_ms SYNC"
  # An old archive in which that view has no rows is in nobody's way.
  mt_zip "$d/it_mg.zip" "$d/ge.zip" "e['it_mg/mv.native'] = b''"
  mt_drop it_mg it_mo; restore_ch_dst -s="$d/it_mo.sql" -d="$d/it_mo.zip"
  rc_is "ch-mv-target (an old archive with no rows of the view, --dry-run)" 0 "dry run passed" restore_ch_dst -s="$d/it_mg.sql" -d="$d/ge.zip" --dry-run
  restore_ch_dst -s="$d/it_mg.sql" -d="$d/ge.zip"
  expect_eq "ch-mv-target (an old archive with no rows of the view)" "1440 2880" "$(ch_q $dst "$rows" | tr '\t' ' ')"
  # A schema file with a clause that dbdr does not know.
  mt_drop it_mg
  sed 's/^CREATE MATERIALIZED VIEW it_mg.mv /&NEWCLAUSE 1 /' "$d/it_mg.sql" > "$d/new.sql"
  local new="at the end of [CREATE MATERIALIZED VIEW it_mg.mv NEWCLAUSE]. Use a newer dbdr"
  rc_is "ch-mv-target (an unknown clause in the schema file, --dry-run)" 4 "$new" restore_ch_dst -s="$d/new.sql" -d="$d/it_mg.zip" --dry-run
  rc_is "ch-mv-target (an unknown clause in the schema file)" 4 "$new" restore_ch_dst -s="$d/new.sql" -d="$d/it_mg.zip"
  expect_eq "ch-mv-target (that refusal changed nothing)" 0 "$(ch_q $dst "SELECT count() FROM system.databases WHERE name = 'it_mg'")"

  # Column aliases, a schedule that is only DEPENDS ON, and a view that
  # reads the hidden table of another one.
  ch_fresh it_mg it_mo
  ch_multi $src <<'SQL'
CREATE TABLE it_mg.src (ts DateTime, v Int64) ENGINE = MergeTree ORDER BY ts;
CREATE TABLE it_mg.a0 (h DateTime, v Int64) ENGINE = MergeTree ORDER BY h;
CREATE TABLE it_mg.a1 AS it_mg.a0;
CREATE TABLE it_mg.a2 AS it_mg.a0;
CREATE MATERIALIZED VIEW it_mg.z_own (h, v) ENGINE = MergeTree ORDER BY h AS SELECT ts, v FROM it_mg.src;
CREATE MATERIALIZED VIEW it_mg.z_to TO it_mg.a0 (h, v) AS SELECT ts, v FROM it_mg.src;
CREATE MATERIALIZED VIEW it_mg.z_every REFRESH EVERY 1 YEAR TO it_mg.a1 AS SELECT ts AS h, v FROM it_mg.src;
CREATE MATERIALIZED VIEW it_mg.z_depends REFRESH DEPENDS ON it_mg.z_every TO it_mg.a2 AS SELECT ts AS h, v FROM it_mg.src;
INSERT INTO it_mg.src SELECT toDateTime('2026-01-01 00:00:00') + number, 1 FROM numbers(100);
SQL
  ch_q $src "SYSTEM REFRESH VIEW it_mg.z_every"; ch_q $src "SYSTEM WAIT VIEW it_mg.z_every"
  for v in $(seq 60); do [ "$(ch_q $src "SELECT count() FROM it_mg.a2")" = 100 ] && break; sleep 0.5; done
  dbdr_ch_src -db=it_mg --only=data -fmt=native --schema-output="$d/h.sql" -o="$d/h.zip"
  mt_drop it_mg it_mo
  restore_ch_dst -s="$d/h.sql" -d="$d/h.zip"
  ch_q $dst "SYSTEM WAIT VIEW it_mg.z_every"; ch_q $dst "SYSTEM WAIT VIEW it_mg.z_depends"
  want="100 100 100 100 100"
  expect_eq "ch-mv-target (aliases and REFRESH DEPENDS ON)" "$want" \
    "$(ch_q $dst "SELECT (SELECT count() FROM it_mg.src), (SELECT count() FROM it_mg.a0), (SELECT count() FROM it_mg.a1), (SELECT count() FROM it_mg.a2), (SELECT count() FROM it_mg.z_own)" | tr '\t' ' ')"
  mt_drop it_mg; restore_ch_dst -s="$d/h.sql"
  v="$(ch_q $dst "SELECT concat('.inner_id.', toString(uuid)) FROM system.tables WHERE database = 'it_mg' AND name = 'z_own'")"
  ch_q $dst "CREATE DATABASE it_mo"; ch_q $dst "CREATE TABLE it_mo.t (h DateTime) ENGINE = MergeTree ORDER BY h"
  ch_q $dst "INSERT INTO it_mo.t SELECT toDateTime('2026-01-01 00:00:00') + number FROM numbers(100)"
  ch_q $dst "CREATE MATERIALIZED VIEW it_mg.y TO it_mo.t AS SELECT h FROM it_mg.\`$v\`"
  restore_ch_dst -d="$d/h.zip" 2>"$d/h.log"
  mt_said "ch-mv-target (a view that reads a hidden table is off)" "detached materialized view it_mg.y for the load: it writes to database it_mo" "$d/h.log"
  expect_eq "ch-mv-target (a view that reads a hidden table adds nothing)" "100 100" "$(ch_q $dst "SELECT (SELECT count() FROM it_mg.z_own), (SELECT count() FROM it_mo.t)" | tr '\t' ' ')"
  echo "ok   ch-mv-target (aliases, REFRESH DEPENDS ON, a reader of a hidden table)"
  for db in it_mt it_mg it_mo; do ch_q $src "DROP DATABASE IF EXISTS $db SYNC"; mt_drop $db; done

  # What dbdr reads in a statement is what this server says of the view.
  if [ "$(ch_q $src "SELECT count() FROM system.columns WHERE database = 'system' AND table = 'tables' AND name = 'target_table'")" = 0 ]; then
    echo "skip ch-mv-target (dbdr's reading and the server's): the server has no system.tables.target_table"; return 0
  fi
  local kept="$ROOT/internal/dumper/clickhouse/testdata/views/26.10.jsonl"
  ch_fresh z zo; ch_q $src 'DROP USER IF EXISTS `ann to bob`'
  { cat <<'SQL'
CREATE USER `ann to bob` IDENTIFIED WITH no_password;
GRANT CREATE TABLE, INSERT, SELECT ON z.* TO `ann to bob`;
CREATE TABLE z.src (ts DateTime, `to` UInt32, v Int64) ENGINE = MergeTree ORDER BY ts SETTINGS enable_block_number_column = 1, enable_block_offset_column = 1;
CREATE TABLE zo.tgt (h DateTime, v Int64) ENGINE = MergeTree ORDER BY h;
SQL
    python3 - "$kept" <<'PY'
import json, sys
views = [json.loads(l) for l in open(sys.argv[1])]
for t in sorted({v["target_table"] for v in views if v.get("target_database") == "z"}):
    print("CREATE TABLE z.`" + t.replace("\\", "\\\\").replace("`", "\\`") + "` AS zo.tgt;")
for v in views: print(v["create_table_query"] + ";")
PY
  } > "$d/zoo.sql"
  ch_multi $src < "$d/zoo.sql"
  ch_q $src "SELECT name, create_table_query, if(startsWith(t.target_table, '.inner'), '', t.target_database) AS target_database, if(startsWith(t.target_table, '.inner'), '', t.target_table) AS target_table FROM system.tables AS t WHERE database = 'z' AND engine = 'MaterializedView' FORMAT JSONEachRow" > "$d/zoo.jsonl"
  expect_eq "ch-mv-target (views to compare)" "$(wc -l < "$kept" | tr -d ' ')" "$(wc -l < "$d/zoo.jsonl" | tr -d ' ')"
  (cd "$ROOT" && DBDR_TEST_VIEWS="$d/zoo.jsonl" go test -count=1 -run '^TestReadView_ThisServer$' ./internal/dumper/clickhouse) >"$d/zoo.log" 2>&1 || { cat "$d/zoo.log" >&2; return 1; }
  echo "ok   ch-mv-target (dbdr reads every view as the server's target_table has it)"
  for db in z zo; do ch_q $src "DROP DATABASE $db SYNC"; done; ch_q $src 'DROP USER `ann to bob`'
}

# Bug 0015: --database is honoured or refused, a table that holds rows is
# not loaded into, and a schema with DROP statements can be applied twice.
case_ch-restore-beside() {
  ch_fresh it_shop
  ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_shop_test SYNC"
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_shop.orders (id UInt64, qty UInt32) ENGINE = MergeTree ORDER BY id;
CREATE TABLE it_shop.totals (d UInt8, qty UInt64) ENGINE = SummingMergeTree ORDER BY d;
CREATE MATERIALIZED VIEW it_shop.mv_totals TO it_shop.totals AS SELECT toUInt8(id % 7) AS d, sum(qty) AS qty FROM it_shop.orders GROUP BY d;
CREATE VIEW it_shop.big_orders AS SELECT * FROM it_shop.orders WHERE qty > 5;
INSERT INTO it_shop.orders SELECT number, number % 10 FROM numbers(50000);
SQL
  local q="SELECT (SELECT count() FROM DB.orders), (SELECT sum(qty) FROM DB.orders), (SELECT sum(qty) FROM DB.totals), (SELECT sum(cityHash64(*)) FROM DB.orders)"
  local want; want="$(ch_q $IT_NAME-ch-src "${q//DB/it_shop}")"

  dbdr_ch_src -db=it_shop --only=schema --add-drop-statement -o="$WORK/shop.sql"
  dbdr_ch_src -db=it_shop --only=data -fmt=native -o="$WORK/shop.zip"
  restore_ch_dst -s="$WORK/shop.sql" -d="$WORK/shop.zip"
  compare "ch-restore-beside (restore)" "$want" "$(ch_q $IT_NAME-ch-dst "${q//DB/it_shop}")"

  # A copy beside it: same tables under another name, made by hand.
  sed 's/it_shop/it_shop_test/g' "$WORK/shop.sql" | ch_multi $IT_NAME-ch-dst
  restore_ch_dst -db=it_shop_test -d="$WORK/shop.zip"
  compare "ch-restore-beside (-db=it_shop_test)" "$want" "$(ch_q $IT_NAME-ch-dst "${q//DB/it_shop_test}")"
  compare "ch-restore-beside (it_shop untouched)" "$want" "$(ch_q $IT_NAME-ch-dst "${q//DB/it_shop}")"

  expect_fail "ch-restore-beside (second restore)" "already hold rows" restore_ch_dst -d="$WORK/shop.zip"
  compare "ch-restore-beside (refusal changed nothing)" "$want" "$(ch_q $IT_NAME-ch-dst "${q//DB/it_shop}")"
  expect_fail "ch-restore-beside (-db against a schema file)" "cannot rename a same-engine schema" \
    restore_ch_dst -db=it_shop_test -s="$WORK/shop.sql" -d="$WORK/shop.zip"

  # The schema with DROP statements applies over an existing database,
  # views included, and the data then loads into the empty tables.
  restore_ch_dst -s="$WORK/shop.sql" -d="$WORK/shop.zip"
  compare "ch-restore-beside (schema with drops, applied again)" "$want" "$(ch_q $IT_NAME-ch-dst "${q//DB/it_shop}")"
}

case_pg-restore-beside() {
  pg_fresh it_shop
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_shop_test WITH (FORCE)" >/dev/null
  pg_load $IT_NAME-pg-src it_shop <<'SQL'
CREATE TABLE orders (id int PRIMARY KEY, qty int NOT NULL);
INSERT INTO orders SELECT g, g % 10 FROM generate_series(1, 50000) g;
SQL
  local q="SELECT count(*) || ' ' || sum(qty) || ' ' || sum(hashtext(orders::text)::bigint) FROM orders"
  local want; want="$(pg_q $IT_NAME-pg-src it_shop "$q")"

  dbdr_pg_src -db=it_shop --only=schema -o="$WORK/pgshop.sql"
  dbdr_pg_src -db=it_shop --only=data -fmt=native -o="$WORK/pgshop.zip"
  restore_pg_dst -s="$WORK/pgshop.sql" -d="$WORK/pgshop.zip"
  compare "pg-restore-beside (restore)" "$want" "$(pg_q $IT_NAME-pg-dst it_shop "$q")"

  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_shop_test" >/dev/null
  pg_load $IT_NAME-pg-dst it_shop_test <<'SQL'
CREATE TABLE orders (id int PRIMARY KEY, qty int NOT NULL);
SQL
  restore_pg_dst -db=it_shop_test -d="$WORK/pgshop.zip"
  compare "pg-restore-beside (-db=it_shop_test)" "$want" "$(pg_q $IT_NAME-pg-dst it_shop_test "$q")"
  compare "pg-restore-beside (it_shop untouched)" "$want" "$(pg_q $IT_NAME-pg-dst it_shop "$q")"

  expect_fail "pg-restore-beside (second restore)" "already hold rows" restore_pg_dst -d="$WORK/pgshop.zip"
  compare "pg-restore-beside (refusal changed nothing)" "$want" "$(pg_q $IT_NAME-pg-dst it_shop "$q")"
  expect_fail "pg-restore-beside (-db against a schema file)" "cannot rename a same-engine schema" \
    restore_pg_dst -db=it_shop_test -s="$WORK/pgshop.sql"
}

# Bug 0016: a partitioned table keeps its partitioning and each row is
# carried once. Range partitions with a primary key, an identity column
# and a foreign key, a default partition, one partition that is itself
# partitioned, a table that references the partitioned one, and an
# old-style inheritance pair.
case_pg-partitions() {
  pg_fresh it_part
  ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_part SYNC"
  pg_load $IT_NAME-pg-src it_part <<'SQL'
CREATE TABLE ref (id int PRIMARY KEY) PARTITION BY HASH (id);
CREATE TABLE ref0 PARTITION OF ref FOR VALUES WITH (modulus 2, remainder 0);
CREATE TABLE ref1 PARTITION OF ref FOR VALUES WITH (modulus 2, remainder 1);
CREATE TABLE ev (id int GENERATED BY DEFAULT AS IDENTITY, ts date NOT NULL, r int REFERENCES ref(id), note text, PRIMARY KEY (id, ts)) PARTITION BY RANGE (ts);
CREATE INDEX ev_note ON ev (note);
CREATE TABLE ev_2025 PARTITION OF ev FOR VALUES FROM ('2025-01-01') TO ('2026-01-01');
CREATE TABLE ev_2026 PARTITION OF ev FOR VALUES FROM ('2026-01-01') TO ('2027-01-01') PARTITION BY HASH (id);
CREATE TABLE ev_2026_a PARTITION OF ev_2026 FOR VALUES WITH (modulus 2, remainder 0);
CREATE TABLE ev_2026_b PARTITION OF ev_2026 FOR VALUES WITH (modulus 2, remainder 1);
CREATE TABLE ev_def PARTITION OF ev DEFAULT;
CREATE TABLE refer (x int, d date, FOREIGN KEY (x, d) REFERENCES ev(id, ts));
CREATE TABLE base (id int PRIMARY KEY, v text);
CREATE TABLE child (extra int) INHERITS (base);
INSERT INTO ref SELECT g FROM generate_series(1, 10) g;
INSERT INTO ev (ts, r, note) SELECT date '2025-01-01' + (g % 900), 1 + g % 10, 'n' || g FROM generate_series(1, 200000) g;
INSERT INTO refer SELECT id, ts FROM ev WHERE id % 1000 = 0;
INSERT INTO base SELECT g, 'b' FROM generate_series(1, 100) g;
INSERT INTO child SELECT g, 'c', g FROM generate_series(101, 150) g;
ANALYZE;
SQL
  local q="SELECT 'ev rows/own/distinct ' || (SELECT count(*) FROM ev) || ' ' || (SELECT count(*) FROM ONLY ev) || ' ' || (SELECT count(DISTINCT id) FROM ev)
UNION ALL SELECT 'per partition ' || string_agg(t || '=' || c, ',' ORDER BY t) FROM (SELECT tableoid::regclass::text t, count(*) c FROM ev GROUP BY 1) s
UNION ALL SELECT 'inheritance all/own/child ' || (SELECT count(*) FROM base) || ' ' || (SELECT count(*) FROM ONLY base) || ' ' || (SELECT count(*) FROM child)
UNION ALL SELECT 'refer ' || count(*) FROM refer
UNION ALL SELECT 'key ' || c.relname || ' ' || pg_get_partkeydef(c.oid) FROM pg_class c WHERE c.relkind = 'p' AND c.relnamespace = 'public'::regnamespace
UNION ALL SELECT 'bound ' || c.relname || ' of ' || i.inhparent::regclass || ' ' || coalesce(pg_get_expr(c.relpartbound, c.oid), 'INHERITS') FROM pg_class c JOIN pg_inherits i ON i.inhrelid = c.oid WHERE c.relkind IN ('r', 'p')
UNION ALL SELECT 'indexes ' || count(*) || ' valid ' || bool_and(ix.indisvalid) FROM pg_index ix JOIN pg_class c ON c.oid = ix.indrelid WHERE c.relnamespace = 'public'::regnamespace
UNION ALL SELECT 'constraints ' || count(*) FROM pg_constraint WHERE connamespace = 'public'::regnamespace AND contype <> 'n'
ORDER BY 1"
  local want; want="$(pg_q $IT_NAME-pg-src it_part "$q")"
  [[ "$want" == *"ev rows/own/distinct 200000 0 200000"* ]] || { echo "FAIL pg-partitions: fixture is not as expected" >&2; echo "$want" >&2; return 1; }

  dbdr_pg_src -db=it_part --only=schema -o="$WORK/part.sql"
  dbdr_pg_src -db=it_part --only=data -fmt=native --fetch-batch-size=20000 -o="$WORK/part.zip"
  restore_pg_dst -s="$WORK/part.sql" -d="$WORK/part.zip"
  compare "pg-partitions (native)" "$want" "$(pg_q $IT_NAME-pg-dst it_part "$q")"

  expect_eq "pg-partitions (a new row is routed, and its id follows on)" "200001 ev_2026_b" \
    "$(pg_q $IT_NAME-pg-dst it_part "INSERT INTO ev (ts, r, note) VALUES ('2026-03-03', 2, 'new') RETURNING id || ' ' || tableoid::regclass" | head -1)"
  echo "ok   pg-partitions (new row routed to the right partition)"

  # The data alone, into a schema that pg_dump made.
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_part WITH (FORCE)" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_part" >/dev/null
  docker exec $IT_NAME-pg-src pg_dump -U postgres --schema-only it_part | pg_load $IT_NAME-pg-dst it_part
  restore_pg_dst -d="$WORK/part.zip"
  compare "pg-partitions (native data into a pg_dump schema)" "$want" "$(pg_q $IT_NAME-pg-dst it_part "$q")"

  # Portable: the partitioned table travels as one table, every row once.
  local pq="SELECT (SELECT count(*) FROM ev) || ' ' || (SELECT count(DISTINCT id) FROM ev) || ' ' || (SELECT sum(id) FROM ev) || ' ' || (SELECT count(*) FROM ONLY base) || ' ' || (SELECT count(*) FROM child) || ' ' || (SELECT count(*) FROM ref)"
  local pwant; pwant="$(pg_q $IT_NAME-pg-src it_part "$pq")"
  dbdr_pg_src -db=it_part --only=schema -fmt=portable -o="$WORK/part.dbschema"
  dbdr_pg_src -db=it_part --only=data -fmt=portable --fetch-batch-size=20000 -o="$WORK/part.dbdata"
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_part WITH (FORCE)" >/dev/null
  restore_pg_dst -s="$WORK/part.dbschema" -d="$WORK/part.dbdata"
  expect_eq "pg-partitions (portable to postgres)" "$pwant" "$(pg_q $IT_NAME-pg-dst it_part "$pq")"
  expect_eq "pg-partitions (portable to postgres: partitions are not separate tables)" "0" \
    "$(pg_q $IT_NAME-pg-dst it_part "SELECT count(*) FROM pg_class WHERE relname IN ('ev_2025', 'ev_def', 'ref0') AND relkind = 'r'")"
  restore_ch_dst -s="$WORK/part.dbschema" -d="$WORK/part.dbdata"
  expect_eq "pg-partitions (portable to clickhouse)" "$pwant" \
    "$(ch_q $IT_NAME-ch-dst "SELECT (SELECT count() FROM it_part.ev), (SELECT uniqExact(id) FROM it_part.ev), (SELECT sum(id) FROM it_part.ev), (SELECT count() FROM it_part.base), (SELECT count() FROM it_part.child), (SELECT count() FROM it_part.ref)" | tr '\t' ' ')"
  echo "ok   pg-partitions (portable: one table, every row once, on both engines)"
}

# Bug 0017: a generated column stays generated, its values are computed
# by the destination and not carried in the archive, and the table can be
# restored at all. A virtual column is covered where the source has them
# (PostgreSQL 18 and later).
case_pg-generated() {
  pg_fresh it_gen
  local virtual=""
  if [ "$(pg_q $IT_NAME-pg-src it_gen "SELECT current_setting('server_version_num')::int >= 180000")" = "t" ]; then
    virtual=', v int GENERATED ALWAYS AS (a * 2) VIRTUAL'
  fi
  pg_load $IT_NAME-pg-src it_gen <<SQL
CREATE TABLE g (id int PRIMARY KEY, a int NOT NULL, total int GENERATED ALWAYS AS (a + id) STORED, b int DEFAULT 7, label text GENERATED ALWAYS AS ('n' || a::text) STORED NOT NULL$virtual);
CREATE TABLE plain (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, n int DEFAULT 0);
INSERT INTO g (id, a) SELECT x, x % 100 FROM generate_series(1, 60000) x;
INSERT INTO plain (n) SELECT x FROM generate_series(1, 1000) x;
ANALYZE;
SQL
  local q="SELECT 'g ' || count(*) || ' ' || sum(total) || ' ' || sum(b) || ' ' || sum(hashtext(g::text)::bigint) FROM g
UNION ALL SELECT 'plain ' || count(*) || ' ' || sum(n) || ' ' || sum(id) FROM plain
UNION ALL SELECT 'generated ' || string_agg(attname::text || '=' || attgenerated::text || '/' || attnotnull::text, ',' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 'g'::regclass AND attnum > 0 AND attgenerated <> ''
UNION ALL SELECT 'expr ' || string_agg(pg_get_expr(adbin, adrelid), ',' ORDER BY adnum) FROM pg_attrdef WHERE adrelid = 'g'::regclass
ORDER BY 1"
  local want; want="$(pg_q $IT_NAME-pg-src it_gen "$q")"
  [[ "$want" == *"generated total=s/"* ]] || { echo "FAIL pg-generated: fixture is not as expected" >&2; echo "$want" >&2; return 1; }

  dbdr_pg_src -db=it_gen --only=schema -o="$WORK/gen.sql"
  dbdr_pg_src -db=it_gen --only=data -fmt=native --fetch-batch-size=20000 -o="$WORK/gen.zip"
  restore_pg_dst -s="$WORK/gen.sql" -d="$WORK/gen.zip"
  compare "pg-generated (native)" "$want" "$(pg_q $IT_NAME-pg-dst it_gen "$q")"
  expect_eq "pg-generated (a new row's value is computed)" "70001 n1" \
    "$(pg_q $IT_NAME-pg-dst it_gen "INSERT INTO g (id, a) VALUES (70000, 1) RETURNING total || ' ' || label" | head -1)"
  echo "ok   pg-generated (new row computed by the destination)"

  # The data alone, into a schema that pg_dump made.
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_gen WITH (FORCE)" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_gen" >/dev/null
  docker exec $IT_NAME-pg-src pg_dump -U postgres --schema-only it_gen | pg_load $IT_NAME-pg-dst it_gen
  restore_pg_dst -d="$WORK/gen.zip"
  compare "pg-generated (native data into a pg_dump schema)" "$want" "$(pg_q $IT_NAME-pg-dst it_gen "$q")"

  # Portable: the column travels as an ordinary one, and the dump says so.
  local pq="SELECT count(*) || ' ' || sum(total) || ' ' || sum(a) FROM g"
  local pwant; pwant="$(pg_q $IT_NAME-pg-src it_gen "$pq")"
  dbdr_pg_src -db=it_gen --only=schema -fmt=portable -o="$WORK/gen.dbschema" 2>"$WORK/gen.err"
  grep -q "g.total: generated column, carried as plain values" "$WORK/gen.err" \
    || { echo "FAIL pg-generated: the portable dump did not say the column is carried as plain values" >&2; cat "$WORK/gen.err" >&2; return 1; }
  dbdr_pg_src -db=it_gen --only=data -fmt=portable --fetch-batch-size=20000 -o="$WORK/gen.dbdata"
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_gen WITH (FORCE)" >/dev/null
  restore_pg_dst -s="$WORK/gen.dbschema" -d="$WORK/gen.dbdata"
  expect_eq "pg-generated (portable to postgres, as plain values)" "$pwant" "$(pg_q $IT_NAME-pg-dst it_gen "$pq")"
  echo "ok   pg-generated (portable: carried as plain values, and the dump says so)"
}

# Bug 0018: foreign keys are added after every table exists, so a cycle
# of foreign keys can be restored, and a schema with drop statements can
# be applied twice. The tables of the cycle hold no rows: loading data
# into a cycle is issue #24. The self-reference and the parent/child
# pair do hold rows.
case_pg-fk-cycle() {
  pg_fresh it_fk
  pg_load $IT_NAME-pg-src it_fk <<'SQL'
CREATE TABLE a (id int PRIMARY KEY, b_id int);
CREATE TABLE b (id int PRIMARY KEY, a_id int REFERENCES a(id));
ALTER TABLE a ADD CONSTRAINT a_b_fk FOREIGN KEY (b_id) REFERENCES b(id) DEFERRABLE INITIALLY DEFERRED;
CREATE TABLE tree (id int PRIMARY KEY, parent int REFERENCES tree(id) ON DELETE CASCADE);
CREATE TABLE zparent (id int PRIMARY KEY);
CREATE TABLE child (id int PRIMARY KEY, p int NOT NULL REFERENCES zparent(id) ON UPDATE CASCADE);
CREATE TABLE pt (id int PRIMARY KEY, p int REFERENCES zparent(id)) PARTITION BY HASH (id);
CREATE TABLE pt0 PARTITION OF pt FOR VALUES WITH (modulus 2, remainder 0);
CREATE TABLE pt1 PARTITION OF pt FOR VALUES WITH (modulus 2, remainder 1);
INSERT INTO tree SELECT g, NULLIF(g / 2, 0) FROM generate_series(1, 5000) g;
INSERT INTO zparent SELECT g FROM generate_series(1, 100) g;
INSERT INTO child SELECT g, 1 + g % 100 FROM generate_series(1, 20000) g;
INSERT INTO pt SELECT g, 1 + g % 100 FROM generate_series(1, 2000) g;
ANALYZE;
SQL
  local q="SELECT 'fk ' || conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid) || ' parent=' || (conparentid <> 0) FROM pg_constraint WHERE contype = 'f' AND connamespace = 'public'::regnamespace
UNION ALL SELECT 'rows ' || (SELECT count(*) FROM tree) || ' ' || (SELECT count(*) FROM zparent) || ' ' || (SELECT count(*) || ' ' || sum(p) FROM child) || ' ' || (SELECT count(*) FROM pt)
ORDER BY 1"
  local want; want="$(pg_q $IT_NAME-pg-src it_fk "$q")"
  [[ "$want" == *"fk a a_b_fk"* && "$want" == *"fk b b_a_id_fkey"* ]] || { echo "FAIL pg-fk-cycle: fixture is not as expected" >&2; echo "$want" >&2; return 1; }

  dbdr_pg_src -db=it_fk --only=schema -o="$WORK/fk.sql" 2>"$WORK/fk.err"
  grep -q "foreign-key cycle among" "$WORK/fk.err" \
    || { echo "FAIL pg-fk-cycle: the dump did not report the cycle on the terminal" >&2; cat "$WORK/fk.err" >&2; return 1; }
  dbdr_pg_src -db=it_fk --only=data -fmt=native -o="$WORK/fk.zip"
  restore_pg_dst -s="$WORK/fk.sql" -d="$WORK/fk.zip"
  compare "pg-fk-cycle (schema and data)" "$want" "$(pg_q $IT_NAME-pg-dst it_fk "$q")"
  expect_fail "pg-fk-cycle (a foreign key is enforced after the restore)" "violates foreign key" \
    pg_q $IT_NAME-pg-dst it_fk "INSERT INTO child VALUES (99999, 12345)"

  # With drop statements, the file can be applied over itself.
  dbdr_pg_src -db=it_fk --only=schema --add-drop-statement -o="$WORK/fkdrop.sql" 2>/dev/null
  restore_pg_dst -s="$WORK/fkdrop.sql"
  restore_pg_dst -s="$WORK/fkdrop.sql" -d="$WORK/fk.zip"
  compare "pg-fk-cycle (schema with drops, applied twice)" "$want" "$(pg_q $IT_NAME-pg-dst it_fk "$q")"
}

# Issue #26: a dump and a restore take the password from a private file,
# with no DBDR_PASSWORD in the environment. A file others can read, a
# missing one, and the flag together with the variable are refused.
case_pg-password-file() {
  pg_fresh it_pw
  pg_load $IT_NAME-pg-src it_pw <<'SQL'
CREATE TABLE t (id int PRIMARY KEY, v text);
INSERT INTO t SELECT g, 'v' || g FROM generate_series(1, 5000) g;
SQL
  local q="SELECT count(*) || ' ' || sum(hashtext(t::text)::bigint) FROM t"
  local want; want="$(pg_q $IT_NAME-pg-src it_pw "$q")"
  local secret="$WORK/secret"
  ( umask 077; printf '%s\n' "$PASSWORD" > "$secret" )

  expect_fail "pg-password-file (flag and DBDR_PASSWORD together)" "both set" \
    dbdr_pg_src -db=it_pw --only=schema --password-file="$secret" -o="$WORK/pw.sql"
  (
    unset DBDR_PASSWORD
    dbdr_pg_src -db=it_pw --only=schema --password-file="$secret" -o="$WORK/pw.sql" </dev/null
    dbdr_pg_src -db=it_pw --only=data -fmt=native --password-file="$secret" -o="$WORK/pw.zip" </dev/null
    restore_pg_dst -s="$WORK/pw.sql" -d="$WORK/pw.zip" --password-file="$secret" </dev/null
    "$WORK/dbdr" list-databases -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable --password-file="$secret" </dev/null | grep -qx it_pw
    chmod 644 "$secret"
    expect_fail "pg-password-file (file readable by others)" "readable by group or others" \
      dbdr_pg_src -db=it_pw --only=schema --password-file="$secret" -o="$WORK/pw2.sql"
    expect_fail "pg-password-file (missing file)" "no such file" \
      restore_pg_dst -s="$WORK/pw.sql" --password-file="$WORK/nope"
  )
  compare "pg-password-file (dump and restore with the file only)" "$want" "$(pg_q $IT_NAME-pg-dst it_pw "$q")"
}

# Issue #39: a schema dump names what the source has and it does not
# write, on the terminal and in the file's header, and --strict-schema
# makes that an error with nothing written.
case_pg-left-out() {
  pg_fresh it_left
  pg_q $IT_NAME-pg-src postgres "DROP ROLE IF EXISTS it_left_reader" >/dev/null
  pg_load $IT_NAME-pg-src it_left <<'SQL'
CREATE EXTENSION pg_trgm;
CREATE TYPE mood AS ENUM ('sad', 'ok');
CREATE TABLE t (id int PRIMARY KEY, v text, w text);
CREATE TABLE t_log (id int, v text);
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER t_touch BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION touch();
CREATE RULE t_keep AS ON DELETE TO t DO ALSO INSERT INTO t_log VALUES (OLD.id, OLD.v);
CREATE MATERIALIZED VIEW t_mv AS SELECT id, v FROM t;
CREATE INDEX t_mv_v ON t_mv (v);
CREATE STATISTICS t_vw (dependencies) ON v, w FROM t;
CREATE FUNCTION mood_eq_text(mood, text) RETURNS boolean LANGUAGE sql IMMUTABLE AS 'SELECT $1::text = $2';
CREATE OPERATOR === (LEFTARG = mood, RIGHTARG = text, FUNCTION = mood_eq_text);
CREATE FUNCTION int_to_mood(int) RETURNS mood LANGUAGE sql IMMUTABLE AS 'SELECT ''ok''::mood';
CREATE CAST (int AS mood) WITH FUNCTION int_to_mood(int);
CREATE AGGREGATE biggest(int) (SFUNC = int4larger, STYPE = int, SORTOP = >);
CREATE ROLE it_left_reader;
ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO it_left_reader;
SQL
  dbdr_pg_src -db=it_left --only=schema -o="$WORK/left.sql" 2>"$WORK/left.err"
  local want
  for want in "rule (1): public.t.t_keep" "index on a materialized view (1): public.t_mv_v" \
      "statistics object (1): public.t_vw" "operator (1): public.===" "cast (1): integer AS public.mood" \
      "aggregate (ordered-set, moving, or with a sort operator) (1): public.biggest(integer)" \
      "default privileges (1): public for role postgres"; do
    grep -qF "$want" "$WORK/left.err" || { echo "FAIL pg-left-out: the dump did not print [$want]" >&2; cat "$WORK/left.err" >&2; return 1; }
    grep -qF -- "--   $want" "$WORK/left.sql" || { echo "FAIL pg-left-out: the schema file's header lacks [$want]" >&2; head -30 "$WORK/left.sql" >&2; return 1; }
  done
  echo "ok   pg-left-out (7 kinds named on the terminal and in the file's header)"
  # What dbdr writes is not on the list, and none of pg_trgm's own
  # functions is listed one by one.
  if grep -qE "similarity|^  (extension|enum type|function|trigger) " "$WORK/left.err"; then
    echo "FAIL pg-left-out: an object dbdr writes, or an extension's own function, is listed" >&2; cat "$WORK/left.err" >&2; return 1
  fi

  rm -f "$WORK/strict.sql"
  expect_fail "pg-left-out (--strict-schema)" "rule (1): public.t.t_keep" \
    dbdr_pg_src -db=it_left --only=schema --strict-schema -o="$WORK/strict.sql"
  if [ -s "$WORK/strict.sql" ]; then echo "FAIL pg-left-out: --strict-schema left a schema file behind" >&2; return 1; fi
  echo "ok   pg-left-out (--strict-schema wrote nothing)"

  # A database with nothing left out passes --strict-schema, without a note.
  pg_fresh it_left
  pg_load $IT_NAME-pg-src it_left <<'SQL'
CREATE EXTENSION pg_trgm;
CREATE TYPE mood AS ENUM ('sad', 'ok');
CREATE SEQUENCE loose_seq;
CREATE TABLE t (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, v text, m mood);
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER t_touch BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION touch();
ALTER TABLE t ENABLE ROW LEVEL SECURITY;
CREATE POLICY t_all ON t USING (true);
GRANT SELECT ON t TO PUBLIC;
SQL
  dbdr_pg_src -db=it_left --only=schema --strict-schema -o="$WORK/clean.sql" 2>"$WORK/clean.err"
  if grep -q "does not write" "$WORK/clean.err" || grep -q "NOT IN THIS FILE" "$WORK/clean.sql"; then
    echo "FAIL pg-left-out: a database with nothing left out got a note" >&2; cat "$WORK/clean.err" >&2; return 1
  fi
  echo "ok   pg-left-out (nothing left out: no note, --strict-schema passes)"
  pg_q $IT_NAME-pg-src postgres "DROP DATABASE it_left WITH (FORCE)" >/dev/null
  pg_q $IT_NAME-pg-src postgres "DROP ROLE IF EXISTS it_left_reader" >/dev/null
}

# Issue #25: what a dump holds when rows are inserted while it runs. The
# documented rule for a table that only receives inserts: every row that
# was there before the dump started is in the dump exactly once; rows
# inserted during the dump may or may not be. Inserts run for the whole
# of the dump here, and the rule is checked, whatever the timing.
case_ch-writes-during-dump() {
  ch_fresh it_live
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_live.ev (id UInt64, v UInt32) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_live.ev SELECT number, number % 7 FROM numbers(1, 400000);
SQL
  local before=400000
  : > "$WORK/live.run"
  (
    n=$before
    while [ -e "$WORK/live.run" ]; do
      ch_q $IT_NAME-ch-src "INSERT INTO it_live.ev SELECT number, 1 FROM numbers($((n + 1)), 20000)" || exit 1
      n=$((n + 20000))
    done
  ) &
  local writer=$!
  sleep 1
  dbdr_ch_src -db=it_live --only=schema -o="$WORK/live.sql"
  dbdr_ch_src -db=it_live --only=data -fmt=native --fetch-batch-size=20000 -o="$WORK/live.zip"
  rm -f "$WORK/live.run"
  wait "$writer" || { echo "FAIL ch-writes-during-dump: the background inserts failed" >&2; return 1; }
  local after; after="$(ch_q $IT_NAME-ch-src "SELECT count() FROM it_live.ev")"
  [ "$after" -gt "$before" ] || { echo "FAIL ch-writes-during-dump: nothing was inserted during the dump" >&2; return 1; }

  restore_ch_dst -s="$WORK/live.sql" -d="$WORK/live.zip"
  local got; got="$(ch_q $IT_NAME-ch-dst "SELECT countIf(id <= $before), uniqExactIf(id, id <= $before), count() = uniqExact(id), count() >= $before, count() <= $after FROM it_live.ev" | tr '\t' ' ')"
  expect_eq "ch-writes-during-dump (rows from before the dump: all, once; no row twice; total between before and after)" \
    "$before $before 1 1 1" "$got"
  echo "ok   ch-writes-during-dump ($before rows before, $after after, $(ch_q $IT_NAME-ch-dst "SELECT count() FROM it_live.ev") in the dump)"
}

# Issue #27: --include-table and --exclude-table, on a dump and on a
# restore, on both engines. What is left out is named; an include
# pattern that matches nothing is an error; a schema dump that keeps a
# view while leaving out a table it reads or writes is refused; one
# table of an archive can be restored alone, and a materialized view
# does not fire while it is.
case_table-filter() {
  ch_fresh it_filter
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_filter.orders (id UInt32, day Date, qty UInt32) ENGINE = MergeTree ORDER BY id;
CREATE TABLE it_filter.scratch (id UInt32) ENGINE = MergeTree ORDER BY id;
CREATE TABLE it_filter.daily (day Date, qty UInt64) ENGINE = SummingMergeTree ORDER BY day;
CREATE MATERIALIZED VIEW it_filter.daily_mv TO it_filter.daily AS SELECT day, sum(qty) AS qty FROM it_filter.orders GROUP BY day;
INSERT INTO it_filter.orders SELECT number, toDate('2026-01-01') + number % 30, number % 9 FROM numbers(50000);
INSERT INTO it_filter.scratch SELECT number FROM numbers(1000);
SQL
  local q="SELECT (SELECT count() FROM it_filter.orders), (SELECT sum(qty) FROM it_filter.orders), (SELECT sum(qty) FROM it_filter.daily)"
  local want; want="$(ch_q $IT_NAME-ch-src "$q")"

  # A dump without the scratch table.
  dbdr_ch_src -db=it_filter --only=schema --exclude-table=scratch -o="$WORK/f.sql" 2>"$WORK/f.err"
  grep -qF "left out by --include-table/--exclude-table (1): it_filter.scratch" "$WORK/f.err" \
    || { echo "FAIL table-filter: the dump did not name what it left out" >&2; cat "$WORK/f.err" >&2; return 1; }
  dbdr_ch_src -db=it_filter --only=data -fmt=native --exclude-table='scr*' -o="$WORK/f.zip"
  restore_ch_dst -s="$WORK/f.sql" -d="$WORK/f.zip"
  compare "table-filter (clickhouse, dump without scratch)" "$want" "$(ch_q $IT_NAME-ch-dst "$q")"
  expect_eq "table-filter (clickhouse, scratch is not at the destination)" "0" \
    "$(ch_q $IT_NAME-ch-dst "SELECT count() FROM system.tables WHERE database = 'it_filter' AND name = 'scratch'")"

  expect_fail "table-filter (include pattern that matches nothing)" 'no table in database "it_filter" matches nope' \
    dbdr_ch_src -db=it_filter --only=schema --include-table=orders,nope -o="$WORK/f2.sql"
  expect_fail "table-filter (a view kept, its target left out)" "daily_mv (MaterializedView) depends on daily" \
    dbdr_ch_src -db=it_filter --only=schema --exclude-table=daily -o="$WORK/f2.sql"
  expect_fail "table-filter (a view kept, its source left out)" "daily_mv (MaterializedView) depends on orders" \
    dbdr_ch_src -db=it_filter --exclude-table=orders -o="$WORK/f2.sql"

  # One table of a full archive, restored alone: the view must not fire.
  dbdr_ch_src -db=it_filter --only=schema -o="$WORK/full.sql"
  dbdr_ch_src -db=it_filter --only=data -fmt=native -o="$WORK/full.zip"
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_filter SYNC"
  restore_ch_dst -s="$WORK/full.sql"
  restore_ch_dst -d="$WORK/full.zip" --include-table=orders 2>"$WORK/f.err"
  grep -qF "it_filter.daily" "$WORK/f.err" && grep -qF "it_filter.scratch" "$WORK/f.err" \
    || { echo "FAIL table-filter: the restore did not name what it left out" >&2; cat "$WORK/f.err" >&2; return 1; }
  expect_eq "table-filter (clickhouse, one table restored alone; its view did not fire)" "50000 0 0" \
    "$(ch_q $IT_NAME-ch-dst "SELECT (SELECT count() FROM it_filter.orders), (SELECT count() FROM it_filter.daily), (SELECT count() FROM it_filter.scratch)" | tr '\t' ' ')"
  # ...and the rest afterwards, without doubling.
  restore_ch_dst -d="$WORK/full.zip" --exclude-table=orders
  compare "table-filter (clickhouse, the rest restored afterwards)" "$want" "$(ch_q $IT_NAME-ch-dst "$q")"
  expect_fail "table-filter (restore: include pattern that matches nothing)" "matches nope" \
    restore_ch_dst -d="$WORK/full.zip" --include-table=nope --append
  expect_fail "table-filter (restore: filter with a same-engine schema file)" "cannot be applied to a same-engine schema file" \
    restore_ch_dst -s="$WORK/full.sql" -d="$WORK/full.zip" --include-table=orders

  # Postgres: schemas, a sequence that goes with its table, a foreign key.
  pg_fresh it_filter
  pg_load $IT_NAME-pg-src it_filter <<'SQL'
CREATE SCHEMA audit;
CREATE TABLE orders (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, qty int NOT NULL);
CREATE TABLE items (id serial PRIMARY KEY, order_id int NOT NULL REFERENCES orders(id));
CREATE TABLE scratch (id serial PRIMARY KEY, v text);
CREATE TABLE audit.orders (id int PRIMARY KEY, note text);
INSERT INTO orders (qty) SELECT g % 5 FROM generate_series(1, 3000) g;
INSERT INTO items (order_id) SELECT 1 + g % 3000 FROM generate_series(1, 9000) g;
INSERT INTO scratch (v) SELECT 'x' FROM generate_series(1, 100);
INSERT INTO audit.orders SELECT g, 'n' FROM generate_series(1, 50) g;
SQL
  local pq="SELECT (SELECT count(*) || ' ' || sum(qty) FROM orders) || ' ' || (SELECT count(*) || ' ' || sum(order_id) FROM items) || ' ' || (SELECT count(*) FROM audit.orders)"
  local pwant; pwant="$(pg_q $IT_NAME-pg-src it_filter "$pq")"
  dbdr_pg_src -db=it_filter --only=schema --exclude-table=scratch -o="$WORK/pf.sql" 2>"$WORK/pf.err"
  grep -qF "left out by --include-table/--exclude-table (1): public.scratch" "$WORK/pf.err" \
    || { echo "FAIL table-filter: the postgres dump did not name what it left out" >&2; cat "$WORK/pf.err" >&2; return 1; }
  dbdr_pg_src -db=it_filter --only=data -fmt=native --exclude-table=scratch -o="$WORK/pf.zip"
  restore_pg_dst -s="$WORK/pf.sql" -d="$WORK/pf.zip"
  compare "table-filter (postgres, dump without scratch)" "$pwant" "$(pg_q $IT_NAME-pg-dst it_filter "$pq")"
  expect_eq "table-filter (postgres, neither scratch nor its sequence is at the destination)" "0" \
    "$(pg_q $IT_NAME-pg-dst it_filter "SELECT count(*) FROM pg_class WHERE relname LIKE 'scratch%'")"
  expect_fail "table-filter (postgres, a foreign key to a table left out)" "table public.items depends on public.orders" \
    dbdr_pg_src -db=it_filter --only=schema --exclude-table=public.orders -o="$WORK/pf2.sql"

  # One schema's table out of a full archive; a bare name means every schema.
  dbdr_pg_src -db=it_filter --only=schema -o="$WORK/pfull.sql"
  dbdr_pg_src -db=it_filter --only=data -fmt=native -o="$WORK/pfull.zip"
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_filter WITH (FORCE)" >/dev/null
  restore_pg_dst -s="$WORK/pfull.sql"
  restore_pg_dst -d="$WORK/pfull.zip" --include-table='audit.*'
  expect_eq "table-filter (postgres, one schema's table restored alone)" "0 0 50" \
    "$(pg_q $IT_NAME-pg-dst it_filter "SELECT (SELECT count(*) FROM orders) || ' ' || (SELECT count(*) FROM items) || ' ' || (SELECT count(*) FROM audit.orders)")"
  restore_pg_dst -d="$WORK/pfull.zip" --include-table=orders,items --exclude-table='audit.*'
  compare "table-filter (postgres, the rest restored afterwards)" "$pwant" "$(pg_q $IT_NAME-pg-dst it_filter "$pq")"

  # Portable, across engines: the scratch table is left out of the load.
  dbdr_pg_src -db=it_filter --only=schema -fmt=portable --include-table=public.orders,scratch -o="$WORK/pf.dbschema" 2>/dev/null
  dbdr_pg_src -db=it_filter --only=data -fmt=portable --include-table=public.orders,scratch -o="$WORK/pf.dbdata" 2>/dev/null
  ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_filter SYNC"
  restore_ch_dst -s="$WORK/pf.dbschema" -d="$WORK/pf.dbdata" --exclude-table=scratch
  expect_eq "table-filter (portable to clickhouse, scratch left out on restore)" "3000 1" \
    "$(ch_q $IT_NAME-ch-dst "SELECT (SELECT count() FROM it_filter.orders), (SELECT count() FROM system.tables WHERE database = 'it_filter')" | tr '\t' ' ')"
}

# Issue #22: a Postgres dump reads the schema, every table and the
# sequence values from one snapshot, while the database is written to.
# The writer adds, in one transaction each, a parent row, a child row
# that refers to it, and a row to a second pair of tables that must stay
# equal; it also moves rows of a chunked table from one end of its key
# to the other, which a dump without a snapshot would miss or repeat.
case_pg-snapshot() {
  pg_fresh it_snap
  pg_load $IT_NAME-pg-src it_snap <<'SQL'
CREATE TABLE parent (id serial PRIMARY KEY, v int NOT NULL);
CREATE TABLE child (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, parent_id int NOT NULL REFERENCES parent(id));
CREATE TABLE ledger_a (n int PRIMARY KEY);
CREATE TABLE ledger_b (n int PRIMARY KEY);
CREATE TABLE moving (k int PRIMARY KEY, tag int NOT NULL);
INSERT INTO parent (v) SELECT g FROM generate_series(1, 20000) g;
INSERT INTO child (parent_id) SELECT g FROM generate_series(1, 20000) g;
INSERT INTO ledger_a SELECT g FROM generate_series(1, 20000) g;
INSERT INTO ledger_b SELECT g FROM generate_series(1, 20000) g;
INSERT INTO moving SELECT g, g FROM generate_series(1, 200000) g;
ANALYZE;
SQL
  : > "$WORK/snap.run"
  (
    i=0
    while [ -e "$WORK/snap.run" ]; do
      i=$((i + 1))
      pg_q $IT_NAME-pg-src it_snap "BEGIN;
        WITH p AS (INSERT INTO parent (v) VALUES (0) RETURNING id) INSERT INTO child (parent_id) SELECT id FROM p;
        INSERT INTO ledger_b VALUES ($((20000 + i)));
        INSERT INTO ledger_a VALUES ($((20000 + i)));
        UPDATE moving SET k = k + 1000000 WHERE k BETWEEN $((i * 50 - 49)) AND $((i * 50));
        COMMIT;" >/dev/null || exit 1
    done
  ) &
  local writer=$!
  sleep 1
  dbdr_pg_src -db=it_snap --only=data -fmt=native --fetch-batch-size=10000 \
    --schema-output="$WORK/snap.sql" -o="$WORK/snap.zip"
  rm -f "$WORK/snap.run"
  wait "$writer" || { echo "FAIL pg-snapshot: the background writer failed" >&2; return 1; }
  local after; after="$(pg_q $IT_NAME-pg-src it_snap "SELECT count(*) FROM ledger_a")"

  # The foreign key is in place while the data loads: a child whose
  # parent is not in the dump would stop the restore here.
  restore_pg_dst -s="$WORK/snap.sql" -d="$WORK/snap.zip"
  local got; got="$(pg_q $IT_NAME-pg-dst it_snap "SELECT
      (SELECT count(*) FROM ledger_a) = (SELECT count(*) FROM ledger_b)
      AND NOT EXISTS (SELECT 1 FROM ledger_a a FULL JOIN ledger_b b USING (n) WHERE a.n IS NULL OR b.n IS NULL),
      (SELECT count(*) FROM parent) = (SELECT count(*) FROM child),
      (SELECT count(*) || ' ' || count(DISTINCT tag) FROM moving),
      (SELECT last_value >= (SELECT max(id) FROM parent) FROM parent_id_seq),
      (SELECT last_value >= (SELECT max(id) FROM child) FROM pg_sequences WHERE sequencename = 'child_id_seq'),
      (SELECT count(*) FROM ledger_a) < $after" | tr '|' ' ')"
  expect_eq "pg-snapshot (pairs equal; parents = children; every moving row once; sequences not behind; taken before the writes ended)" \
    "t t 200000 200000 t t t" "$got"
  echo "ok   pg-snapshot (one moment across tables, ranges and sequences, with writes running; $after ledger rows at the end)"
  # A row inserted after the restore does not collide with a restored id.
  pg_q $IT_NAME-pg-dst it_snap "INSERT INTO parent (v) VALUES (1); INSERT INTO child (parent_id) VALUES (1)" >/dev/null
  echo "ok   pg-snapshot (new rows after the restore get fresh ids)"

  # The portable pair, also from one run.
  : > "$WORK/snap.run"
  ( i=500000; while [ -e "$WORK/snap.run" ]; do i=$((i + 1)); pg_q $IT_NAME-pg-src it_snap "BEGIN; INSERT INTO ledger_b VALUES ($i); INSERT INTO ledger_a VALUES ($i); COMMIT;" >/dev/null || exit 1; done ) &
  writer=$!
  sleep 1
  dbdr_pg_src -db=it_snap --only=data -fmt=portable --fetch-batch-size=10000 \
    --schema-output="$WORK/snap.dbschema" -o="$WORK/snap.dbdata" 2>/dev/null
  rm -f "$WORK/snap.run"
  wait "$writer" || { echo "FAIL pg-snapshot: the background writer failed" >&2; return 1; }
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_snap WITH (FORCE)" >/dev/null
  restore_pg_dst -s="$WORK/snap.dbschema" -d="$WORK/snap.dbdata"
  expect_eq "pg-snapshot (portable: pairs equal)" "t" \
    "$(pg_q $IT_NAME-pg-dst it_snap "SELECT (SELECT count(*) FROM ledger_a) = (SELECT count(*) FROM ledger_b) AND (SELECT count(*) FROM parent) = (SELECT count(*) FROM child)")"
  echo "ok   pg-snapshot (portable schema and data from one run)"
}

# Issue #21: a dump writes a manifest; `dbdr verify` checks the files
# against it and a restored database against it; --require-table fails a
# dump that a login with too few grants would otherwise write smaller.
verify_() { "$WORK/dbdr" verify "$@"; }
case_manifest-verify() {
  local m="$WORK/mf" bad="$WORK/mfbad"
  rm -rf "$m" "$bad"; mkdir -p "$m" "$bad"

  # ---- Postgres, native, with checksums
  pg_fresh it_mf
  pg_load $IT_NAME-pg-src it_mf <<'SQL'
CREATE TABLE orders (id int PRIMARY KEY, note text, amount numeric(10,2), at timestamptz);
CREATE TABLE empty_one (id int PRIMARY KEY);
CREATE TABLE ev (id int, day date NOT NULL) PARTITION BY RANGE (day);
CREATE TABLE ev_1 PARTITION OF ev FOR VALUES FROM ('2026-01-01') TO ('2026-07-01');
CREATE TABLE ev_2 PARTITION OF ev FOR VALUES FROM ('2026-07-01') TO ('2027-01-01');
INSERT INTO orders SELECT g, 'n' || g, g / 7.0, timestamptz '2026-01-01 00:00+00' + g * interval '1 minute' FROM generate_series(1, 50000) g;
INSERT INTO ev SELECT g, date '2026-01-01' + g % 365 FROM generate_series(1, 3000) g;
ANALYZE;
SQL
  dbdr_pg_src -db=it_mf --only=data -fmt=native --fetch-batch-size=10000 --manifest-checksums \
    --schema-output="$m/pg.sql" -o="$m/pg.zip" 2>"$m/pg.err"
  local mf="$m/pg.zip.manifest.json"
  [ -f "$mf" ] || { echo "FAIL manifest-verify: no manifest was written" >&2; cat "$m/pg.err" >&2; return 1; }
  expect_eq "manifest-verify (manifest is private to its owner)" "600" "$(python3 -c 'import os, sys; print(oct(os.stat(sys.argv[1]).st_mode & 0o777)[2:])' "$mf")"
  expect_eq "manifest-verify (postgres manifest: tables, rows, checksums, files)" "empty_one=0 ev_1=1528 ev_2=1472 orders=50000 | exact=True sums=4 | pg.sql pg.zip | postgres native" \
    "$(python3 - "$mf" <<'PY'
import json, sys
r = json.load(open(sys.argv[1]))
t = r["databases"][0]["tables"]
print(" ".join("%s=%d" % (x["name"].split(".")[1], x["rows"]) for x in t), "|",
      "exact=%s sums=%d" % (all(x["rows_exact"] for x in t), sum(1 for x in t if x.get("checksum", "").startswith("pg-"))), "|",
      " ".join(sorted(f["path"] for f in r["files"] if len(f["sha256"]) == 64 and f["bytes"] > 0)), "|", r["engine"], r["format"])
PY
)"
  echo "ok   manifest-verify (postgres manifest lists every table, row count, checksum and file)"
  expect_eq "manifest-verify (sha256 in the manifest is the file's)" "$(shasum -a 256 "$m/pg.zip" | cut -d' ' -f1)" \
    "$(python3 -c 'import json,sys; print([f["sha256"] for f in json.load(open(sys.argv[1]))["files"] if f["path"]=="pg.zip"][0])' "$mf")"

  verify_ "$mf" >"$m/v.out" || { echo "FAIL manifest-verify: an untouched dump did not verify" >&2; cat "$m/v.out" >&2; return 1; }
  echo "ok   manifest-verify (untouched files verify, with no database)"

  # The manifest against the source itself: its rows and checksums are
  # the source's.
  verify_ "$mf" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable >"$m/v.out" 2>&1 \
    || { echo "FAIL manifest-verify: the manifest does not match the source" >&2; cat "$m/v.out" >&2; return 1; }
  echo "ok   manifest-verify (the manifest's rows and checksums match the postgres source)"

  # Damage a copy three ways.
  cp "$m"/pg.* "$bad"/
  local size; size=$(wc -c <"$bad/pg.zip" | tr -d ' ')
  head -c $((size - 100)) "$m/pg.zip" >"$bad/pg.zip"
  expect_fail "manifest-verify (a truncated archive)" "pg.zip: truncated" verify_ "$bad/pg.zip.manifest.json"
  cp "$m/pg.zip" "$bad/pg.zip"
  printf 'X' | dd of="$bad/pg.zip" bs=1 seek=$((size / 2)) conv=notrunc 2>/dev/null
  expect_fail "manifest-verify (one byte changed)" "pg.zip: changed: same size" verify_ "$bad/pg.zip.manifest.json"
  rm "$bad/pg.sql"; cp "$m/pg.zip" "$bad/pg.zip"
  expect_fail "manifest-verify (a missing file)" "pg.sql: missing" verify_ "$bad/pg.zip.manifest.json"

  # A restored database against the manifest.
  restore_pg_dst -s="$m/pg.sql" -d="$m/pg.zip"
  local pgv=(-e=postgres -un=postgres -pn="$PG_DST" --tls=disable)
  verify_ "$mf" "${pgv[@]}" >"$m/v.out" 2>&1 || { echo "FAIL manifest-verify: a faithful restore did not verify" >&2; cat "$m/v.out" >&2; return 1; }
  grep -qF "ok   table it_mf.public.orders: 50000 rows, checksum as recorded" "$m/v.out" \
    || { echo "FAIL manifest-verify: no checksum line for orders" >&2; cat "$m/v.out" >&2; return 1; }
  echo "ok   manifest-verify (a restored postgres database verifies: rows and checksums)"
  pg_q $IT_NAME-pg-dst it_mf "UPDATE orders SET note = 'changed' WHERE id = 31337" >/dev/null
  expect_fail "manifest-verify (one value changed after the restore)" "it_mf.public.orders: 50000 rows as recorded, but the content differs" verify_ "$mf" "${pgv[@]}"
  pg_q $IT_NAME-pg-dst it_mf "DELETE FROM ev WHERE id = 7" >/dev/null
  expect_fail "manifest-verify (one row missing after the restore)" "rows, the manifest says" verify_ "$mf" "${pgv[@]}"
  pg_q $IT_NAME-pg-dst it_mf "DROP TABLE empty_one" >/dev/null
  expect_fail "manifest-verify (a table missing after the restore)" "FAIL table it_mf.public.empty_one" verify_ "$mf" "${pgv[@]}"

  # Portable, loaded into ClickHouse: rows are compared across engines.
  ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_mf SYNC"
  dbdr_pg_src -db=it_mf --only=data -fmt=portable --manifest-checksums \
    --schema-output="$m/p.dbschema" -o="$m/p.dbdata" 2>/dev/null
  restore_ch_dst -s="$m/p.dbschema" -d="$m/p.dbdata" 2>/dev/null
  verify_ "$m/p.dbdata.manifest.json" -e=clickhouse -un=default -pn="$CH_DST_TCP" --tls=disable >"$m/v.out" 2>&1 \
    || { echo "FAIL manifest-verify: postgres -> clickhouse did not verify" >&2; cat "$m/v.out" >&2; return 1; }
  grep -qF "ok   table it_mf.orders: 50000 rows (checksum not compared" "$m/v.out" \
    || { echo "FAIL manifest-verify: unexpected cross-engine output" >&2; cat "$m/v.out" >&2; return 1; }
  echo "ok   manifest-verify (postgres -> clickhouse: row counts verify, checksums are not compared)"

  # ---- ClickHouse
  ch_fresh it_mf
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_mf.orders (id UInt32, note String) ENGINE = MergeTree ORDER BY id;
CREATE TABLE it_mf.secret (id UInt32) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_mf.orders SELECT number, toString(number) FROM numbers(40000);
INSERT INTO it_mf.secret SELECT number FROM numbers(500);
DROP USER IF EXISTS it_limited;
SQL
  ch_q $IT_NAME-ch-src "CREATE USER it_limited IDENTIFIED BY '$PASSWORD'"
  ch_q $IT_NAME-ch-src "GRANT SELECT ON it_mf.orders TO it_limited"

  dbdr_ch_src -db=it_mf --only=data -fmt=native --manifest-checksums --schema-output="$m/ch.sql" -o="$m/ch.zip" 2>/dev/null
  expect_eq "manifest-verify (clickhouse native manifest)" "orders=40000 secret=500 exact=False sums=2" \
    "$(python3 -c 'import json,sys; t=json.load(open(sys.argv[1]))["databases"][0]["tables"]; print(" ".join("%s=%d"%(x["name"],x["rows"]) for x in t), "exact=%s"%any(x["rows_exact"] for x in t), "sums=%d"%sum(1 for x in t if x.get("checksum","").startswith("ch-")))' "$m/ch.zip.manifest.json")"
  verify_ "$m/ch.zip.manifest.json" -un=default -pn="$CH_SRC_TCP" --tls=disable --strict >"$m/v.out" 2>&1 \
    || { echo "FAIL manifest-verify: the manifest does not match the clickhouse source" >&2; cat "$m/v.out" >&2; return 1; }
  echo "ok   manifest-verify (the manifest's rows and checksums match the clickhouse source)"
  restore_ch_dst -s="$m/ch.sql" -d="$m/ch.zip" 2>/dev/null
  local chv=(-un=default -pn="$CH_DST_TCP" --tls=disable)
  verify_ "$m/ch.zip.manifest.json" "${chv[@]}" --strict >"$m/v.out" 2>&1 \
    || { echo "FAIL manifest-verify: a restored clickhouse database did not verify" >&2; cat "$m/v.out" >&2; return 1; }
  echo "ok   manifest-verify (a restored clickhouse database verifies: rows and checksums)"
  ch_q $IT_NAME-ch-dst "ALTER TABLE it_mf.orders UPDATE note = 'x' WHERE id = 5 SETTINGS mutations_sync = 2"
  expect_fail "manifest-verify (clickhouse: one value changed)" "the content differs" verify_ "$m/ch.zip.manifest.json" "${chv[@]}"

  # A login that may read one table of two sees a smaller database.
  "$WORK/dbdr" -un=it_limited -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable \
    -db=it_mf --only=data -fmt=native -o="$m/lim.zip" 2>/dev/null
  expect_eq "manifest-verify (a login with too few grants: a smaller dump, and the manifest says what is in it)" "orders" \
    "$(python3 -c 'import json,sys; print(" ".join(x["name"] for x in json.load(open(sys.argv[1]))["databases"][0]["tables"]))' "$m/lim.zip.manifest.json")"
  rm -f "$m/req.zip"
  expect_fail "manifest-verify (--require-table with too few grants)" 'does not show secret to this login' \
    "$WORK/dbdr" -un=it_limited -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable \
    -db=it_mf --only=data -fmt=native --require-table=orders,secret -o="$m/req.zip"
  [ ! -e "$m/req.zip" ] && [ ! -e "$m/req.zip.manifest.json" ] \
    || { echo "FAIL manifest-verify: a refused dump left files behind" >&2; return 1; }
  echo "ok   manifest-verify (a refused dump leaves no archive and no manifest)"
  dbdr_ch_src -db=it_mf --only=data -fmt=native --require-table=orders,secret -o="$m/req.zip" 2>/dev/null
  echo "ok   manifest-verify (--require-table passes for a login that sees both)"
  expect_fail "manifest-verify (postgres: --require-table for a table that is not there)" 'does not show nope' \
    dbdr_pg_src -db=it_mf --only=schema --require-table=orders,nope -o="$m/req.sql"
  ch_q $IT_NAME-ch-src "DROP USER it_limited"
}

# Issue #31: each class of error has its own exit status, and
# --result-json writes a result that parses, with the same class in it.
# expect_code <label> <exit status> <class> <command...>
expect_code() {
  local label="$1" want="$2" class="$3"; shift 3
  local rc=0 r="$WORK/result.json"
  rm -f "$r"
  "$@" --result-json="$r" >"$WORK/result.out" 2>&1 || rc=$?
  if [ "$rc" != "$want" ]; then
    echo "FAIL exit-codes ($label): exit status $rc, want $want" >&2; tail -5 "$WORK/result.out" >&2; return 1
  fi
  local got; got="$(python3 - "$r" <<'PY'
import json, sys
r = json.load(open(sys.argv[1]))
assert r["result_version"] == 1 and isinstance(r["databases"], list) and isinstance(r["files"], list)
assert (r["outcome"] == "ok") == (r["exit_code"] == 0) == ("error" not in r)
print(r["exit_code"], r["error"]["class"] if "error" in r else "ok", "msg" if r.get("error", {}).get("message") or r["outcome"] == "ok" else "nomsg")
PY
)" || { echo "FAIL exit-codes ($label): the JSON result does not parse" >&2; cat "$r" >&2; return 1; }
  expect_eq "exit-codes ($label: JSON result)" "$want $class msg" "$got"
  echo "ok   exit-codes ($label: exit $want, class $class)"
}
case_exit-codes() {
  local x="$WORK/xc"; rm -rf "$x"; mkdir -p "$x"
  pg_fresh it_xc
  pg_load $IT_NAME-pg-src it_xc <<'SQL'
CREATE TABLE big (id int PRIMARY KEY, pad text);
CREATE TABLE small (id int PRIMARY KEY);
INSERT INTO big SELECT g, repeat('x', 200) FROM generate_series(1, 400000) g;
INSERT INTO small SELECT g FROM generate_series(1, 10) g;
ANALYZE;
SQL

  # 0, and what a successful dump's result holds.
  expect_code "a dump" 0 ok dbdr_pg_src -db=it_xc --only=data -fmt=native --schema-output="$x/s.sql" -o="$x/d.zip"
  expect_eq "exit-codes (a dump's result lists every table with rows, bytes, duration, and the files)" \
    "dump postgres native public.big=400000 public.small=10 True d.zip s.sql True" \
    "$(python3 - "$WORK/result.json" <<'PY'
import json, os, sys
r = json.load(open(sys.argv[1]))
t = r["databases"][0]["tables"]
print(r["command"], r["engine"], r["format"], " ".join("%s=%d" % (x["name"], x["rows"]) for x in t),
      all(x["bytes"] > 0 and x["duration_ms"] >= 0 and x["rows_exact"] for x in t),
      " ".join(sorted(os.path.basename(f["path"]) for f in r["files"])), r["manifest"].endswith("d.zip.manifest.json"))
PY
)"
  echo "ok   exit-codes (a dump's result lists every table with its row count)"
  # The result on stdout is JSON and nothing else.
  dbdr_pg_src -db=it_xc --only=schema -o="$x/s2.sql" --result-json=- 2>/dev/null | python3 -c 'import json,sys; assert json.load(sys.stdin)["outcome"] == "ok"' \
    || { echo "FAIL exit-codes: --result-json=- did not put clean JSON on stdout" >&2; return 1; }
  echo "ok   exit-codes (--result-json=- writes only the JSON to stdout)"

  # 2 usage
  expect_code "an unknown flag" 2 usage dbdr_pg_src -db=it_xc --no-such-flag
  expect_code "contradictory flags" 2 usage dbdr_pg_src -db=it_xc -fmt=native -o="$x/u.zip"
  expect_code "restore with nothing to restore" 2 usage restore_pg_dst
  # 3 connect
  DBDR_PASSWORD=wrong-password expect_code "a wrong password" 3 connect dbdr_pg_src -db=it_xc --only=schema -o="$x/c.sql"
  expect_code "nothing listening" 3 connect "$WORK/dbdr" -e=postgres -un=postgres -pn=1 --tls=disable -db=it_xc --only=schema -o="$x/c.sql"
  expect_code "clickhouse, a wrong user" 3 connect "$WORK/dbdr" -un=nobody_here -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable -db=default --only=schema -o="$x/c.sql"
  # 4 refused
  expect_code "a restore" 0 ok restore_pg_dst -s="$x/s.sql" -d="$x/d.zip"
  expect_eq "exit-codes (a native restore's result names the tables and leaves rows out)" "restore public.big,public.small False" \
    "$(python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); t=r["databases"][0]["tables"]; print(r["command"], ",".join(sorted(x["name"] for x in t)), any("rows" in x for x in t))' "$WORK/result.json")"
  expect_code "a destination that already holds rows" 4 refused restore_pg_dst -d="$x/d.zip"
  expect_code "a required table that is not there" 4 refused dbdr_pg_src -db=it_xc --only=schema --require-table=nope -o="$x/r.sql"
  expect_code "a table pattern that matches nothing" 4 refused dbdr_pg_src -db=it_xc --only=schema --include-table=nope -o="$x/r.sql"
  # 6 archive
  head -c 5000 "$x/d.zip" >"$x/cut.zip"
  expect_code "a truncated archive" 6 archive restore_pg_dst -d="$x/cut.zip" --append
  dbdr_pg_src -db=it_xc --only=data -fmt=portable --schema-output="$x/p.dbschema" -o="$x/p.dbdata" 2>/dev/null
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_xc WITH (FORCE)" >/dev/null
  local psize; psize=$(wc -c <"$x/p.dbdata" | tr -d ' ')
  head -c $((psize / 2)) "$x/p.dbdata" >"$x/cut.dbdata"
  expect_code "a truncated portable file" 6 archive restore_pg_dst -s="$x/p.dbschema" -d="$x/cut.dbdata"
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_xc WITH (FORCE)" >/dev/null
  printf 'not a dbdr file at all' >"$x/junk.dbdata"
  expect_code "a file that is not a dump" 6 archive restore_pg_dst -s="$x/p.dbschema" -d="$x/junk.dbdata"
  expect_code "a manifest that is not one" 6 archive verify_ "$x/s.sql"
  # A portable restore counts its rows.
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_xc WITH (FORCE)" >/dev/null
  expect_code "a portable restore" 0 ok restore_pg_dst -s="$x/p.dbschema" -d="$x/p.dbdata"
  expect_eq "exit-codes (a portable restore's result has the rows it loaded)" "400010" \
    "$(python3 -c 'import json,sys; print(sum(x["rows"] for x in json.load(open(sys.argv[1]))["databases"][0]["tables"]))' "$WORK/result.json")"
  # 7 verify
  expect_code "verify, nothing differs" 0 ok verify_ "$x/d.zip.manifest.json"
  cp "$x/d.zip" "$x/d.keep"; printf 'X' | dd of="$x/d.zip" bs=1 seek=3000 conv=notrunc 2>/dev/null
  expect_code "verify, a changed file" 7 verify_failed verify_ "$x/d.zip.manifest.json"
  mv "$x/d.keep" "$x/d.zip"

  # 5 connection lost: the server ends the dump's session part-way.
  (
    for _ in $(seq 1 400); do
      [ "$(pg_q $IT_NAME-pg-src postgres "SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE datname = 'it_xc' AND query LIKE 'COPY %' AND pid <> pg_backend_pid()")" != "0" ] && exit 0
      sleep 0.05
    done
    exit 1
  ) &
  local killer=$!
  expect_code "a session ended by the server during a dump" 5 connection_lost \
    dbdr_pg_src -db=it_xc --only=data -fmt=native --fetch-batch-size=2000 -o="$x/lost.zip"
  wait "$killer" || { echo "FAIL exit-codes: the dump's session was never ended" >&2; return 1; }
  [ ! -e "$x/lost.zip" ] && [ ! -e "$x/lost.zip.manifest.json" ] \
    || { echo "FAIL exit-codes: a failed dump left an archive or a manifest behind" >&2; return 1; }
  echo "ok   exit-codes (a failed dump leaves no archive and no manifest)"
}

# Issue #29: --dry-run connects, changes nothing, writes nothing, and
# fails with a specific message for a missing grant, an unsupported
# version pair, too little disk and a destination that is not empty.
#
# small_disk <dir> -- mounts a filesystem of a few MiB at <dir>. Returns
# non-zero where this machine offers no way to do that without asking.
SMALL_DISK_DEV=""
small_disk() {
  mkdir -p "$1"
  if [ "$(uname)" = "Darwin" ]; then
    SMALL_DISK_DEV="$(hdiutil attach -nomount ram://8192 2>/dev/null | awk '{print $1}')" || return 1
    [ -n "$SMALL_DISK_DEV" ] || return 1
    newfs_hfs "$SMALL_DISK_DEV" >/dev/null 2>&1 && mount -t hfs "$SMALL_DISK_DEV" "$1" 2>/dev/null \
      || { hdiutil detach "$SMALL_DISK_DEV" >/dev/null 2>&1; SMALL_DISK_DEV=""; return 1; }
  else
    sudo -n mount -t tmpfs -o size=4m tmpfs "$1" 2>/dev/null || return 1
    SMALL_DISK_DEV="tmpfs"
  fi
}
small_disk_off() {
  [ -n "$SMALL_DISK_DEV" ] || return 0
  if [ "$SMALL_DISK_DEV" = "tmpfs" ]; then sudo -n umount "$1" 2>/dev/null || true
  else umount "$1" 2>/dev/null || true; hdiutil detach "$SMALL_DISK_DEV" >/dev/null 2>&1 || true; fi
  SMALL_DISK_DEV=""
}
# dry <label> <exit status> <text the output must contain> <command...>
dry() {
  local label="$1" want="$2" needle="$3"; shift 3
  local out rc=0
  out="$("$@" --dry-run 2>&1)" || rc=$?
  if [ "$rc" != "$want" ] || [[ "$out" != *"$needle"* ]]; then
    echo "FAIL dry-run ($label): exit status $rc (want $want), looking for [$needle] in:" >&2; echo "$out" | grep -v "^warning\|^connecting" >&2; return 1
  fi
  echo "ok   dry-run ($label: exit $want; $needle)"
}
case_dry-run() {
  local y="$WORK/dry"; rm -rf "$y"; mkdir -p "$y"
  pg_fresh it_dry
  pg_load $IT_NAME-pg-src it_dry <<'SQL'
CREATE TABLE orders (id int PRIMARY KEY, pad text);
CREATE TABLE secret (id serial PRIMARY KEY);
INSERT INTO orders SELECT g, repeat(md5(g::text), 8) FROM generate_series(1, 150000) g;
INSERT INTO secret DEFAULT VALUES;
ANALYZE;
DROP ROLE IF EXISTS it_reader;
SQL
  pg_q $IT_NAME-pg-src it_dry "CREATE ROLE it_reader LOGIN PASSWORD '$PASSWORD'; GRANT SELECT ON orders TO it_reader" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "DROP ROLE IF EXISTS it_reader" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "CREATE ROLE it_reader LOGIN PASSWORD '$PASSWORD'" >/dev/null
  local as_reader=("$WORK/dbdr" -e=postgres -un=it_reader -pn="$PG_SRC" --tls=disable)
  local restore_as_reader=("$WORK/dbdr" restore -e=postgres -un=it_reader -pn="$PG_DST" --tls=disable)

  # ---- dump
  dry "a dump that can run" 0 "dry run passed; no file was written" \
    dbdr_pg_src -db=it_dry --only=data -fmt=native --schema-output="$y/s.sql" -o="$y/d.zip"
  dry "a dump: the grants are checked" 0 "ok   grants [it_dry]: the login may read all 3 selected object(s)" \
    dbdr_pg_src -db=it_dry --only=data -fmt=native -o="$y/d.zip"
  dry "a dump: the size is estimated against free disk" 0 "of table data to write to" \
    dbdr_pg_src -db=it_dry --only=data -fmt=native -o="$y/d.zip"
  [ -z "$(ls -A "$y")" ] || { echo "FAIL dry-run: a dry run of a dump wrote a file: $(ls -A "$y")" >&2; return 1; }
  echo "ok   dry-run (a dry run of a dump writes no file)"
  dry "a dump with a missing grant" 4 "the login lacks SELECT (or USAGE on the schema) on 1 object(s) of database \"it_dry\": public.secret" \
    "${as_reader[@]}" -db=it_dry --only=data -fmt=native -o="$y/d.zip"
  dry "a dump of only what the login may read" 0 "dry run passed" \
    "${as_reader[@]}" -db=it_dry --only=data -fmt=native --include-table=orders -o="$y/d.zip"
  dry "a dump with a required table that is not there" 4 "FAIL tables [it_dry]: --require-table" \
    dbdr_pg_src -db=it_dry --only=schema --require-table=nope -o="$y/s.sql"
  dry "a dump with a wrong password" 3 "password authentication failed" \
    env DBDR_PASSWORD=wrong "$WORK/dbdr" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable -db=it_dry --only=schema -o="$y/s.sql"

  if small_disk "$y/small"; then
    dry "a dump to a disk that is too small" 4 "FAIL disk: about" \
      dbdr_pg_src -db=it_dry --only=data -fmt=native --compress=none -o="$y/small/d.zip" || { small_disk_off "$y/small"; return 1; }
    dry "a compressed dump to a disk that may be too small" 0 "Whether it fits depends on how well the data compresses" \
      dbdr_pg_src -db=it_dry --only=data -fmt=native --compress=zip --fetch-batch-size=1000 -o="$y/small/d.zip" || { small_disk_off "$y/small"; return 1; }
    small_disk_off "$y/small"
  elif [ "${IT_REQUIRE_SMALL_DISK:-0}" = "1" ]; then
    echo "FAIL dry-run: could not mount a small filesystem, and IT_REQUIRE_SMALL_DISK=1" >&2; return 1
  else
    echo "skip dry-run (too little disk: no way to mount a small filesystem here without asking)"
  fi
  rmdir "$y/small" 2>/dev/null || true

  # ---- restore
  dbdr_pg_src -db=it_dry --only=data -fmt=native --schema-output="$y/s.sql" -o="$y/d.zip" 2>/dev/null
  dry "a restore that can run" 0 "dry run passed; nothing was created and no row was loaded" \
    restore_pg_dst -s="$y/s.sql" -d="$y/d.zip"
  dry "a restore: the version pair is checked" 0 "ok   version [it_dry]: source postgres" \
    restore_pg_dst -s="$y/s.sql" -d="$y/d.zip"
  expect_eq "dry-run (a dry run of a restore creates nothing)" "0" \
    "$(pg_q $IT_NAME-pg-dst postgres "SELECT count(*) FROM pg_database WHERE datname = 'it_dry'")"
  echo "ok   dry-run (a dry run of a restore creates no database)"
  dry "a restore by a login that may not create the database" 4 "the login may not create one (it has neither CREATEDB nor superuser)" \
    "${restore_as_reader[@]}" -s="$y/s.sql" -d="$y/d.zip"
  dry "a restore of data with no schema, into nothing" 4 "does not exist and no --schema is given to create it" \
    restore_pg_dst -d="$y/d.zip"

  # A dump from a newer server than the destination: the manifest says
  # which server it came from.
  mkdir -p "$y/newer"; cp "$y/s.sql" "$y/d.zip" "$y/newer/"
  python3 - "$y/d.zip.manifest.json" "$y/newer/d.zip.manifest.json" <<'PY'
import json, sys
m = json.load(open(sys.argv[1])); m["server_version"] = "99.1"
json.dump(m, open(sys.argv[2], "w"))
PY
  dry "a restore into an older server than the dump's" 4 "the dump was taken from postgres 99.1 and the destination is the older" \
    restore_pg_dst -s="$y/newer/s.sql" -d="$y/newer/d.zip"

  restore_pg_dst -s="$y/s.sql" -d="$y/d.zip" 2>/dev/null
  local before; before="$(pg_q $IT_NAME-pg-dst it_dry "SELECT count(*) FROM orders")"
  dry "a restore into tables that hold rows" 4 "FAIL empty [it_dry]: 2 destination table(s) already hold rows: public.orders, public.secret" \
    restore_pg_dst -d="$y/d.zip"
  dry "the same with --append" 0 "note empty [it_dry]: 2 table(s) already hold rows and --append adds to them" \
    restore_pg_dst -d="$y/d.zip" --append
  dry "a restore by a login that may not write the tables" 4 "no INSERT on public.orders" \
    "${restore_as_reader[@]}" -d="$y/d.zip" --append
  expect_eq "dry-run (a dry run of a restore loads no row)" "$before" "$(pg_q $IT_NAME-pg-dst it_dry "SELECT count(*) FROM orders")"
  echo "ok   dry-run (a dry run of a restore loads no row)"

  # Portable, into ClickHouse: the destination is checked for rows too.
  dbdr_pg_src -db=it_dry --only=data -fmt=portable --schema-output="$y/p.dbschema" -o="$y/p.dbdata" 2>/dev/null
  ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_dry SYNC"
  dry "a portable restore into clickhouse" 0 "the portable format does not depend on either version" \
    restore_ch_dst -s="$y/p.dbschema" -d="$y/p.dbdata"
  dry "clickhouse: the server's free disk is read" 0 "and the server's default disk has" \
    restore_ch_dst -s="$y/p.dbschema" -d="$y/p.dbdata"
  expect_eq "dry-run (clickhouse: nothing was created)" "0" "$(ch_q $IT_NAME-ch-dst "SELECT count() FROM system.databases WHERE name = 'it_dry'")"
  restore_ch_dst -s="$y/p.dbschema" -d="$y/p.dbdata" 2>/dev/null
  dry "a portable restore into tables that hold rows" 4 "FAIL empty [it_dry]: 2 destination table(s) already hold rows: orders, secret" \
    restore_ch_dst -d="$y/p.dbdata" -db=it_dry
  ch_q $IT_NAME-ch-dst "DROP USER IF EXISTS it_limited"
  ch_q $IT_NAME-ch-dst "CREATE USER it_limited IDENTIFIED BY '$PASSWORD'"
  ch_q $IT_NAME-ch-dst "GRANT SELECT ON it_dry.* TO it_limited"
  dry "clickhouse: a restore by a login that may not write" 4 "the login lacks CREATE DATABASE, CREATE TABLE, INSERT on \`it_dry\`.*" \
    "$WORK/dbdr" restore -un=it_limited -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -s="$y/p.dbschema" -d="$y/p.dbdata"
  dry "clickhouse: a dump" 0 "dry run passed; no file was written" \
    "$WORK/dbdr" -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -db=it_dry --only=data -fmt=native -o="$y/ch.zip"
  [ ! -e "$y/ch.zip" ] || { echo "FAIL dry-run: a dry run of a clickhouse dump wrote a file" >&2; return 1; }
  ch_q $IT_NAME-ch-dst "DROP USER it_limited"

  # The result as JSON carries the checks.
  local rc=0
  restore_pg_dst -d="$y/d.zip" --dry-run --result-json="$y/r.json" >/dev/null 2>&1 || rc=$?
  expect_eq "dry-run (JSON result)" "4 refused True fail" \
    "$(python3 -c 'import json,sys; r=json.load(open(sys.argv[1])); print(r["exit_code"], r["error"]["class"], r["dry_run"], [c["status"] for c in r["checks"] if c["name"]=="empty"][0])' "$y/r.json")"
  expect_eq "dry-run (exit status with --result-json)" "4" "$rc"
  echo "ok   dry-run (the JSON result lists the checks)"
  pg_q $IT_NAME-pg-src it_dry "DROP OWNED BY it_reader; DROP ROLE it_reader" >/dev/null
  pg_q $IT_NAME-pg-dst it_dry "DROP OWNED BY it_reader; DROP ROLE it_reader" >/dev/null
}

# Issue #30: --max-threads, --max-memory and --max-rate. dbdr runs under a
# login of its own, so the servers' logs show its queries and no others.
now_ms() { python3 -c 'import time; print(int(time.time() * 1000))'; }
# lim_timed <file for the milliseconds> <command>...
lim_timed() {
  local f="$1" a rc=0; shift
  a=$(now_ms); "$@" >"$WORK/lim.out" 2>&1 || rc=$?
  echo $(($(now_ms) - a)) > "$f"
  [ $rc -eq 0 ] || { cat "$WORK/lim.out" >&2; return $rc; }
}
# lim_check <label> <ms> <bytes> <bytes per second> -- were they moved
# under the rate, and not absurdly far under it?
lim_check() {
  local got=$(($3 * 1000 / $2))
  if [ "$got" -gt "$4" ] || [ "$got" -lt $(($4 / 4)) ]; then
    echo "FAIL load-limits ($1): $3 bytes in $2 ms is $got a second, want at most $4 and at least a quarter of it" >&2; return 1
  fi
  echo "ok   load-limits ($1: $got bytes a second, cap $4)"
}
case_load-limits() {
  local c n ms
  ch_fresh it_lim
  for c in $IT_NAME-ch-src $IT_NAME-ch-dst; do
    ch_q "$c" "DROP USER IF EXISTS it_lim"
    ch_q "$c" "CREATE USER it_lim IDENTIFIED BY '$PASSWORD'"
    ch_q "$c" "GRANT CURRENT GRANTS ON *.* TO it_lim"
  done
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_lim.t (id UInt64, pad String) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_lim.t SELECT number, repeat(toString(cityHash64(number)), 2) FROM numbers(600000);
SQL
  local q="SELECT count(), sum(cityHash64(id, pad)) FROM it_lim.t" want
  want="$(ch_q $IT_NAME-ch-src "$q")"
  local rate=5000000 caps=(--max-threads=1 --max-memory=300MiB --max-rate=5MB)
  local src=(-un=it_lim -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable -db=it_lim)
  # lim_log <container> <columns> -- over dbdr's own queries, then forgets them
  lim_log() {
    ch_q "$1" "SYSTEM FLUSH LOGS"
    ch_q "$1" "SELECT $2 FROM system.query_log WHERE user = 'it_lim' AND type != 'QueryStart' FORMAT TSV" | tr '\t' ' '
    ch_q "$1" "TRUNCATE TABLE system.query_log"
  }
  local held="count() > 0, countIf(Settings['max_threads'] != '1'), countIf(Settings['max_memory_usage'] != '314572800'), max(memory_usage) <= 314572800"

  # Without the cap the same dump must be faster than the cap allows, or
  # the checks below would pass on a slow machine with no cap at all.
  lim_timed "$WORK/lim.ms" "$WORK/dbdr" "${src[@]}" --only=data -fmt=native -o="$WORK/lim0.zip"
  n="$(lim_log $IT_NAME-ch-src "sum(read_bytes)")"; ms="$(cat "$WORK/lim.ms")"
  [ $((n * 1000 / ms)) -gt $rate ] || { echo "FAIL load-limits: the uncapped dump is already under $rate bytes a second ($n in $ms ms)" >&2; return 1; }

  local f
  for f in "native -fmt=native --manifest-checksums --schema-output=$WORK/lim.sql -o=$WORK/lim.zip" "sql -fmt=sql -o=$WORK/lim-data.sql"; do
    local kind="${f%% *}" args; read -ra args <<<"${f#* }"
    lim_timed "$WORK/lim.ms" "$WORK/dbdr" "${src[@]}" "${caps[@]}" --only=data "${args[@]}"
    local log; log="$(lim_log $IT_NAME-ch-src "sum(read_bytes), $held")"
    expect_eq "load-limits (clickhouse $kind dump: every query has the limits and stayed in them)" "1 0 0 1" "${log#* }"
    lim_check "clickhouse $kind dump, bytes read" "$(cat "$WORK/lim.ms")" "${log%% *}" $rate
  done

  lim_timed "$WORK/lim.ms" "$WORK/dbdr" restore -un=it_lim -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable "${caps[@]}" -s="$WORK/lim.sql" -d="$WORK/lim.zip"
  expect_eq "load-limits (clickhouse restore: every query has the limits and stayed in them)" "1 0 0 1" "$(lim_log $IT_NAME-ch-dst "$held")"
  n="$(unzip -l "$WORK/lim.zip" | awk '/\.native$/ {s += $1} END {print s}')"
  lim_check "clickhouse restore, bytes loaded" "$(cat "$WORK/lim.ms")" "$n" $rate
  expect_eq "load-limits (clickhouse: the rows)" "$want" "$(ch_q $IT_NAME-ch-dst "$q")"

  expect_fail "load-limits (a memory limit the query cannot meet)" "memory limit exceeded" \
    "$WORK/dbdr" "${src[@]}" --max-memory=1kB --only=data -fmt=native -o="$WORK/lim-no.zip"
  ch_q $IT_NAME-ch-src "ALTER USER it_lim SETTINGS readonly = 1"
  expect_fail "load-limits (a login that may not change settings)" "readonly mode" \
    "$WORK/dbdr" "${src[@]}" --max-threads=1 --only=data -fmt=native -o="$WORK/lim-no.zip"
  for c in $IT_NAME-ch-src $IT_NAME-ch-dst; do ch_q "$c" "DROP USER it_lim"; done

  pg_fresh it_lim
  pg_load $IT_NAME-pg-src it_lim <<'SQL'
CREATE TABLE t (id int PRIMARY KEY, pad text);
INSERT INTO t SELECT g, repeat(md5(g::text), 2) FROM generate_series(1, 300000) g;
ANALYZE;
SQL
  for c in $IT_NAME-pg-src $IT_NAME-pg-dst; do
    pg_q "$c" postgres "DROP ROLE IF EXISTS it_lim" >/dev/null
    pg_q "$c" postgres "CREATE ROLE it_lim LOGIN SUPERUSER PASSWORD '$PASSWORD'" >/dev/null
    pg_q "$c" postgres "ALTER ROLE it_lim SET log_statement = 'all'" >/dev/null
  done
  q="SELECT count(*) || ' ' || sum(hashtext(t::text)::bigint) FROM t"
  want="$(pg_q $IT_NAME-pg-src it_lim "$q")"
  local pg=(-e=postgres -un=it_lim --tls=disable --max-threads=1 --max-rate=5MB)
  lim_timed "$WORK/lim.ms" "$WORK/dbdr" "${pg[@]}" -pn="$PG_SRC" -db=it_lim --only=data -fmt=native --schema-output="$WORK/limp.sql" -o="$WORK/limp.zip"
  n="$(unzip -l "$WORK/limp.zip" | awk '/\.native$/ {s += $1} END {print s}')"
  lim_check "postgres dump, bytes sent" "$(cat "$WORK/lim.ms")" "$n" $rate
  lim_timed "$WORK/lim.ms" "$WORK/dbdr" restore "${pg[@]}" -pn="$PG_DST" -s="$WORK/limp.sql" -d="$WORK/limp.zip"
  lim_check "postgres restore, bytes loaded" "$(cat "$WORK/lim.ms")" "$n" $rate
  expect_eq "load-limits (postgres: the rows)" "$want" "$(pg_q $IT_NAME-pg-dst it_lim "$q")"
  for c in $IT_NAME-pg-src $IT_NAME-pg-dst; do
    # grep -c reads to the end: grep -q would break docker's pipe.
    [ "$(docker logs "$c" 2>&1 | grep -c "least(setting::int, 0)")" -gt 0 ] || { echo "FAIL load-limits: $c was not told to use no parallel workers" >&2; return 1; }
    pg_q "$c" postgres "DROP DATABASE it_lim WITH (FORCE)" >/dev/null
    pg_q "$c" postgres "DROP ROLE it_lim" >/dev/null
  done
  echo "ok   load-limits (postgres: both servers were told to use no parallel workers)"
}

# Issue #32: a pgvector column, with an index on it. The schema file
# creates the extension (issue #23), whether or not the destination
# database has it already, and the native data's checksums match. The
# portable format has no vector type: the column is carried as text,
# which the dump says.
case_pg-vector() {
  if [ "$(pg_q $IT_NAME-pg-src postgres "SELECT count(*) FROM pg_available_extensions WHERE name = 'vector'")" != "1" ]; then
    if [ "${IT_REQUIRE_VECTOR:-0}" = 1 ]; then echo "FAIL pg-vector: $PG_IMAGE has no pgvector" >&2; return 1; fi
    echo "skip pg-vector ($PG_IMAGE has no pgvector)"; return 0
  fi
  pg_fresh it_vec
  pg_load $IT_NAME-pg-src it_vec <<'SQL'
CREATE EXTENSION vector;
CREATE TABLE items (id int PRIMARY KEY, label text NOT NULL, emb vector(3) NOT NULL);
CREATE INDEX items_emb_hnsw ON items USING hnsw (emb vector_l2_ops);
INSERT INTO items SELECT g, 'i' || g, ('[' || g % 10 || ',' || g % 7 || ',' || g % 3 || ']')::vector FROM generate_series(1, 20000) g;
ANALYZE;
SQL
  local q="SELECT 'rows ' || count(*) || ' ' || sum(hashtext(items::text)::bigint) FROM items
UNION ALL SELECT 'type ' || format_type(atttypid, atttypmod) FROM pg_attribute WHERE attrelid = 'items'::regclass AND attname = 'emb'
UNION ALL SELECT 'index ' || indexdef FROM pg_indexes WHERE tablename = 'items'
UNION ALL SELECT 'nearest ' || string_agg(id::text, ',') FROM (SELECT id FROM items ORDER BY emb <-> '[1,2,0]', id LIMIT 5) s
ORDER BY 1"
  local want; want="$(pg_q $IT_NAME-pg-src it_vec "$q")"
  [[ "$want" == *"type vector(3)"* ]] || { echo "FAIL pg-vector: fixture is not as expected" >&2; echo "$want" >&2; return 1; }

  dbdr_pg_src -db=it_vec --only=schema -o="$WORK/vec.sql" 2>"$WORK/vec.err"
  grep -q '^CREATE EXTENSION IF NOT EXISTS "vector"' "$WORK/vec.sql" || { echo "FAIL pg-vector: the dump does not create the extension" >&2; grep -n EXTENSION "$WORK/vec.sql" >&2; return 1; }
  dbdr_pg_src -db=it_vec --only=data -fmt=native -o="$WORK/vec.zip"

  restore_pg_dst -s="$WORK/vec.sql" -d="$WORK/vec.zip"
  compare "pg-vector (native, the schema file creates the extension)" "$want" "$(pg_q $IT_NAME-pg-dst it_vec "$q")"
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_vec WITH (FORCE)" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_vec" >/dev/null
  pg_q $IT_NAME-pg-dst it_vec "CREATE EXTENSION vector" >/dev/null
  restore_pg_dst -s="$WORK/vec.sql" -d="$WORK/vec.zip"
  compare "pg-vector (native, the extension is already there)" "$want" "$(pg_q $IT_NAME-pg-dst it_vec "$q")"

  # Portable: no vector type. The column arrives as text, and the dump says so.
  local pq="SELECT count(*) || ' ' || sum(hashtext(emb::text)::bigint) FROM items"
  local pwant; pwant="$(pg_q $IT_NAME-pg-src it_vec "$pq")"
  dbdr_pg_src -db=it_vec --only=schema -fmt=portable -o="$WORK/vec.dbschema" 2>"$WORK/vecp.err"
  grep -q 'column "emb" has type "vector(3)" with no recognized neutral equivalent, mapped to string' "$WORK/vecp.err" \
    || { echo "FAIL pg-vector: the portable dump did not say the column is carried as text" >&2; cat "$WORK/vecp.err" >&2; return 1; }
  dbdr_pg_src -db=it_vec --only=data -fmt=portable -o="$WORK/vec.dbdata"
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_vec WITH (FORCE)" >/dev/null
  restore_pg_dst -s="$WORK/vec.dbschema" -d="$WORK/vec.dbdata"
  expect_eq "pg-vector (portable: same values, as text)" "$pwant text" \
    "$(pg_q $IT_NAME-pg-dst it_vec "$pq") $(pg_q $IT_NAME-pg-dst it_vec "SELECT format_type(atttypid, atttypmod) FROM pg_attribute WHERE attrelid = 'items'::regclass AND attname = 'emb'")"
  echo "ok   pg-vector (portable: the column is carried as text, and the dump says so)"
}

# rc_is <label> <want status> <text the output must contain> <command...>
rc_is() {
  local label="$1" want="$2" needle="$3"; shift 3
  local out rc=0
  out="$("$@" 2>&1)" || rc=$?
  if [ "$rc" != "$want" ]; then
    echo "FAIL $label: exit status $rc, want $want:" >&2; echo "$out" | tail -6 >&2; return 1
  fi
  if [[ "$out" != *"$needle"* ]]; then
    echo "FAIL $label: output does not mention [$needle]:" >&2; echo "$out" | tail -6 >&2; return 1
  fi
  echo "ok   $label (exit $rc: $needle)"
}

# pg_roles_fresh <role>... -- the roles, new, on both servers. A role
# belongs to a server, not to a database, so no dump carries it.
pg_roles_fresh() {
  local c r
  for c in $IT_NAME-pg-src $IT_NAME-pg-dst; do
    for r in "$@"; do
      pg_q "$c" postgres "DROP ROLE IF EXISTS $r" >/dev/null
      pg_q "$c" postgres "CREATE ROLE $r LOGIN PASSWORD '$PASSWORD'" >/dev/null
    done
  done
}

# pg_done <database> <role>... -- drops both on both servers.
pg_done() {
  local db="$1" c r; shift
  for c in $IT_NAME-pg-src $IT_NAME-pg-dst; do
    pg_q "$c" postgres "DROP DATABASE IF EXISTS $db WITH (FORCE)" >/dev/null
    for r in "$@"; do pg_q "$c" postgres "DROP ROLE IF EXISTS $r" >/dev/null; done
  done
}

# pg_listing <container> <database> -- see scripts/pg-catalog-listing.sql.
pg_listing() {
  docker exec -i "$1" psql -X -q -v ON_ERROR_STOP=1 -U postgres -d "$2" -At < "$ROOT/scripts/pg-catalog-listing.sql"
}

# Issue #23: extensions, types, functions, standalone sequences,
# triggers, row-level policies, owners and grants are dumped, in an order
# the file applies in, and a restore gives a database whose catalog does
# not differ from the source's.
case_pg-objects() {
  pg_done it_obj it_obj_owner it_obj_reader it_obj_writer
  pg_fresh it_obj
  pg_roles_fresh it_obj_owner it_obj_reader it_obj_writer
  pg_load $IT_NAME-pg-src it_obj <<'SQL'
CREATE EXTENSION citext;
CREATE SCHEMA app;
CREATE TYPE app.mood AS ENUM ('sad', 'ok', 'it''s; fine');
CREATE DOMAIN posint AS int DEFAULT 1 CHECK (VALUE > 0);
CREATE TYPE pair AS (a int, b app.mood);
CREATE TYPE floatrange AS RANGE (SUBTYPE = float8, SUBTYPE_DIFF = float8mi);
CREATE SEQUENCE ticket_seq START 100 INCREMENT 5 CACHE 10;
CREATE SEQUENCE unused_seq MINVALUE 7 CYCLE;
CREATE FUNCTION slug(t text) RETURNS text LANGUAGE sql IMMUTABLE AS $f$ SELECT lower(replace(t, ' ', '-')); $f$;
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  -- a semicolon in a comment; and in a string below
  NEW.note := coalesce(NEW.note, '') || ';touched';
  RETURN NEW;
END;
$$;
CREATE FUNCTION slug_ok(t text) RETURNS boolean LANGUAGE sql IMMUTABLE AS 'SELECT slug(t) <> ''''';
CREATE DOMAIN sluggable AS text CHECK (slug_ok(VALUE));
CREATE TABLE app.accounts (
  id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  email citext NOT NULL UNIQUE,
  feeling app.mood DEFAULT 'ok',
  qty posint,
  p pair,
  span floatrange,
  ticket int DEFAULT nextval('ticket_seq'),
  note sluggable,
  owner_name text DEFAULT current_user,
  slugged text GENERATED ALWAYS AS (slug(note)) STORED
);
CREATE FUNCTION app.label(app.accounts) RETURNS text LANGUAGE sql STABLE AS 'SELECT $1.email::text || '' ('' || $1.qty || '')''';
CREATE FUNCTION clamp(a int) RETURNS int LANGUAGE sql IMMUTABLE BEGIN ATOMIC SELECT CASE WHEN a > 0 THEN a ELSE 0 END; END;
CREATE PROCEDURE app.bump(n int) LANGUAGE plpgsql AS $$ BEGIN PERFORM n; END $$;
CREATE AGGREGATE total(int) (SFUNC = int4pl, STYPE = int, INITCOND = '0');
CREATE VIEW app.fine AS SELECT id, email, app.label(a) AS label FROM app.accounts a WHERE feeling = 'it''s; fine';
CREATE VIEW app.mine WITH (security_invoker = true, security_barrier = true) AS SELECT id FROM app.accounts;
ALTER TABLE app.accounts SET (fillfactor = 80);
CREATE TRIGGER accounts_touch BEFORE INSERT ON app.accounts FOR EACH ROW EXECUTE FUNCTION touch();
CREATE TRIGGER accounts_off AFTER DELETE ON app.accounts FOR EACH ROW EXECUTE FUNCTION touch();
ALTER TABLE app.accounts DISABLE TRIGGER accounts_off;
CREATE INDEX accounts_feeling ON app.accounts (feeling);
ALTER TABLE app.accounts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_rows ON app.accounts FOR SELECT TO it_obj_reader USING (owner_name = current_user);
CREATE POLICY writers ON app.accounts AS RESTRICTIVE FOR INSERT TO it_obj_writer WITH CHECK (qty > 0);
INSERT INTO app.accounts (email, feeling, qty, p, span, note)
  SELECT 'U' || g || '@x.io', 'it''s; fine', g, ROW(g, 'sad')::pair, floatrange(g, g + 1), 'Note ' || g FROM generate_series(1, 500) g;
ALTER SCHEMA app OWNER TO it_obj_owner;
ALTER TABLE app.accounts OWNER TO it_obj_owner;
ALTER FUNCTION slug(text) OWNER TO it_obj_owner;
ALTER TYPE app.mood OWNER TO it_obj_owner;
ALTER SEQUENCE ticket_seq OWNER TO it_obj_owner;
GRANT USAGE ON SCHEMA app TO it_obj_reader, it_obj_writer;
GRANT SELECT ON app.accounts TO it_obj_reader;
GRANT INSERT, UPDATE (note) ON app.accounts TO it_obj_writer;
GRANT SELECT ON app.accounts TO it_obj_writer WITH GRANT OPTION;
GRANT USAGE ON SEQUENCE ticket_seq TO it_obj_writer;
REVOKE EXECUTE ON FUNCTION slug(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION slug(text) TO it_obj_reader;
REVOKE USAGE ON TYPE app.mood FROM PUBLIC;
GRANT USAGE ON TYPE app.mood TO it_obj_reader;
SQL
  local rows="SELECT count(*) || ' ' || sum(hashtext(a::text)::bigint) FROM app.accounts a"
  local want wantrows kind
  want="$(pg_listing $IT_NAME-pg-src it_obj)"; wantrows="$(pg_q $IT_NAME-pg-src it_obj "$rows")"
  for kind in "extension citext" "type app.mood" "type public.floatrange" "routine public.touch()" "routine public.total(integer)" \
      "sequence public.ticket_seq" "last=never called" "trigger CREATE TRIGGER accounts_touch" "policy app.accounts.own_rows" \
      "it_obj_writer:SELECT*" "it_obj_writer:UPDATE" "security_invoker=true" "fillfactor=80" "generated=s" "owner=it_obj_owner"; do
    grep -qF -- "$kind" <<<"$want" || { echo "FAIL pg-objects: the fixture's listing lacks [$kind]" >&2; echo "$want" >&2; return 1; }
  done

  # --strict-schema: nothing this database has is left out.
  dbdr_pg_src -db=it_obj --only=schema --strict-schema -o="$WORK/obj.sql"
  dbdr_pg_src -db=it_obj --only=data -fmt=native -o="$WORK/obj.zip"
  restore_pg_dst -s="$WORK/obj.sql" -d="$WORK/obj.zip"
  compare "pg-objects (catalog of the restore against the source)" "$want" "$(pg_listing $IT_NAME-pg-dst it_obj)"
  # The rows went through the source's trigger once; restored, they are
  # the same rows, so the trigger did not fire again for them.
  compare "pg-objects (the rows are the source's: no trigger fired on the load)" "$wantrows" "$(pg_q $IT_NAME-pg-dst it_obj "$rows")"
  pg_q $IT_NAME-pg-dst it_obj "INSERT INTO app.accounts (email, qty, note) VALUES ('new@x.io', 1, 'New One')" >/dev/null
  compare "pg-objects (the restored trigger and generated column work for a new row; citext compares)" "501 New One;touched new-one;touched" \
    "$(pg_q $IT_NAME-pg-dst it_obj "SELECT id || ' ' || note || ' ' || slugged FROM app.accounts WHERE email = 'NEW@X.IO'")"

  # A role the destination lacks is found before anything is changed.
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_obj WITH (FORCE)" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "DROP ROLE it_obj_owner" >/dev/null
  rc_is "pg-objects (a role the destination lacks)" 4 "the server has no role it_obj_owner" \
    restore_pg_dst -s="$WORK/obj.sql" -d="$WORK/obj.zip"
  expect_eq "pg-objects (the refused restore created no database)" "0" "$(pg_q $IT_NAME-pg-dst postgres "SELECT count(*) FROM pg_database WHERE datname = 'it_obj'")"
  rc_is "pg-objects (dry run: the same role)" 4 "the server has no role it_obj_owner" restore_pg_dst -s="$WORK/obj.sql" -d="$WORK/obj.zip" --dry-run
  rc_is "pg-objects (--no-owner alone: the grants still name it)" 4 "it_obj_owner" restore_pg_dst -s="$WORK/obj.sql" -d="$WORK/obj.zip" --no-owner
  restore_pg_dst -s="$WORK/obj.sql" -d="$WORK/obj.zip" --no-owner --no-privileges
  compare "pg-objects (--no-owner --no-privileges: the restoring login owns the table, no grant)" "postgres default $wantrows" \
    "$(pg_q $IT_NAME-pg-dst it_obj "SELECT relowner::regrole || ' ' || coalesce(relacl::text, 'default') FROM pg_class WHERE oid = 'app.accounts'::regclass") $(pg_q $IT_NAME-pg-dst it_obj "$rows")"

  # In two steps: what rows need and the rows, then the rest.
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_obj WITH (FORCE)" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "CREATE ROLE it_obj_owner" >/dev/null
  restore_pg_dst -s="$WORK/obj.sql" -d="$WORK/obj.zip" --section=pre-data
  compare "pg-objects (--section=pre-data: rows, and no trigger, policy or index yet)" "500 0 0 0" \
    "$(pg_q $IT_NAME-pg-dst it_obj "SELECT (SELECT count(*) FROM app.accounts) || ' ' || (SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal) || ' ' || (SELECT count(*) FROM pg_policies) || ' ' || (SELECT count(*) FROM pg_indexes WHERE indexname = 'accounts_feeling')")"
  restore_pg_dst -s="$WORK/obj.sql" --section=post-data
  compare "pg-objects (then --section=post-data)" "$want" "$(pg_listing $IT_NAME-pg-dst it_obj)"
  rc_is "pg-objects (--section=post-data with --data)" 2 "once the rows are loaded" restore_pg_dst -s="$WORK/obj.sql" -d="$WORK/obj.zip" --section=post-data

  # With drop statements the file can be applied over itself.
  dbdr_pg_src -db=it_obj --only=schema --add-drop-statement -o="$WORK/objdrop.sql"
  restore_pg_dst -s="$WORK/objdrop.sql"
  restore_pg_dst -s="$WORK/objdrop.sql" -d="$WORK/obj.zip"
  compare "pg-objects (schema with drops, applied over the restore and again with the rows)" "$want" "$(pg_listing $IT_NAME-pg-dst it_obj)"
  compare "pg-objects (rows after the second apply)" "$wantrows" "$(pg_q $IT_NAME-pg-dst it_obj "$rows")"
  pg_done it_obj it_obj_owner it_obj_reader it_obj_writer
}

# Issue #24: rows are loaded before the foreign keys exist, so tables
# that reference each other restore; triggers do not fire for loaded
# rows; and a load names its columns, so it does not depend on the order
# of the destination's.
case_pg-load-order() {
  # ---- two tables that reference each other, with rows
  pg_fresh it_cyc
  pg_load $IT_NAME-pg-src it_cyc <<'SQL'
CREATE TABLE a (id int PRIMARY KEY, b_id int);
CREATE TABLE b (id int PRIMARY KEY, a_id int NOT NULL REFERENCES a(id));
INSERT INTO a SELECT g, NULL FROM generate_series(1, 3000) g;
INSERT INTO b SELECT g, 3001 - g FROM generate_series(1, 3000) g;
UPDATE a SET b_id = id;
ALTER TABLE a ALTER COLUMN b_id SET NOT NULL;
ALTER TABLE a ADD CONSTRAINT a_b_fk FOREIGN KEY (b_id) REFERENCES b(id);
SQL
  local q="SELECT (SELECT count(*) || ' ' || sum(b_id) FROM a) || ' ' || (SELECT count(*) || ' ' || sum(a_id) FROM b) || ' ' || (SELECT count(*) FROM pg_constraint WHERE contype = 'f' AND convalidated)"
  local want; want="$(pg_q $IT_NAME-pg-src it_cyc "$q")"
  dbdr_pg_src -db=it_cyc --only=schema -o="$WORK/cyc.sql"
  dbdr_pg_src -db=it_cyc --only=data -fmt=native -o="$WORK/cyc.zip"
  restore_pg_dst -s="$WORK/cyc.sql" -d="$WORK/cyc.zip"
  compare "pg-load-order (two tables that reference each other, neither deferrable)" "$want" "$(pg_q $IT_NAME-pg-dst it_cyc "$q")"
  expect_fail "pg-load-order (the foreign keys are enforced afterwards)" "violates foreign key" \
    pg_q $IT_NAME-pg-dst it_cyc "INSERT INTO b VALUES (99999, 99999)"
  # A load that fails leaves the rest of the schema unapplied, and says
  # how to apply it.
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_cyc WITH (FORCE)" >/dev/null
  python3 - "$WORK/cyc.zip" "$WORK/cyc-bad.zip" <<'PY'
import sys, zipfile
src, dst = zipfile.ZipFile(sys.argv[1]), zipfile.ZipFile(sys.argv[2], "w", zipfile.ZIP_DEFLATED)
dst.comment = src.comment
for i in src.infolist():
    data = src.read(i.filename)
    dst.writestr(i, data[:len(data) // 2] if i.filename.endswith("b.native") else data)
dst.close()
PY
  rc_is "pg-load-order (a failed load says what was not applied)" 1 "--section=post-data" restore_pg_dst -s="$WORK/cyc.sql" -d="$WORK/cyc-bad.zip"
  pg_done it_cyc

  # ---- triggers at the destination
  pg_done it_trg it_trg_loader
  pg_fresh it_trg
  pg_roles_fresh it_trg_loader
  pg_load $IT_NAME-pg-src it_trg <<'SQL'
CREATE TABLE audit (n bigserial PRIMARY KEY, what text);
CREATE TABLE orders (id int PRIMARY KEY, note text);
CREATE TABLE ev (id int, at date, PRIMARY KEY (id, at)) PARTITION BY RANGE (at);
CREATE TABLE ev_2025 PARTITION OF ev FOR VALUES FROM ('2025-01-01') TO ('2026-01-01');
CREATE TABLE ev_2026 PARTITION OF ev FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
CREATE TABLE ev_2027 PARTITION OF ev FOR VALUES FROM ('2027-01-01') TO ('2028-01-01');
CREATE FUNCTION log_it() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO audit (what) VALUES (TG_NAME);
  RETURN NULL;
END $$;
CREATE TRIGGER orders_audit AFTER INSERT ON orders FOR EACH ROW EXECUTE FUNCTION log_it();
CREATE TRIGGER orders_always AFTER INSERT ON orders FOR EACH ROW EXECUTE FUNCTION log_it();
ALTER TABLE orders ENABLE ALWAYS TRIGGER orders_always;
CREATE TRIGGER orders_replica AFTER INSERT ON orders FOR EACH ROW EXECUTE FUNCTION log_it();
ALTER TABLE orders ENABLE REPLICA TRIGGER orders_replica;
CREATE TRIGGER orders_off AFTER INSERT ON orders FOR EACH ROW EXECUTE FUNCTION log_it();
ALTER TABLE orders DISABLE TRIGGER orders_off;
CREATE TRIGGER orders_stmt AFTER INSERT ON orders FOR EACH STATEMENT EXECUTE FUNCTION log_it();
CREATE TRIGGER ev_audit AFTER INSERT ON ev FOR EACH ROW EXECUTE FUNCTION log_it();
ALTER TABLE ev_2027 DISABLE TRIGGER ev_audit;
INSERT INTO orders SELECT g, 'n' || g FROM generate_series(1, 1000) g;
INSERT INTO ev SELECT g, DATE '2025-06-01' + (g % 2) * 365 FROM generate_series(1, 400) g;
SQL
  local tq="SELECT (SELECT count(*) FROM audit) || ' ' || (SELECT count(*) FROM orders) || ' ' || (SELECT count(*) FROM ev)"
  local sq="SELECT string_agg(tgrelid::regclass || '.' || tgname || '=' || tgenabled::text, ' ' ORDER BY tgrelid::regclass::text, tgname) FROM pg_trigger WHERE NOT tgisinternal"
  local rows="2401 1000 400" # two triggers per order, one per event, one per statement
  local states; states="$(pg_q $IT_NAME-pg-src it_trg "$sq")"
  expect_eq "pg-load-order (fixture)" "$rows" "$(pg_q $IT_NAME-pg-src it_trg "$tq")"
  [[ "$states" == *"ev_2027.ev_audit=D"* ]] || { echo "FAIL pg-load-order: fixture states: $states" >&2; return 1; }
  dbdr_pg_src -db=it_trg --only=schema -o="$WORK/trg.sql"
  dbdr_pg_src -db=it_trg --only=data -fmt=native -o="$WORK/trg.zip"
  dbdr_pg_src -db=it_trg --only=data -fmt=portable -o="$WORK/trg.dbdata"

  # Schema and rows in one run: the triggers are created after the rows.
  restore_pg_dst -s="$WORK/trg.sql" -d="$WORK/trg.zip"
  compare "pg-load-order (schema and rows in one run: no trigger wrote an audit row)" "$rows" "$(pg_q $IT_NAME-pg-dst it_trg "$tq")"
  compare "pg-load-order (every trigger is back in the state it had)" "$states" "$(pg_q $IT_NAME-pg-dst it_trg "$sq")"

  # Rows alone, into a schema whose triggers are already there.
  local empty="TRUNCATE audit, orders, ev"
  pg_q $IT_NAME-pg-dst it_trg "$empty" >/dev/null
  restore_pg_dst -d="$WORK/trg.zip" 2>"$WORK/trg.err"
  grep -q "trigger(s) switched off for the load" "$WORK/trg.err" || { echo "FAIL pg-load-order: the load did not say it switched triggers off" >&2; cat "$WORK/trg.err" >&2; return 1; }
  compare "pg-load-order (native rows into existing triggers: none fired)" "$rows" "$(pg_q $IT_NAME-pg-dst it_trg "$tq")"
  compare "pg-load-order (their states are as before the load)" "$states" "$(pg_q $IT_NAME-pg-dst it_trg "$sq")"
  pg_q $IT_NAME-pg-dst it_trg "$empty" >/dev/null
  restore_pg_dst -d="$WORK/trg.dbdata" -db=it_trg
  compare "pg-load-order (portable rows, through the partitioned table: none fired)" "$rows" "$(pg_q $IT_NAME-pg-dst it_trg "$tq")"
  compare "pg-load-order (their states are as before that load)" "$states" "$(pg_q $IT_NAME-pg-dst it_trg "$sq")"

  # --fire-triggers: every loaded row fires them, as before.
  pg_q $IT_NAME-pg-dst it_trg "$empty" >/dev/null
  restore_pg_dst -d="$WORK/trg.zip" --fire-triggers
  compare "pg-load-order (--fire-triggers: 2401 audit rows loaded and 2401 more written)" "4802 1000 400" "$(pg_q $IT_NAME-pg-dst it_trg "$tq")"

  # A login that does not own the table cannot switch its triggers off.
  pg_q $IT_NAME-pg-dst it_trg "$empty" >/dev/null
  pg_q $IT_NAME-pg-dst it_trg "GRANT SELECT, INSERT ON audit, orders TO it_trg_loader" >/dev/null
  pg_q $IT_NAME-pg-dst it_trg "GRANT USAGE ON SEQUENCE audit_n_seq TO it_trg_loader" >/dev/null
  local as_loader=("$WORK/dbdr" restore -e=postgres -un=it_trg_loader -pn="$PG_DST" --tls=disable -d="$WORK/trg.zip" --include-table=orders)
  rc_is "pg-load-order (a login that does not own the table)" 4 "may not switch them off" "${as_loader[@]}"
  compare "pg-load-order (the refused load loaded nothing)" "0 0 0" "$(pg_q $IT_NAME-pg-dst it_trg "$tq")"
  rc_is "pg-load-order (dry run: the same login)" 4 "cannot switch them off" "${as_loader[@]}" --dry-run
  "${as_loader[@]}" --fire-triggers
  compare "pg-load-order (the same login with --fire-triggers)" "2001 1000 0" "$(pg_q $IT_NAME-pg-dst it_trg "$tq")"
  pg_done it_trg it_trg_loader

  # ---- the destination's columns in another order
  pg_fresh it_col
  pg_load $IT_NAME-pg-src it_col <<'SQL'
CREATE TABLE t (id int PRIMARY KEY, a text, b int, c int GENERATED ALWAYS AS (b * 2) STORED, d text);
INSERT INTO t (id, a, b, d) SELECT g, 'a' || g, g * 10, 'd' || g FROM generate_series(1, 2000) g;
SQL
  local cq="SELECT count(*) || ' ' || sum(id) || ' ' || sum(b) || ' ' || sum(c) || ' ' || count(*) FILTER (WHERE a = 'a' || id AND d = 'd' || id) FROM t"
  local cwant; cwant="$(pg_q $IT_NAME-pg-src it_col "$cq")"
  dbdr_pg_src -db=it_col --only=data -fmt=native -o="$WORK/col.zip"
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_col" >/dev/null
  pg_q $IT_NAME-pg-dst it_col "CREATE TABLE t (d text, extra text DEFAULT 'dflt', b int, c int GENERATED ALWAYS AS (b * 2) STORED, a text, id int PRIMARY KEY)" >/dev/null
  restore_pg_dst -d="$WORK/col.zip" 2>"$WORK/col.err"
  grep -q "the dump has no value for extra" "$WORK/col.err" || { echo "FAIL pg-load-order: the load did not say a column got its default" >&2; cat "$WORK/col.err" >&2; return 1; }
  compare "pg-load-order (destination columns in another order, and one more, which got its default)" "$cwant 2000" \
    "$(pg_q $IT_NAME-pg-dst it_col "$cq") $(pg_q $IT_NAME-pg-dst it_col "SELECT count(*) FROM t WHERE extra = 'dflt'")"

  pg_q $IT_NAME-pg-dst it_col "DROP TABLE t" >/dev/null
  pg_q $IT_NAME-pg-dst it_col "CREATE TABLE t (id int PRIMARY KEY, b int, c int, d text)" >/dev/null
  rc_is "pg-load-order (a destination that lacks a column)" 4 "the destination table has no column a" restore_pg_dst -d="$WORK/col.zip"
  expect_eq "pg-load-order (the refused load loaded nothing)" "0" "$(pg_q $IT_NAME-pg-dst it_col "SELECT count(*) FROM t")"

  # An archive from a dbdr that recorded no column list loads by position.
  python3 - "$WORK/col.zip" "$WORK/col-old.zip" <<'PY'
import sys, zipfile
src, dst = zipfile.ZipFile(sys.argv[1]), zipfile.ZipFile(sys.argv[2], "w", zipfile.ZIP_DEFLATED)
dst.comment = src.comment
assert "it_col/columns.json" in src.namelist(), "the archive has no column list"
for i in src.infolist():
    if not i.filename.endswith("columns.json"):
        dst.writestr(i, src.read(i.filename))
dst.close()
PY
  pg_q $IT_NAME-pg-dst it_col "DROP TABLE t" >/dev/null
  pg_q $IT_NAME-pg-dst it_col "CREATE TABLE t (id int PRIMARY KEY, a text, b int, c int GENERATED ALWAYS AS (b * 2) STORED, d text)" >/dev/null
  restore_pg_dst -d="$WORK/col-old.zip"
  compare "pg-load-order (an archive with no column list still loads, by position)" "$cwant" "$(pg_q $IT_NAME-pg-dst it_col "$cq")"
  pg_done it_col
}

# Bug 0019: a dump by a role that row-level security applies to is
# refused, by table name and before anything is written, instead of
# holding only the rows the policy lets the role see.
case_pg-row-security() {
  pg_done it_rls it_rls_dumper it_rls_owner
  pg_fresh it_rls
  pg_roles_fresh it_rls_dumper it_rls_owner
  pg_load $IT_NAME-pg-src it_rls <<'SQL'
CREATE TABLE accounts (id int PRIMARY KEY, tenant text NOT NULL, v int);
CREATE TABLE plain (id int PRIMARY KEY, v text);
INSERT INTO accounts SELECT g, CASE WHEN g % 4 = 0 THEN 'it_rls_dumper' ELSE 'other' END, g FROM generate_series(1, 1000) g;
INSERT INTO plain SELECT g, 'p' || g FROM generate_series(1, 300) g;
ALTER TABLE accounts ENABLE ROW LEVEL SECURITY;
CREATE POLICY own ON accounts USING (tenant = current_user);
ALTER TABLE accounts OWNER TO it_rls_owner;
ALTER TABLE plain OWNER TO it_rls_owner;
GRANT SELECT ON accounts, plain TO it_rls_dumper;
SQL
  expect_eq "pg-row-security (fixture: the role sees 250 of 1000 rows)" "250" \
    "$(docker exec -e PGPASSWORD="$PASSWORD" $IT_NAME-pg-src psql -X -h 127.0.0.1 -U it_rls_dumper -d it_rls -Atc 'SELECT count(*) FROM accounts')"
  local r="$WORK/rls"; rm -rf "$r"; mkdir -p "$r"
  local as_dumper=("$WORK/dbdr" -e=postgres -un=it_rls_dumper -pn="$PG_SRC" --tls=disable -db=it_rls)
  local as_owner=("$WORK/dbdr" -e=postgres -un=it_rls_owner -pn="$PG_SRC" --tls=disable -db=it_rls)
  local tables='import json,sys; print(" ".join(sorted("%s=%d" % (t["name"].split(".")[-1], t["rows"]) for t in json.load(open(sys.argv[1]))["databases"][0]["tables"])))'

  rc_is "pg-row-security (native dump by a role under a policy)" 4 "public.accounts" "${as_dumper[@]}" --only=data -fmt=native -o="$r/d.zip"
  rc_is "pg-row-security (portable dump by the same role; it says what to do)" 4 "BYPASSRLS" "${as_dumper[@]}" --only=data -fmt=portable -o="$r/d.dbdata"
  expect_eq "pg-row-security (a refused dump leaves no file and no manifest)" "" "$(ls "$r")"
  rc_is "pg-row-security (dry run)" 4 "row-level security would filter" "${as_dumper[@]}" --only=data -fmt=native -o="$r/d.zip" --dry-run

  "${as_dumper[@]}" --only=data -fmt=native --exclude-table=accounts -o="$r/rest.zip"
  compare "pg-row-security (with the table left out, the rest is dumped)" "plain=300" "$(python3 -c "$tables" "$r/rest.zip.manifest.json")"
  # A schema dump reads no row, so it is not refused.
  "${as_dumper[@]}" --only=schema -o="$r/s.sql"
  grep -q 'CREATE POLICY "own"' "$r/s.sql" || { echo "FAIL pg-row-security: the schema dump lacks the policy" >&2; return 1; }
  "${as_owner[@]}" --only=data -fmt=native -o="$r/o.zip"
  compare "pg-row-security (the owner's dump holds every row)" "accounts=1000 plain=300" "$(python3 -c "$tables" "$r/o.zip.manifest.json")"

  pg_q $IT_NAME-pg-src it_rls "ALTER TABLE accounts FORCE ROW LEVEL SECURITY" >/dev/null
  rc_is "pg-row-security (FORCE ROW LEVEL SECURITY: the owner is refused too)" 4 "public.accounts" "${as_owner[@]}" --only=data -fmt=native -o="$r/f.zip"
  pg_q $IT_NAME-pg-src it_rls "ALTER TABLE accounts NO FORCE ROW LEVEL SECURITY" >/dev/null

  # verify by the role under the policy: an error, not a count of the
  # rows it may see. By the owner: it matches.
  rc_is "pg-row-security (verify by the role under the policy)" 7 "row-level security" \
    verify_ -e=postgres -un=it_rls_dumper -pn="$PG_SRC" --tls=disable "$r/o.zip.manifest.json"
  verify_ -e=postgres -un=it_rls_owner -pn="$PG_SRC" --tls=disable "$r/o.zip.manifest.json"
  pg_done it_rls it_rls_dumper it_rls_owner
}

# Issue #28: files encrypted to a public key as they are written.
#
# enc_keys <dir> -- backup (EC P-256) and escrow (RSA), and a stranger's
# key; the .pub files are all that a dump is given.
enc_keys() {
  rm -rf "$1"; mkdir -p "$1/pub"
  (
    umask 077
    openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$1/backup.key"
    openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:3072 -out "$1/escrow.key"
    openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$1/stranger.key"
  ) 2>/dev/null
  local k
  for k in backup escrow; do openssl pkey -in "$1/$k.key" -pubout -out "$1/pub/$k.pub"; done
}

# enc_freeze <dir> <command...> -- starts a dump into <dir>, a new
# directory, and stops the process (SIGSTOP) once 4 MB are on disk.
# FROZEN is then its process id. The command must be the program itself,
# not a function, or the signal goes to a shell around it.
enc_freeze() {
  local dir="$1" kb; shift
  rm -rf "$dir"; mkdir -p "$dir"
  "$@" >"$dir.log" 2>&1 &
  FROZEN=$!
  while kill -0 "$FROZEN" 2>/dev/null; do
    kb="$(du -sk "$dir" | cut -f1)"
    if [ "$kb" -ge 4096 ]; then kill -STOP "$FROZEN"; return 0; fi
  done
  echo "FAIL: the dump ended before 4 MB were on disk:" >&2; tail -5 "$dir.log" >&2; return 1
}
enc_kill() { kill -KILL "$FROZEN"; wait "$FROZEN" 2>/dev/null || true; }

# enc_plain <dir> -- the files under it, hidden ones too, that hold a
# value of the marker column in the clear.
enc_plain() { (cd "$1" && grep -rlaF 'PLAIN-MARKER' . || true) | sort | tr '\n' ' '; }

# enc_no_plain <label> <dir> <dump command...> -- while the dump runs,
# and after it is killed, no file holds a plain value. "-o" is added.
# The same dump without --encrypt-to must be caught by the same look, or
# the look proves nothing; ENC_ARGS holds what makes it encrypted.
enc_no_plain() {
  local label="$1" dir="$2" out="$3"; shift 3
  enc_freeze "$dir" "$@" -o="$dir/$out"
  local seen; seen="$(enc_plain "$dir")"; enc_kill
  [ -n "$seen" ] || { echo "FAIL $label: the check does not see plain rows in a plain dump" >&2; return 1; }
  enc_freeze "$dir" "$@" -o="$dir/$out" "${ENC_ARGS[@]}"
  seen="$(enc_plain "$dir")"
  local files; files="$(ls -A "$dir" | tr '\n' ' ')"
  enc_kill
  expect_eq "$label (plain rows on disk while it runs)" "" "$seen"
  expect_eq "$label (plain rows on disk after kill -9)" "" "$(enc_plain "$dir")"
  echo "ok   $label (no plain row in: $files-- running, or killed)"
}

# enc_refused <label> <schema> <data> <key dir> <restore command...> --
# every way a restore must stop with nothing done. The caller checks the
# destination afterwards.
enc_refused() {
  local label="$1" s="$2" d="$3" k="$4"; shift 4
  local bad="$WORK/enc-bad"; rm -rf "$bad"; mkdir -p "$bad"
  # The good schema comes with rows that were altered: it must not be
  # applied either.
  python3 - "$d" "$bad" "$(basename "$d")" <<'PY'
import sys
b = open(sys.argv[1], "rb").read()
start = 12 + int.from_bytes(b[8:12], "big")
size = 65536 + 28
assert len(b) > start + 3 * size
def w(name, data): open("%s/%s-%s" % (sys.argv[2], name, sys.argv[3]), "wb").write(data)
flip = bytearray(b); flip[-100] ^= 1
w("flipped", flip)
w("cut", b[:-500])
w("cutchunk", b[:start + 2 * size])
w("swapped", b[:start] + b[start+size:start+2*size] + b[start:start+size] + b[start+2*size:])
PY
  rc_is "$label (no key)" 2 "--decrypt-key" "$@" -s="$s" -d="$d"
  rc_is "$label (wrong key)" 6 "wrong key" "$@" -s="$s" -d="$d" --decrypt-key="$k/stranger.key"
  rc_is "$label (a flipped byte)" 6 "not authentic" "$@" -s="$s" -d="$bad/flipped-$(basename "$d")" --decrypt-key="$k/backup.key"
  rc_is "$label (cut short)" 6 "cut short" "$@" -s="$s" -d="$bad/cut-$(basename "$d")" --decrypt-key="$k/backup.key"
  rc_is "$label (cut between two chunks)" 6 "cut short" "$@" -s="$s" -d="$bad/cutchunk-$(basename "$d")" --decrypt-key="$k/backup.key"
  rc_is "$label (two chunks swapped)" 6 "not authentic" "$@" -s="$s" -d="$bad/swapped-$(basename "$d")" --decrypt-key="$k/backup.key"
}

case_ch-encrypt() {
  local k="$WORK/enc-ch-keys" e="$WORK/enc-ch"
  enc_keys "$k"; rm -rf "$e"; mkdir -p "$e"
  ENC_ARGS=(--encrypt-to="$k/pub/backup.pub" --encrypt-to="$k/pub/escrow.pub")
  local src=("$WORK/dbdr" -un=default -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable)
  local dst=("$WORK/dbdr" restore -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable)

  # SQL: restore does not load rows as SQL text; decrypt hands them on.
  "${src[@]}" -db=shop --split-insert-size=10000 --compress=gzip -o="$e/shop.sql" "${ENC_ARGS[@]}"
  "$WORK/dbdr" decrypt --decrypt-key="$k/backup.key" "$e/shop.sql.gz.enc" | gunzip | ch_multi $IT_NAME-ch-dst
  compare "ch-encrypt (sql)" "$(ch_totals_full $IT_NAME-ch-src)" "$(ch_totals_full $IT_NAME-ch-dst)"
  reset_destinations

  "${src[@]}" -db=shop --only=data -fmt=native --fetch-batch-size=50000 --manifest-checksums \
    --schema-output="$e/schema.sql" -o="$e/data.zip" "${ENC_ARGS[@]}"
  expect_eq "ch-encrypt (files)" "data.zip.enc data.zip.manifest.json schema.sql.enc shop.sql.gz.enc shop.sql.manifest.json " "$(ls -A "$e" | tr '\n' ' ')"
  enc_refused "ch-encrypt" "$e/schema.sql.enc" "$e/data.zip.enc" "$k" "${dst[@]}"
  expect_eq "ch-encrypt (the refused restores created nothing)" "0" "$(ch_q $IT_NAME-ch-dst "SELECT count() FROM system.databases WHERE name = 'shop'")"
  "${dst[@]}" -s="$e/schema.sql.enc" -d="$e/data.zip.enc" --decrypt-key="$k/escrow.key"
  compare "ch-encrypt (native, the second key)" "$(ch_totals_full $IT_NAME-ch-src)" "$(ch_totals_full $IT_NAME-ch-dst)"

  # The manifest needs no key for the files; its checksums do.
  local v=(verify_ "$e/data.zip.manifest.json" -un=default -pn="$CH_DST_TCP" --tls=disable)
  rc_is "ch-encrypt (verify, no key)" 0 "checksums not compared" "${v[@]}"
  rc_is "ch-encrypt (verify, key)" 0 "checksum as recorded" "${v[@]}" --decrypt-key="$k/backup.key"
  rc_is "ch-encrypt (verify, wrong key)" 7 "wrong key" "${v[@]}" --decrypt-key="$k/stranger.key"
  if grep -q cityhash "$e/data.zip.manifest.json"; then echo "FAIL ch-encrypt: the manifest shows a checksum" >&2; return 1; fi
  reset_destinations

  # Portable, with the large tables in files of their own.
  "${src[@]}" -db=shop --only=data -fmt=portable --fetch-batch-size=50000 --schema-output="$e/shop.dbschema" -o="$e/shop.dbdata" "${ENC_ARGS[@]}"
  [ -f "$e/shop_orders.dbdata.enc" ] || { echo "FAIL ch-encrypt: no file for the large table" >&2; ls "$e" >&2; return 1; }
  rc_is "ch-encrypt (dry run)" 0 "every chunk is authentic" "${dst[@]}" -s="$e/shop.dbschema.enc" -d="$e/shop.dbdata.enc" --decrypt-key="$k/backup.key" --dry-run
  enc_refused "ch-encrypt, portable" "$e/shop.dbschema.enc" "$e/shop_orders.dbdata.enc" "$k" "${dst[@]}"
  expect_eq "ch-encrypt (portable: the refused restores created nothing)" "0" "$(ch_q $IT_NAME-ch-dst "SELECT count() FROM system.databases WHERE name = 'shop'")"
  "${dst[@]}" -s="$e/shop.dbschema.enc" -d="$e/shop.dbdata.enc" --decrypt-key="$k/backup.key"
  compare "ch-encrypt (portable)" "$(ch_totals_portable $IT_NAME-ch-src)" "$(ch_totals_portable $IT_NAME-ch-dst)"

  ch_fresh it_enc
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_enc.t (id UInt64, v String) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_enc.t SELECT number, concat('PLAIN-MARKER-', repeat(toString(cityHash64(number)), 12)) FROM numbers(600000);
SQL
  local w="$WORK/enc-ch-watch" one=(--fetch-batch-size=1000000)
  enc_no_plain "ch-encrypt, native" "$w" t.zip "${src[@]}" -db=it_enc --only=data -fmt=native "${one[@]}"
  enc_no_plain "ch-encrypt, portable" "$w" t.dbdata "${src[@]}" -db=it_enc --only=data -fmt=portable
  enc_no_plain "ch-encrypt, sql" "$w" t.sql "${src[@]}" -db=it_enc

  # A dump the server fails part-way leaves no file at all.
  ch_multi $IT_NAME-ch-src <<SQL
DROP USER IF EXISTS it_enc_limited;
CREATE USER it_enc_limited IDENTIFIED BY '$PASSWORD' SETTINGS max_result_rows = 300000, result_overflow_mode = 'throw', max_block_size = 1000;
GRANT SELECT ON it_enc.* TO it_enc_limited;
GRANT SELECT ON system.* TO it_enc_limited;
SQL
  rm -rf "$w"; mkdir -p "$w"
  expect_fail "ch-encrypt (the server fails part-way)" "TOO_MANY_ROWS_OR_BYTES" "$WORK/dbdr" -un=it_enc_limited -pn="$CH_SRC_TCP" \
    --http-port="$CH_SRC_HTTP" --tls=disable -db=it_enc --only=data -fmt=native "${one[@]}" -o="$w/f.zip" "${ENC_ARGS[@]}"
  expect_eq "ch-encrypt (a failed dump leaves no file)" "" "$(ls -A "$w")"
  ch_multi $IT_NAME-ch-src <<<"DROP USER it_enc_limited; DROP DATABASE it_enc SYNC;"
}

case_pg-encrypt() {
  local k="$WORK/enc-pg-keys" e="$WORK/enc-pg"
  enc_keys "$k"; rm -rf "$e"; mkdir -p "$e"
  ENC_ARGS=(--encrypt-to="$k/pub/backup.pub" --encrypt-to="$k/pub/escrow.pub")
  local src=("$WORK/dbdr" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable)
  local dst=("$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable)
  local exists="SELECT count(*) FROM pg_database WHERE datname = 'shop'"

  # On Postgres the sql format is the schema (dbdr writes no rows as SQL
  # text there), and the rows go with it in the native format.
  "${src[@]}" -db=shop --only=schema -o="$e/schema.sql" "${ENC_ARGS[@]}"
  "${src[@]}" -db=shop --only=data -fmt=native --compress=zip --fetch-batch-size=50000 --manifest-checksums -o="$e/data.zip" "${ENC_ARGS[@]}"
  enc_refused "pg-encrypt" "$e/schema.sql.enc" "$e/data.zip.enc" "$k" "${dst[@]}"
  expect_eq "pg-encrypt (the refused restores created nothing)" "0" "$(pg_q $IT_NAME-pg-dst postgres "$exists")"
  "${dst[@]}" -s="$e/schema.sql.enc" -d="$e/data.zip.enc" --decrypt-key="$k/escrow.key"
  compare "pg-encrypt (sql schema and native rows, the second key)" "$(pg_totals_full $IT_NAME-pg-src)" "$(pg_totals_full $IT_NAME-pg-dst)"
  rc_is "pg-encrypt (verify with the key)" 0 "checksum as recorded" verify_ "$e/data.zip.manifest.json" \
    -un=postgres -pn="$PG_DST" --tls=disable --decrypt-key="$k/backup.key"
  # psql reads the decrypted schema as it reads a plain one.
  reset_destinations
  "$WORK/dbdr" decrypt --decrypt-key="$k/backup.key" "$e/schema.sql.enc" > "$e/plain.sql"
  "${src[@]}" -db=shop --only=schema -o="$e/direct.sql"
  # The header has the time of the dump in it; the statements must match.
  expect_eq "pg-encrypt (the decrypted schema is the schema)" "$(grep -v '^--' "$e/direct.sql" | cksum)" "$(grep -v '^--' "$e/plain.sql" | cksum)"

  "${src[@]}" -db=shop --only=data -fmt=portable --fetch-batch-size=50000 --schema-output="$e/shop.dbschema" -o="$e/shop.dbdata" "${ENC_ARGS[@]}"
  [ -f "$e/shop_orders.dbdata.enc" ] || { echo "FAIL pg-encrypt: no file for the large table" >&2; ls "$e" >&2; return 1; }
  enc_refused "pg-encrypt, portable" "$e/shop.dbschema.enc" "$e/shop_orders.dbdata.enc" "$k" "${dst[@]}"
  expect_eq "pg-encrypt (portable: the refused restores created nothing)" "0" "$(pg_q $IT_NAME-pg-dst postgres "$exists")"
  "${dst[@]}" -s="$e/shop.dbschema.enc" -d="$e/shop.dbdata.enc" --decrypt-key="$k/backup.key"
  compare "pg-encrypt (portable)" "$(pg_totals_portable $IT_NAME-pg-src)" "$(pg_totals_portable $IT_NAME-pg-dst)"

  pg_fresh it_enc
  pg_load $IT_NAME-pg-src it_enc <<'SQL'
CREATE TABLE t (id int PRIMARY KEY, v text);
INSERT INTO t SELECT g, 'PLAIN-MARKER-' || repeat(md5(g::text), 6) FROM generate_series(1, 400000) g;
SQL
  local w="$WORK/enc-pg-watch" one=(--fetch-batch-size=1000000)
  enc_no_plain "pg-encrypt, native" "$w" t.zip "${src[@]}" -db=it_enc --only=data -fmt=native "${one[@]}"
  enc_no_plain "pg-encrypt, portable" "$w" t.dbdata "${src[@]}" -db=it_enc --only=data -fmt=portable

  # A connection lost part-way: the dump fails and leaves no file.
  enc_freeze "$w" "${src[@]}" -db=it_enc --only=data -fmt=native "${one[@]}" -o="$w/f.zip" "${ENC_ARGS[@]}"
  pg_q $IT_NAME-pg-src postgres "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'it_enc'" >/dev/null
  kill -CONT "$FROZEN"
  local rc=0; wait "$FROZEN" || rc=$?
  [ "$rc" -ne 0 ] || { echo "FAIL pg-encrypt: the dump succeeded without its connection" >&2; return 1; }
  expect_eq "pg-encrypt (a failed dump leaves no file)" "" "$(ls -A "$w")"
  echo "ok   pg-encrypt (connection lost: exit $rc, no file left)"
  pg_done it_enc
}

# Issue #37: dumps to and restores from S3-compatible object storage.
#
# The server is MinIO, on 127.0.0.1 with TLS: its certificate is signed
# by a CA made here, which dbdr is told of as it would be of a company's.
build_minio() {
  if [ -z "${MINIO_BIN:-}" ]; then
    log "building MinIO $MINIO_VERSION"
    (cd "$WORK" && GOBIN="$WORK/bin" GOFLAGS= go install "github.com/minio/minio@$MINIO_VERSION" 2>"$WORK/minio-build.log") \
      || { tail -5 "$WORK/minio-build.log" >&2; return 1; }
    MINIO_BIN="$WORK/bin/minio"
  fi
  (cd "$ROOT" && go build -o "$WORK/s3tool" ./scripts/s3tool)
}

# s3_start -- a new, empty server, the variables that lead to it, and the
# bucket "backups". The case runs in a subshell, so its end stops it.
s3_start() {
  local d="$WORK/s3"
  rm -rf "$d"; mkdir -p "$d/certs" "$d/data"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj "/CN=dbdr-it test CA" \
    -keyout "$d/ca.key" -out "$d/ca.pem" 2>/dev/null
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=localhost" \
    -keyout "$d/certs/private.key" -out "$d/csr.pem" 2>/dev/null
  printf 'subjectAltName=IP:127.0.0.1,DNS:localhost\nbasicConstraints=CA:FALSE\n' > "$d/ext"
  openssl x509 -req -in "$d/csr.pem" -CA "$d/ca.pem" -CAkey "$d/ca.key" -CAcreateserial -days 2 -extfile "$d/ext" \
    -out "$d/certs/public.crt" 2>/dev/null
  MINIO_ROOT_USER=dbdr-it MINIO_ROOT_PASSWORD="$PASSWORD" MINIO_BROWSER=off MINIO_UPDATE=off \
    "$MINIO_BIN" server --quiet --certs-dir "$d/certs" --address "127.0.0.1:$S3_PORT" "$d/data" >"$d/log" 2>&1 &
  S3_PID=$!
  trap stop_s3 EXIT
  export AWS_ACCESS_KEY_ID=dbdr-it AWS_SECRET_ACCESS_KEY="$PASSWORD" AWS_REGION=us-east-1 AWS_CA_BUNDLE="$d/ca.pem" \
    AWS_ENDPOINT_URL="https://127.0.0.1:$S3_PORT" AWS_EC2_METADATA_DISABLED=true
  local i
  for i in $(seq 1 60); do
    if "$WORK/s3tool" mb backups 2>"$d/mb.log"; then return 0; fi
    sleep 0.5
  done
  echo "the S3 server did not start:" >&2; tail -5 "$d/log" "$d/mb.log" >&2; return 1
}
s3_ls() { "$WORK/s3tool" ls backups | tr '\n' ' '; }

case_s3-formats() {
  s3_start
  local k="$WORK/s3-keys" b=s3://backups; enc_keys "$k"
  local enc=(--encrypt-to="$k/pub/backup.pub") key=(--decrypt-key="$k/backup.key")

  # ClickHouse. Plain native, with the endpoint as a flag.
  env -u AWS_ENDPOINT_URL "$WORK/dbdr" -un=default -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable -db=shop \
    --only=data -fmt=native --fetch-batch-size=50000 --manifest-checksums --s3-endpoint="$AWS_ENDPOINT_URL" \
    --schema-output=$b/ch/schema.sql -o=$b/ch/data.zip
  expect_eq "s3-formats (objects)" "ch/data.zip ch/data.zip.manifest.json ch/schema.sql " "$(s3_ls)"
  rc_is "s3-formats (ch native, restore's dry run)" 0 "dry run passed" restore_ch_dst -s=$b/ch/schema.sql -d=$b/ch/data.zip --dry-run
  restore_ch_dst -s=$b/ch/schema.sql -d=$b/ch/data.zip
  compare "s3-formats (ch native)" "$(ch_totals_full $IT_NAME-ch-src)" "$(ch_totals_full $IT_NAME-ch-dst)"
  rc_is "s3-formats (ch native, verify)" 0 "checksum as recorded" verify_ $b/ch/data.zip.manifest.json -un=default -pn="$CH_DST_TCP" --tls=disable
  "$WORK/s3tool" put backups ch/data.zip "not what was dumped"
  rc_is "s3-formats (verify finds a replaced object)" 7 "truncated" verify_ $b/ch/data.zip.manifest.json
  reset_destinations

  # Portable, encrypted, with a rate, and a large table's own object.
  dbdr_ch_src -db=shop --only=data -fmt=portable --fetch-batch-size=50000 --max-rate=50MB --schema-output=$b/p/shop.dbschema -o=$b/p/shop.dbdata "${enc[@]}"
  [[ "$(s3_ls)" == *"p/shop_orders.dbdata.enc"* ]] || { echo "FAIL s3-formats: no object for the large table: $(s3_ls)" >&2; return 1; }
  rc_is "s3-formats (no key)" 2 "--decrypt-key" restore_ch_dst -s=$b/p/shop.dbschema.enc -d=$b/p/shop.dbdata.enc
  restore_ch_dst -s=$b/p/shop.dbschema.enc -d=$b/p/shop.dbdata.enc "${key[@]}" --max-rate=50MB
  compare "s3-formats (ch portable, encrypted)" "$(ch_totals_portable $IT_NAME-ch-src)" "$(ch_totals_portable $IT_NAME-ch-dst)"
  rc_is "s3-formats (verify, encrypted)" 0 "every chunk is authentic" verify_ $b/p/shop.dbdata.manifest.json "${key[@]}"
  reset_destinations

  # SQL, compressed and encrypted; under a prefix with the default name.
  dbdr_ch_src -db=shop --split-insert-size=10000 --compress=gzip -o=$b/sql/ "${enc[@]}"
  local sql; sql="$("$WORK/s3tool" ls backups | grep '^sql/shop_.*[.]sql[.]gz[.]enc$')"
  "$WORK/dbdr" decrypt "${key[@]}" "$b/$sql" | gunzip | ch_multi $IT_NAME-ch-dst
  compare "s3-formats (ch sql, encrypted)" "$(ch_totals_full $IT_NAME-ch-src)" "$(ch_totals_full $IT_NAME-ch-dst)"
  reset_destinations

  # PostgreSQL, native and encrypted, then portable.
  dbdr_pg_src -db=shop --only=data -fmt=native --compress=zip --fetch-batch-size=50000 --manifest-checksums \
    --schema-output=$b/pg/schema.sql -o=$b/pg/data.zip "${enc[@]}"
  restore_pg_dst -s=$b/pg/schema.sql.enc -d=$b/pg/data.zip.enc "${key[@]}"
  compare "s3-formats (pg native, encrypted)" "$(pg_totals_full $IT_NAME-pg-src)" "$(pg_totals_full $IT_NAME-pg-dst)"
  rc_is "s3-formats (pg native, verify)" 0 "checksum as recorded" verify_ $b/pg/data.zip.manifest.json "${key[@]}" -un=postgres -pn="$PG_DST" --tls=disable
  reset_destinations
  dbdr_pg_src -db=shop --only=data -fmt=portable --fetch-batch-size=50000 --schema-output=$b/pp/shop.dbschema -o=$b/pp/shop.dbdata
  restore_pg_dst -s=$b/pp/shop.dbschema -d=$b/pp/shop.dbdata
  compare "s3-formats (pg portable)" "$(pg_totals_portable $IT_NAME-pg-src)" "$(pg_totals_portable $IT_NAME-pg-dst)"
}

# s3_wait_upload <key> <pid> -- until the dump has started the upload.
s3_wait_upload() {
  while kill -0 "$2" 2>/dev/null; do
    [ "$("$WORK/s3tool" uploads backups "$1")" = 0 ] || { sleep 1; return 0; }
    sleep 0.1
  done
  echo "FAIL: the dump ended before it could be stopped" >&2; return 1
}

case_s3-failures() {
  s3_start
  local b=s3://backups t="$WORK/s3-small"
  ch_fresh it_s3; pg_fresh it_s3
  # Keys that cannot be split: the native dump reads each table as one
  # range, of some 60 MB that do not compress.
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_s3.t (id String, v String) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_s3.t SELECT toString(number), randomPrintableASCII(200) FROM numbers(300000);
SQL
  pg_load $IT_NAME-pg-src it_s3 <<'SQL'
CREATE TABLE t (id int, v text);
INSERT INTO t SELECT g, (SELECT string_agg(md5(g::text || i::text), '') FROM generate_series(1, 6) i) FROM generate_series(1, 300000) g;
SQL
  local ch=("$WORK/dbdr" -un=default -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable -db=it_s3 --only=data -fmt=native)
  local pg=("$WORK/dbdr" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable -db=it_s3 --only=data -fmt=native)

  # The only disk a dump may use holds 4 MB.
  if small_disk "$t"; then
    (
      trap 'small_disk_off "$t"' EXIT # and not the server
      expect_fail "s3-failures (the dump is larger than the disk)" "no space left" "${ch[@]}" -o="$t/x.zip"
      rm -f "$t"/* "$t"/.dbdr* "$t"/.x*
      TMPDIR="$t" "${ch[@]}" --schema-output=$b/ch/s.sql -o=$b/ch/d.zip
      TMPDIR="$t" "${pg[@]}" --schema-output=$b/pg/s.sql -o=$b/pg/d.zip --compress=zip
      TMPDIR="$t" restore_ch_dst -s=$b/ch/s.sql -d=$b/ch/d.zip
      TMPDIR="$t" restore_pg_dst -s=$b/pg/s.sql -d=$b/pg/d.zip
      expect_eq "s3-failures (nothing is left on the disk)" "" "$(ls -A "$t" | grep -v '^[.]fseventsd$' || true)"
    )
    local q="SELECT count(), sum(cityHash64(*)) FROM it_s3.t" p="SELECT count(*), sum(hashtext(t::text)::bigint) FROM t"
    expect_eq "s3-failures (ch: 60 MB over a 4 MB disk)" "$(ch_q $IT_NAME-ch-src "$q")" "$(ch_q $IT_NAME-ch-dst "$q")"
    expect_eq "s3-failures (pg: 60 MB over a 4 MB disk)" "$(pg_q $IT_NAME-pg-src it_s3 "$p")" "$(pg_q $IT_NAME-pg-dst it_s3 "$p")"
    echo "ok   s3-failures (dumps larger than the disk arrive whole)"
  elif [ "${IT_REQUIRE_SMALL_DISK:-0}" = 1 ]; then
    echo "FAIL s3-failures: cannot make a small disk here" >&2; return 1
  else
    echo "skip s3-failures (small disk): cannot make one here"
  fi

  # Stopped part-way: the older object keeps its content, and no new one
  # appears. After kill -9 only the unfinished upload is left.
  "$WORK/s3tool" put backups f.zip "last night's"
  local before pid rc sig left; before="$(s3_ls)"
  for sig in TERM INT KILL; do
    "${ch[@]}" --max-rate=5MB --s3-part-size=5MiB --schema-output=$b/f.sql -o=$b/f.zip >"$WORK/s3-$sig.log" 2>&1 &
    pid=$!; s3_wait_upload f.zip $pid; sleep 1
    kill -$sig $pid; rc=0; wait $pid || rc=$?
    [ $rc -ne 0 ] || { echo "FAIL s3-failures: the dump succeeded after SIG$sig" >&2; return 1; }
    left="$("$WORK/s3tool" uploads backups f.zip)"
    expect_eq "s3-failures (SIG$sig: objects)" "$before" "$(s3_ls)"
    expect_eq "s3-failures (SIG$sig: the older object)" "last night's" "$("$WORK/s3tool" get backups f.zip)"
    if [ $sig = KILL ]; then expect_eq "s3-failures (SIG$sig: unfinished uploads)" 1 "$left"
    else expect_eq "s3-failures (SIG$sig: unfinished uploads)" 0 "$left"; fi
    echo "ok   s3-failures (SIG$sig: exit $rc, no new object)"
  done

  # The database goes away.
  "${pg[@]}" --max-rate=5MB -o=$b/g.zip >"$WORK/s3-lost.log" 2>&1 &
  pid=$!; s3_wait_upload g.zip $pid
  pg_q $IT_NAME-pg-src postgres "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'it_s3'" >/dev/null
  rc=0; wait $pid || rc=$?
  expect_eq "s3-failures (lost connection: exit status)" 5 "$rc"
  expect_eq "s3-failures (lost connection: objects)" "$before" "$(s3_ls)"
  expect_eq "s3-failures (lost connection: uploads)" 0 "$("$WORK/s3tool" uploads backups g.zip)"

  # A credential that can add and not read is enough for a dump.
  local wo; wo="$("$WORK/s3tool" writeonly backups)"
  # shellcheck disable=SC2086
  env $wo "${pg[@]}" --schema-output=$b/wo/s.sql -o=$b/wo/d.zip
  # shellcheck disable=SC2086
  rc_is "s3-failures (the same credential cannot restore)" 3 "refused" env $wo "$WORK/dbdr" restore -e=postgres -un=postgres \
    -pn="$PG_DST" --tls=disable -s=$b/wo/s.sql -d=$b/wo/d.zip
  rc_is "s3-failures (dry run)" 0 "started and aborted" "${ch[@]}" -o=$b/dry.zip --dry-run
  [[ "$(s3_ls)" != *dry* ]] || { echo "FAIL s3-failures: the dry run left an object" >&2; return 1; }

  # Settings that cannot work fail before a row is read.
  before="$(s3_ls)"
  rc_is "s3-failures (wrong credentials)" 3 "s3://backups/x.zip" env AWS_SECRET_ACCESS_KEY=wrong "${ch[@]}" -o=$b/x.zip
  rc_is "s3-failures (no such bucket)" 3 "NoSuchBucket" "${ch[@]}" -o=s3://missing/x.zip
  rc_is "s3-failures (unknown CA)" 3 "certificate" env -u AWS_CA_BUNDLE "${ch[@]}" -o=$b/x.zip
  rc_is "s3-failures (http)" 2 "--s3-allow-http" "${ch[@]}" -o=$b/x.zip --s3-endpoint="http://127.0.0.1:$S3_PORT"
  rc_is "s3-failures (no credentials)" 2 "AWS_ACCESS_KEY_ID" env -u AWS_ACCESS_KEY_ID -u AWS_SECRET_ACCESS_KEY HOME="$WORK" "${ch[@]}" -o=$b/x.zip
  expect_eq "s3-failures (objects at the end)" "$before" "$(s3_ls)"
  ch_q $IT_NAME-ch-src "DROP DATABASE it_s3 SYNC"; ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_s3 SYNC"
  pg_done it_s3
}

# res_state <state file> <expression over the state s> -- prints it, or
# nothing if there is no state yet.
res_state() { python3 -c 'import json, sys
try: s = json.load(open(sys.argv[1]))
except FileNotFoundError: sys.exit()
print(eval(sys.argv[2]))' "$1" "$2"; }

# res_kill <label> <signal> <state file> <expression> <command...> --
# starts the command, and ends it a moment after the expression over its
# state has become true. The command must be the program itself.
res_kill() {
  local label="$1" sig="$2" state="$3" cond="$4" pid rc=0; shift 4
  "$@" >"$WORK/res.log" 2>&1 &
  pid=$!
  while [ "$(res_state "$state" "$cond")" != True ]; do
    kill -0 $pid 2>/dev/null || { echo "FAIL $label: ended too early:" >&2; tail -5 "$WORK/res.log" >&2; return 1; }
    sleep 0.05
  done
  sleep 0.4
  kill -"$sig" $pid 2>/dev/null || true; wait $pid || rc=$?
  [ $rc -ne 0 ] || { echo "FAIL $label: ended before it was killed:" >&2; tail -20 "$WORK/res.log" >&2; return 1; }
}

RES_CH="SELECT * FROM (SELECT 'a', count(), sum(cityHash64(*)) FROM it_res.a UNION ALL SELECT 'b', count(), sum(cityHash64(*)) FROM it_res.b
  UNION ALL SELECT 'c', count(), sum(cityHash64(*)) FROM it_res.c UNION ALL SELECT 'd', count(), sum(cityHash64(*)) FROM it_res.d
  UNION ALL SELECT 'e', count(), sum(cityHash64(*)) FROM it_res.e UNION ALL SELECT 'm', count(), sum(cityHash64(*)) FROM it_res.m) ORDER BY 1"
RES_PG="SELECT 'a', count(*), sum(hashtext(t::text)::bigint) FROM a t UNION ALL SELECT 'b', count(*), sum(hashtext(t::text)::bigint) FROM b t
  UNION ALL SELECT 'c', count(*), sum(hashtext(t::text)::bigint) FROM c t UNION ALL SELECT 'd', count(*), sum(hashtext(t::text)::bigint) FROM d t
  UNION ALL SELECT 'e', count(*), sum(hashtext(t::text)::bigint) FROM e t ORDER BY 1"

# res_load -- a small table and four of 8 MB; on ClickHouse also a view
# that writes to a table of its own.
res_load() {
  ch_fresh it_res; pg_fresh it_res
  { echo "CREATE TABLE it_res.a (id UInt64, v String) ENGINE = MergeTree ORDER BY id; INSERT INTO it_res.a SELECT number, toString(number) FROM numbers(1000);"
    local t
    for t in b c d e; do echo "CREATE TABLE it_res.$t (id UInt64, v String) ENGINE = MergeTree ORDER BY id;"; done
    echo "CREATE TABLE it_res.m (id UInt64, n UInt64) ENGINE = MergeTree ORDER BY id;"
    echo "CREATE MATERIALIZED VIEW it_res.mv TO it_res.m AS SELECT id, length(v) AS n FROM it_res.c WHERE id % 1000 = 0;"
    for t in b c d e; do echo "INSERT INTO it_res.$t SELECT number, randomPrintableASCII(200) FROM numbers(40000);"; done
  } | ch_multi $IT_NAME-ch-src
  { echo "CREATE TABLE a (id bigserial PRIMARY KEY, v text); INSERT INTO a (v) SELECT g::text FROM generate_series(1, 1000) g;"
    for t in b c d e; do
      echo "CREATE TABLE $t (id int PRIMARY KEY, a_id bigint NOT NULL REFERENCES a, v text);"
      echo "INSERT INTO $t SELECT g, g % 1000 + 1, (SELECT string_agg(md5('$t' || g::text || i::text), '') FROM generate_series(1, 6) i) FROM generate_series(1, 40000) g;"
    done; } | pg_load $IT_NAME-pg-src it_res
}
res_drop_dst() {
  ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_res SYNC"
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_res" >/dev/null 2>&1
}

# res_dump <label> <engine> <signal> <output> <finished tables> <args...>
# -- a dump killed with that many tables finished, and gone on with. The
# finished tables must not be read again. The output is left in place.
res_dump() {
  local label="resume-dump ($1)" eng="$2" sig="$3" out="$4" n="$5" st="$WORK/res.state" cmd f done_ reads; shift 5
  rm -f "$st"*
  if [ $eng = ch ]; then cmd=("$WORK/dbdr" -un=default -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP")
  else cmd=("$WORK/dbdr" -e=postgres -un=postgres -pn="$PG_SRC"); fi
  cmd+=(--tls=disable -db=it_res --only=data -o="$out" --resume="$st" --manifest-checksums "$@")
  res_kill "$label" "$sig" "$st" "len(s['finished_tables']) >= $n" "${cmd[@]}" --max-rate=8MB
  [ "$sig" = KILL ] || grep -q "Run the same command again" "$WORK/res.log" || { echo "FAIL $label: no word on how to go on" >&2; tail -3 "$WORK/res.log" >&2; return 1; }

  # Incomplete, and it shows.
  if [[ "$out" == s3://* ]]; then expect_eq "$label: objects before the end" "" "$(s3_ls)"
  else
    [ -z "$(find "$(dirname "$out")" -type f ! -name '*.partial' ! -name '.*')" ] || { echo "FAIL $label: a file has its name before the end: $(ls -A "$(dirname "$out")")" >&2; return 1; }
    [ -n "$(find "$(dirname "$out")" -name '*.partial')" ] || { echo "FAIL $label: nothing was kept" >&2; return 1; }
  fi
  ! grep -qF "$PASSWORD" "$st" || { echo "FAIL $label: the password is in the state" >&2; return 1; }
  done_="$(res_state "$st" "' '.join(sorted(k.split('/')[1].split('.')[-1] for k in s['finished_tables']))")"

  rc_is "$label: another command line" 4 "started differently" "${cmd[@]}" --include-table=a,b
  if [ $eng = ch ]; then ch_q $IT_NAME-ch-src "SYSTEM FLUSH LOGS"; ch_q $IT_NAME-ch-src "TRUNCATE TABLE system.query_log"
  else pg_q $IT_NAME-pg-src it_res "SELECT pg_stat_reset()" >/dev/null; fi
  "${cmd[@]}" 2>"$WORK/res.log" || { echo "FAIL $label: the second run failed" >&2; tail -5 "$WORK/res.log" >&2; return 1; }
  grep -q "^resuming the dump" "$WORK/res.log" || { echo "FAIL $label: it did not resume" >&2; return 1; }
  for f in $done_; do
    if [ $eng = ch ]; then
      ch_q $IT_NAME-ch-src "SYSTEM FLUSH LOGS"
      reads="$(ch_q $IT_NAME-ch-src "SELECT countIf(has(tables, 'it_res.$f')), countIf(has(tables, 'it_res.e')) > 0 FROM system.query_log WHERE type = 'QueryFinish' AND query_kind = 'Select' AND query NOT LIKE '%system.%'" | tr '\t' ' ')"
    else
      sleep 1.1 # until the server has counted
      reads="$(pg_q $IT_NAME-pg-src it_res "SELECT (SELECT coalesce(seq_scan, 0) + coalesce(idx_scan, 0) FROM pg_stat_user_tables WHERE relname = '$f') || ' ' || CASE WHEN (SELECT seq_scan + coalesce(idx_scan, 0) FROM pg_stat_user_tables WHERE relname = 'e') > 0 THEN 1 ELSE 0 END")"
    fi
    expect_eq "$label: reads of finished table $f, and whether e was read" "0 1" "$reads"
  done
  [ -z "$(ls "$st"* 2>/dev/null)" ] || { echo "FAIL $label: the state is still there" >&2; return 1; }
  if [ $eng = pg ]; then
    grep -q "not all of one moment" "$WORK/res.log" || { echo "FAIL $label: no warning about the moment" >&2; return 1; }
  fi
  echo "ok   $label (finished before SIG$sig: $done_; not read again)"
}

case_resume-dump() {
  s3_start
  local k="$WORK/res-keys" d="$WORK/res" want_ch want_pg; enc_keys "$k"
  local enc=(--encrypt-to="$k/pub/backup.pub") key=(--decrypt-key="$k/backup.key")
  res_load
  want_ch="$(ch_q $IT_NAME-ch-src "$RES_CH")"; want_pg="$(pg_q $IT_NAME-pg-src it_res "$RES_PG")"
  local ch_v=(-un=default -pn="$CH_DST_TCP" --tls=disable) pg_v=(-un=postgres -pn="$PG_DST" --tls=disable)

  rm -rf "$d"; mkdir -p "$d"
  res_dump "ch native" ch KILL "$d/d.zip" 4 -fmt=native --schema-output="$d/s.sql"
  expect_eq "resume-dump (files)" "d.zip d.zip.manifest.json s.sql " "$(ls -A "$d" | tr '\n' ' ')"
  restore_ch_dst -s="$d/s.sql" -d="$d/d.zip"
  compare "resume-dump (ch native)" "$want_ch" "$(ch_q $IT_NAME-ch-dst "$RES_CH")"
  rc_is "resume-dump (ch native, verify)" 0 "checksum as recorded" verify_ "$d/d.zip.manifest.json" "${ch_v[@]}"
  res_drop_dst

  rm -rf "$d"; mkdir -p "$d"
  res_dump "ch portable, encrypted" ch INT "$d/d.dbdata" 3 -fmt=portable --fetch-batch-size=30000 --schema-output="$d/s.dbschema" "${enc[@]}"
  restore_ch_dst -s="$d/s.dbschema.enc" -d="$d/d.dbdata.enc" "${key[@]}"
  compare "resume-dump (ch portable, encrypted)" "$want_ch" "$(ch_q $IT_NAME-ch-dst "$RES_CH")"
  rc_is "resume-dump (ch portable, verify)" 0 "checksum as recorded" verify_ "$d/d.dbdata.manifest.json" "${key[@]}" "${ch_v[@]}"
  res_drop_dst

  rm -rf "$d"; mkdir -p "$d"
  res_dump "pg native, compressed, encrypted" pg KILL "$d/d.zip" 4 -fmt=native --compress=zip --schema-output="$d/s.sql" "${enc[@]}"
  restore_pg_dst -s="$d/s.sql.enc" -d="$d/d.zip.enc" "${key[@]}"
  compare "resume-dump (pg native, encrypted)" "$want_pg" "$(pg_q $IT_NAME-pg-dst it_res "$RES_PG")"
  rc_is "resume-dump (pg native, verify)" 0 "not all of one moment" verify_ "$d/d.zip.manifest.json" "${key[@]}" "${pg_v[@]}"
  res_drop_dst

  # In a bucket: the upload stays open in between.
  res_dump "pg native, bucket" pg TERM s3://backups/p/d.zip 3 -fmt=native --schema-output=s3://backups/p/s.sql --s3-part-size=5MiB "${enc[@]}"
  expect_eq "resume-dump (objects)" "p/d.zip.enc p/d.zip.manifest.json p/s.sql.enc " "$(s3_ls)"
  restore_pg_dst -s=s3://backups/p/s.sql.enc -d=s3://backups/p/d.zip.enc "${key[@]}"
  compare "resume-dump (pg native, bucket)" "$want_pg" "$(pg_q $IT_NAME-pg-dst it_res "$RES_PG")"
  expect_eq "resume-dump (unfinished uploads)" 0 "$("$WORK/s3tool" uploads backups p/d.zip.enc)"
  local o; for o in $(s3_ls); do "$WORK/s3tool" rm backups "$o"; done
  res_dump "ch portable, bucket" ch KILL s3://backups/c/d.dbdata 3 -fmt=portable --fetch-batch-size=30000 --schema-output=s3://backups/c/s.dbschema
  restore_ch_dst -s=s3://backups/c/s.dbschema -d=s3://backups/c/d.dbdata
  compare "resume-dump (ch portable, bucket)" "$want_ch" "$(ch_q $IT_NAME-ch-dst "$RES_CH")"
  rc_is "resume-dump (ch portable, bucket, verify)" 0 "verified" verify_ s3://backups/c/d.dbdata.manifest.json
  res_drop_dst

  # A table that changed after it was finished, and nothing finished yet.
  rm -rf "$d"; mkdir -p "$d"
  local cmd=("$WORK/dbdr" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable -db=it_res --only=data -fmt=native -o="$d/d.zip" --resume="$WORK/res.state")
  res_kill "resume-dump (changed table)" KILL "$WORK/res.state" "len(s['finished_tables']) >= 2" "${cmd[@]}" --max-rate=8MB
  pg_q $IT_NAME-pg-src it_res "ALTER TABLE a ADD COLUMN w int" >/dev/null
  rc_is "resume-dump (changed table)" 4 "definition has changed" "${cmd[@]}"
  ch_q $IT_NAME-ch-src "DROP DATABASE it_res SYNC"; pg_done it_res
}

# res_restore <label> <engine> <signal> <finished tables> <args...> -- a
# restore killed while it loads the table after those, and gone on with.
res_restore() {
  local label="resume-restore ($1)" eng="$2" sig="$3" n="$4" st="$WORK/res.state" cmd cur f; shift 4
  rm -f "$st"*; res_drop_dst
  if [ $eng = ch ]; then cmd=("$WORK/dbdr" restore -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP")
  else cmd=("$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST"); fi
  cmd+=(--tls=disable --resume="$st" "$@")
  res_kill "$label" "$sig" "$st" "len(s['finished_tables']) >= $n and 'current' in s" "${cmd[@]}" --max-rate=5MB
  cur="$(res_state "$st" "s.get('current', '').split('/')[-1]")"
  [ -n "$cur" ] || { echo "FAIL $label: no table was being loaded" >&2; return 1; }
  f="$(res_state "$st" "' '.join(k.split('/')[1] for k in s['finished_tables'])")"
  if [ $eng = ch ]; then
    # What a load leaves depends on the server's block size; make sure
    # that there is something.
    ch_q $IT_NAME-ch-dst "INSERT INTO it_res.$cur SELECT * FROM generateRandom() LIMIT 10"
    ch_q $IT_NAME-ch-dst "SYSTEM FLUSH LOGS"; ch_q $IT_NAME-ch-dst "TRUNCATE TABLE system.query_log"
  fi
  "${cmd[@]}" 2>"$WORK/res.log" || { echo "FAIL $label: the second run failed" >&2; tail -5 "$WORK/res.log" >&2; return 1; }
  grep -q "^resuming the restore" "$WORK/res.log" && grep -q "$cur: emptied" "$WORK/res.log" || { echo "FAIL $label: it did not empty $cur" >&2; cat "$WORK/res.log" >&2; return 1; }
  [ -z "$(ls "$st"* 2>/dev/null)" ] || { echo "FAIL $label: the state is still there" >&2; return 1; }
  if [ $eng = ch ]; then
    local t; ch_q $IT_NAME-ch-dst "SYSTEM FLUSH LOGS"
    for t in $f; do
      expect_eq "$label: loads of finished table $t" 0 "$(ch_q $IT_NAME-ch-dst "SELECT count() FROM system.query_log WHERE query_kind = 'Insert' AND has(tables, 'it_res.$t')")"
    done
    compare "$label" "$(ch_q $IT_NAME-ch-src "$RES_CH")" "$(ch_q $IT_NAME-ch-dst "$RES_CH")"
  else
    compare "$label" "$(pg_q $IT_NAME-pg-src it_res "$RES_PG")" "$(pg_q $IT_NAME-pg-dst it_res "$RES_PG")"
  fi
  echo "ok   $label (loaded before SIG$sig: $(echo $f); $cur loaded again)"
}

case_resume-restore() {
  local d="$WORK/resr" k="$WORK/res-keys"; enc_keys "$k"
  local enc=(--encrypt-to="$k/pub/backup.pub") key=(--decrypt-key="$k/backup.key")
  res_load; rm -rf "$d"; mkdir -p "$d"
  dbdr_ch_src -db=it_res --only=data -fmt=native --schema-output="$d/c.sql" -o="$d/c.zip"
  dbdr_ch_src -db=it_res --only=data -fmt=portable --fetch-batch-size=30000 --schema-output="$d/c.dbschema" -o="$d/c.dbdata"
  dbdr_pg_src -db=it_res --only=data -fmt=native --schema-output="$d/p.sql" -o="$d/p.zip" "${enc[@]}"
  dbdr_pg_src -db=it_res --only=data -fmt=portable --fetch-batch-size=30000 --schema-output="$d/p.dbschema" -o="$d/p.dbdata"

  res_restore "ch native" ch KILL 2 -s="$d/c.sql" -d="$d/c.zip"
  # The view was off when the first run was killed. It is back, and works.
  local m; m="$(ch_q $IT_NAME-ch-dst "SELECT count() FROM it_res.m")"
  ch_q $IT_NAME-ch-dst "INSERT INTO it_res.c VALUES (1000000, 'x')"
  expect_eq "resume-restore (the view is attached again)" $((m + 1)) "$(ch_q $IT_NAME-ch-dst "SELECT count() FROM it_res.m")"
  res_restore "ch portable" ch INT 2 -s="$d/c.dbschema" -d="$d/c.dbdata"
  local defs="SELECT (SELECT count(*) FROM pg_indexes WHERE schemaname = 'public'), (SELECT count(*) FROM pg_constraint WHERE contype = 'f'), (SELECT last_value FROM a_id_seq)"
  res_restore "pg native, encrypted" pg KILL 2 -s="$d/p.sql.enc" -d="$d/p.zip.enc" "${key[@]}"
  expect_eq "resume-restore (indexes, foreign keys, sequence)" "$(pg_q $IT_NAME-pg-src it_res "$defs")" "$(pg_q $IT_NAME-pg-dst it_res "$defs")"
  res_restore "pg portable" pg TERM 2 -s="$d/p.dbschema" -d="$d/p.dbdata"

  # What must be refused: a table that something else changed, another
  # dump, and rows that were there before.
  local st="$WORK/res.state" cmd=("$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable --resume="$WORK/res.state" -s="$d/p.dbschema")
  res_drop_dst
  res_kill "resume-restore (refusals)" KILL "$st" "len(s['finished_tables']) >= 1 and 'current' in s" "${cmd[@]}" -d="$d/p.dbdata" --max-rate=5MB
  local t; t="$(res_state "$st" "list(s['finished_tables'])[0].split('/')[1]")"
  pg_q $IT_NAME-pg-dst it_res "DELETE FROM $t WHERE id = 5" >/dev/null
  rc_is "resume-restore (a finished table was changed)" 4 "something else changed it" "${cmd[@]}" -d="$d/p.dbdata"
  local f; for f in "$d"/p*.dbdata; do cp "$f" "$WORK/res-other${f#"$d/p"}"; done # all of its files (bug 0020)
  rc_is "resume-restore (another dump)" 4 "started differently" "${cmd[@]}" -d="$WORK/res-other.dbdata"
  rm -f "$st"; res_drop_dst
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_res" >/dev/null
  pg_q $IT_NAME-pg-dst it_res "CREATE TABLE a (id bigint, v text); INSERT INTO a VALUES (1, 'mine')" >/dev/null
  rc_is "resume-restore (rows of someone else)" 4 "already hold rows: it_res.public.a. Nothing was loaded" "$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable \
    --resume="$st" -db=it_res -d="$d/p.dbdata" --include-table=a
  expect_eq "resume-restore (they are still there)" "1|mine" "$(pg_q $IT_NAME-pg-dst it_res "SELECT * FROM a")"
  [ ! -e "$st" ] || { echo "FAIL resume-restore: a refused restore left a state" >&2; return 1; }
  ch_q $IT_NAME-ch-src "DROP DATABASE it_res SYNC"; res_drop_dst; pg_done it_res
}

# inc_size <smaller file> <larger file> <label> -- the first must be less
# than a tenth of the second.
inc_size() {
  local a b; a="$(wc -c <"$1" | tr -d ' ')"; b="$(wc -c <"$2" | tr -d ' ')"
  [ $((a * 10)) -lt "$b" ] || { echo "FAIL $3: the increment has $a bytes, the full dump $b" >&2; return 1; }
  echo "ok   $3 (the increment has $a bytes, the full dump $b)"
}

# inc_refusals <label> <restore function> <dir> -- every broken chain of
# full, 1 and 2 is refused before anything is changed.
inc_refusals() {
  local l="$1" r="$2" d="$3"
  rc_is "$l (increment alone)" 4 "is an increment" "$r" -s="$d/2.sql" -d="$d/2.zip"
  rc_is "$l (one missing)" 4 "chain is broken" "$r" -s="$d/2.sql" -d="$d/full.zip" --increment="$d/2.zip"
  rc_is "$l (wrong order)" 4 "not in order" "$r" -s="$d/2.sql" -d="$d/full.zip" --increment="$d/2.zip" --increment="$d/1.zip"
  rc_is "$l (one twice)" 4 "not in order" "$r" -s="$d/2.sql" -d="$d/full.zip" --increment="$d/1.zip" --increment="$d/1.zip"
  rc_is "$l (another full dump)" 4 "chain is broken" "$r" -s="$d/2.sql" -d="$d/other.zip" --increment="$d/1.zip"
}

inc_ch_totals() { # inc_ch_totals <container>
  local t
  for t in $(ch_q "$1" "SELECT name FROM system.tables WHERE database = 'it_inc' AND engine NOT IN ('MaterializedView', 'View') ORDER BY name"); do
    echo "$t $(ch_q "$1" "SELECT count(), sum(cityHash64(*)) FROM it_inc.$t")"
  done
}

case_ch-incremental() {
  s3_start
  local d="$WORK/inc" k="$WORK/inc-keys" b=s3://backups; rm -rf "$d"; mkdir -p "$d"; enc_keys "$k"
  ch_fresh it_inc
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_inc.big (day Date, id UInt64, v String) ENGINE = MergeTree PARTITION BY toYYYYMM(day) ORDER BY id;
INSERT INTO it_inc.big SELECT toDate('2026-01-15') + INTERVAL number % 10 MONTH, number, randomPrintableASCII(100) FROM numbers(200000);
CREATE TABLE it_inc.plain (id UInt64, v String) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_inc.plain SELECT number, randomPrintableASCII(100) FROM numbers(50000);
CREATE TABLE it_inc.small (k String, n UInt32) ENGINE = MergeTree PARTITION BY k ORDER BY n;
INSERT INTO it_inc.small VALUES ('it''s', 1), ('b', 2), ('c', 3);
CREATE TABLE it_inc.replaced (id UInt64, v UInt32) ENGINE = ReplacingMergeTree(v) PARTITION BY id % 4 ORDER BY id;
INSERT INTO it_inc.replaced SELECT number, 1 FROM numbers(1000);
CREATE TABLE it_inc.altered (id UInt64) ENGINE = MergeTree PARTITION BY id % 2 ORDER BY id;
INSERT INTO it_inc.altered SELECT number FROM numbers(100);
CREATE TABLE it_inc.dropped (id UInt64) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_inc.dropped VALUES (1);
CREATE TABLE it_inc.logged (id UInt64) ENGINE = Log;
INSERT INTO it_inc.logged VALUES (1);
CREATE TABLE it_inc.void (id UInt64) ENGINE = MergeTree ORDER BY id;
CREATE TABLE it_inc.agg (k String, n UInt64) ENGINE = SummingMergeTree ORDER BY k;
CREATE MATERIALIZED VIEW it_inc.agg_mv TO it_inc.agg AS SELECT k, sum(n) AS n FROM it_inc.small GROUP BY k;
INSERT INTO it_inc.small VALUES ('b', 20);
SQL
  local dump=(dbdr_ch_src -db=it_inc --only=data -fmt=native --fetch-batch-size=20000 --manifest-checksums)
  "${dump[@]}" --schema-output="$d/full.sql" -o="$d/full.zip"
  "${dump[@]}" -o="$d/other.zip"
  # Nothing changed at all, and then a little.
  "${dump[@]}" -o="$d/none.zip" --base="$d/full.zip.manifest.json" 2>&1 | tee "$d/none.log" >/dev/null
  expect_eq "ch-incremental (rows held when nothing changed)" "db it_inc/increment.json it_inc/logged.native" \
    "db $(python3 -c 'import sys, zipfile; print(" ".join(sorted(zipfile.ZipFile(sys.argv[1]).namelist())))' "$d/none.zip")"
  ch_multi $IT_NAME-ch-src <<'SQL'
INSERT INTO it_inc.big SELECT toDate('2026-11-01'), number, randomPrintableASCII(100) FROM numbers(1000);
ALTER TABLE it_inc.small DELETE WHERE n = 3 SETTINGS mutations_sync = 2;
INSERT INTO it_inc.small VALUES ('it''s', 10), ('d', 4);
INSERT INTO it_inc.replaced VALUES (4, 2), (8, 2);
SQL
  "${dump[@]}" --schema-output="$d/1.sql" -o="$d/1.zip" --base="$d/full.zip.manifest.json"
  inc_size "$d/1.zip" "$d/full.zip" "ch-incremental (little changed)"
  ch_multi $IT_NAME-ch-src <<'SQL'
ALTER TABLE it_inc.big DROP PARTITION 202603;
ALTER TABLE it_inc.big UPDATE v = 'updated' WHERE day = '2026-04-15' AND id < 5000 SETTINGS mutations_sync = 2;
INSERT INTO it_inc.big VALUES ('2026-11-02', 5, 'late');
ALTER TABLE it_inc.altered ADD COLUMN extra String DEFAULT 'x';
INSERT INTO it_inc.altered VALUES (1000, 'y');
DROP TABLE it_inc.dropped SYNC;
CREATE TABLE it_inc.fresh (id UInt64) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_inc.fresh SELECT number FROM numbers(10);
INSERT INTO it_inc.logged VALUES (2);
OPTIMIZE TABLE it_inc.replaced FINAL;
SQL
  local enc=(--encrypt-to="$k/pub/backup.pub") key=(--decrypt-key="$k/backup.key")
  "${dump[@]}" --schema-output="$d/2.sql" -o="$d/2.zip" --base="$d/1.zip.manifest.json"
  expect_eq "ch-incremental (what the second increment holds of the large table)" "202604 202611, gone 202603" "$(python3 -c 'import json, sys, zipfile
t = [t for t in json.load(zipfile.ZipFile(sys.argv[1]).open("it_inc/increment.json"))["tables"] if t["name"] == "big"][0]
print(" ".join(t.get("replaced", [])) + ", gone " + " ".join(t.get("gone", [])))' "$d/2.zip")"
  local want; want="$(inc_ch_totals $IT_NAME-ch-src)"
  inc_refusals ch-incremental restore_ch_dst "$d"
  expect_eq "ch-incremental (the refusals changed nothing)" 0 "$(ch_q $IT_NAME-ch-dst "SELECT count() FROM system.databases WHERE name = 'it_inc'")"

  local chain=(-s="$d/2.sql" -d="$d/full.zip" --increment="$d/1.zip" --increment="$d/2.zip")
  rc_is "ch-incremental (dry run)" 0 "dry run passed" restore_ch_dst "${chain[@]}" --dry-run
  restore_ch_dst "${chain[@]}"
  compare "ch-incremental (full and two increments)" "$want" "$(inc_ch_totals $IT_NAME-ch-dst)"
  rc_is "ch-incremental (verify)" 0 "checksum as recorded" verify_ "$d/2.zip.manifest.json" -un=default -pn="$CH_DST_TCP" --tls=disable
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_inc SYNC"
  # The state in the middle of the chain can be restored too.
  restore_ch_dst -s="$d/1.sql" -d="$d/full.zip" --increment="$d/1.zip"
  rc_is "ch-incremental (verify, first increment)" 0 "checksum as recorded" verify_ "$d/1.zip.manifest.json" -un=default -pn="$CH_DST_TCP" --tls=disable
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_inc SYNC"

  # A view that only the destination has would run on every load.
  ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_inc SYNC"
  restore_ch_dst -s="$d/2.sql"
  ch_q $IT_NAME-ch-dst "CREATE MATERIALIZED VIEW it_inc.own ENGINE = MergeTree ORDER BY id AS SELECT id FROM it_inc.big"
  rc_is "ch-incremental (a view that would count twice)" 4 "count the replaced rows twice" restore_ch_dst "${chain[@]:1}"
  expect_eq "ch-incremental (no row was loaded)" 0 "$(ch_q $IT_NAME-ch-dst "SELECT sum(total_rows) FROM system.tables WHERE database = 'it_inc'")"
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_inc SYNC"
  rc_is "ch-incremental (--rebuild-mv-data)" 2 "do not go together" "${dump[@]}" --rebuild-mv-data -o="$d/x.zip" --base="$d/2.zip.manifest.json"

  # Encrypted, in a bucket, an increment that is killed and resumed, and
  # a restore that is killed between two layers of one table.
  local st="$WORK/res.state"; rm -f "$st"
  "${dump[@]}" "${enc[@]}" --schema-output=$b/i/f.sql -o=$b/i/f.zip
  ch_q $IT_NAME-ch-src "INSERT INTO it_inc.big SELECT toDate('2026-05-01') + INTERVAL number % 5 MONTH, number, randomPrintableASCII(100) FROM numbers(50000)"
  ch_q $IT_NAME-ch-src "INSERT INTO it_inc.plain SELECT number, randomPrintableASCII(100) FROM numbers(100000)"
  local cmd=("$WORK/dbdr" -un=default -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable -db=it_inc --only=data -fmt=native
    --fetch-batch-size=20000 "${enc[@]}" --schema-output="$d/r.sql" -o="$d/r.zip" --resume="$st")
  "$WORK/s3tool" get backups i/f.zip.manifest.json >"$d/f.manifest.json"
  res_kill "ch-incremental (resumed)" KILL "$st" "'it_inc/big' in s['finished_tables']" "${cmd[@]}" --base="$d/f.manifest.json" --max-rate=9MB
  rc_is "ch-incremental (resumed on another base)" 4 "started differently" "${cmd[@]}" --base="$d/2.zip.manifest.json"
  "${cmd[@]}" --base="$d/f.manifest.json" 2>&1 | tee "$d/r.log"
  ! grep -q "it_inc.big: range" "$d/r.log" || { echo "FAIL ch-incremental: a finished table was read again" >&2; return 1; }
  ! grep -q "CREATE\|UInt64" "$d/r.zip.manifest.json" || { echo "FAIL ch-incremental: a definition is in the manifest" >&2; return 1; }
  cmd=("$WORK/dbdr" restore -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable --resume="$st"
    -s="$d/r.sql.enc" -d=$b/i/f.zip.enc --increment="$d/r.zip.enc" "${key[@]}")
  res_kill "ch-incremental (restore resumed)" KILL "$st" "s.get('current') == 'it_inc/big'" "${cmd[@]}" --max-rate=8MB
  "${cmd[@]}"
  compare "ch-incremental (encrypted, resumed)" "$(inc_ch_totals $IT_NAME-ch-src)" "$(inc_ch_totals $IT_NAME-ch-dst)"

  # Logins with no more than the book tells to grant.
  local lim=("$WORK/dbdr" -un=it_inc_lim -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable -db=it_inc --only=data -fmt=native)
  ch_q $IT_NAME-ch-src "DROP USER IF EXISTS it_inc_lim"
  ch_q $IT_NAME-ch-src "CREATE USER it_inc_lim IDENTIFIED BY '$PASSWORD'"
  ch_q $IT_NAME-ch-src "GRANT SELECT ON it_inc.* TO it_inc_lim"
  "${lim[@]}" -o="$d/l0.zip"
  rc_is "ch-incremental (a login that may not read system.parts)" 0 "GRANT SELECT ON system.parts" "${lim[@]}" -o="$d/l1.zip" --base="$d/l0.zip.manifest.json"
  ch_q $IT_NAME-ch-src "GRANT SELECT ON system.parts TO it_inc_lim"
  "${lim[@]}" --schema-output="$d/l2.sql" -o="$d/l2.zip"
  "${lim[@]}" -o="$d/l3.zip" --base="$d/l2.zip.manifest.json"
  inc_size "$d/l3.zip" "$d/l2.zip" "ch-incremental (a login that may)"
  ch_q $IT_NAME-ch-src "DROP USER it_inc_lim"
  ch_q $IT_NAME-ch-dst "DROP USER IF EXISTS it_inc_lim"
  ch_q $IT_NAME-ch-dst "CREATE USER it_inc_lim IDENTIFIED BY '$PASSWORD'"
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_inc SYNC"
  ch_q $IT_NAME-ch-dst "GRANT CREATE DATABASE, CREATE TABLE, CREATE VIEW, DROP VIEW, INSERT, SELECT, TRUNCATE ON it_inc.* TO it_inc_lim"
  local lr=("$WORK/dbdr" restore -un=it_inc_lim -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable "${chain[@]}")
  rc_is "ch-incremental (dry run without ALTER DELETE)" 4 "lacks ALTER DELETE" "${lr[@]}" --dry-run
  ch_q $IT_NAME-ch-dst "GRANT ALTER DELETE ON it_inc.* TO it_inc_lim"
  "${lr[@]}"
  compare "ch-incremental (by a limited login)" "$want" "$(inc_ch_totals $IT_NAME-ch-dst)"
  ch_q $IT_NAME-ch-dst "DROP USER it_inc_lim"

  # A database the base does not have is dumped in full.
  ch_fresh it_inc2
  ch_q $IT_NAME-ch-src "CREATE TABLE it_inc2.t (id UInt64) ENGINE = MergeTree ORDER BY id"
  ch_q $IT_NAME-ch-src "INSERT INTO it_inc2.t VALUES (7)"
  dbdr_ch_src -db=it_inc,it_inc2 --only=data -fmt=native --schema-output="$d/m.sql" -o="$d/m.zip" --base="$d/2.zip.manifest.json"
  restore_ch_dst -s="$d/m_it_inc2.sql" -d="$d/m_it_inc2.zip"
  expect_eq "ch-incremental (a database new to the chain)" 7 "$(ch_q $IT_NAME-ch-dst "SELECT id FROM it_inc2.t")"
  rc_is "ch-incremental (over its own base)" 4 "written over" "${dump[@]}" -o="$d/2.zip" --base="$d/2.zip.manifest.json"
  for b in it_inc it_inc2; do ch_q $IT_NAME-ch-src "DROP DATABASE $b SYNC"; ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS $b SYNC"; done
}

inc_pg_totals() { # inc_pg_totals <container>
  local t
  for t in $(pg_q "$1" it_inc "SELECT format('%I.%I', schemaname, tablename) FROM pg_tables WHERE schemaname NOT IN ('pg_catalog', 'information_schema') ORDER BY 1"); do
    echo "$t $(pg_q "$1" it_inc "SELECT count(*), sum(hashtextextended(t::text, 0)::numeric) FROM ONLY $t t")"
  done
}

case_pg-incremental() {
  local d="$WORK/inc" k="$WORK/inc-keys"; rm -rf "$d"; mkdir -p "$d"; enc_keys "$k"
  pg_fresh it_inc
  pg_load $IT_NAME-pg-src it_inc <<'SQL'
CREATE SCHEMA audit;
CREATE TABLE big (id int PRIMARY KEY, v text);
INSERT INTO big SELECT g, md5(g::text) || md5((g + 1)::text) FROM generate_series(1, 100000) g;
CREATE TABLE audit.log (id bigserial PRIMARY KEY, at timestamptz DEFAULT now(), what text);
INSERT INTO audit.log (what) SELECT 'event ' || g FROM generate_series(1, 200) g;
CREATE TABLE parted (day date, n int) PARTITION BY RANGE (day);
CREATE TABLE parted_1 PARTITION OF parted FOR VALUES FROM ('2026-01-01') TO ('2026-07-01');
CREATE TABLE parted_2 PARTITION OF parted FOR VALUES FROM ('2026-07-01') TO ('2027-01-01');
INSERT INTO parted SELECT '2026-01-01'::date + g % 365, g FROM generate_series(1, 2000) g;
CREATE TABLE edited (id int PRIMARY KEY, x float8, ref int REFERENCES big);
INSERT INTO edited SELECT g, g / 3.0, g FROM generate_series(1, 100) g;
CREATE TABLE altered (id int);
INSERT INTO altered SELECT generate_series(1, 10);
CREATE TABLE dropped (id int);
CREATE TABLE void (id int);
INSERT INTO dropped VALUES (1);
SQL
  local dump=(dbdr_pg_src -db=it_inc --only=data -fmt=native --fetch-batch-size=20000)
  "${dump[@]}" -o="$d/bare.zip"
  rc_is "pg-incremental (a base without checksums)" 4 "--manifest-checksums" "${dump[@]}" -o="$d/x.zip" --base="$d/bare.zip.manifest.json"
  "${dump[@]}" --manifest-checksums --schema-output="$d/full.sql" -o="$d/full.zip"
  "${dump[@]}" --manifest-checksums -o="$d/other.zip"
  # VACUUM FULL moves every row and changes none.
  pg_q $IT_NAME-pg-src it_inc "VACUUM FULL big" >/dev/null
  pg_q $IT_NAME-pg-src it_inc "INSERT INTO audit.log (what) VALUES ('one more')" >/dev/null
  pg_q $IT_NAME-pg-src it_inc "INSERT INTO parted VALUES ('2026-08-01', -1)" >/dev/null
  "${dump[@]}" --schema-output="$d/1.sql" -o="$d/1.zip" --base="$d/full.zip.manifest.json"
  inc_size "$d/1.zip" "$d/full.zip" "pg-incremental (little changed)"
  pg_load $IT_NAME-pg-src it_inc <<'SQL'
UPDATE edited SET x = x + 1e-9 WHERE id = 50;
DELETE FROM parted WHERE n = 5;
ALTER TABLE altered ADD COLUMN extra text DEFAULT 'x';
DROP TABLE dropped;
CREATE TABLE fresh (id int);
INSERT INTO fresh VALUES (1), (2);
SELECT nextval('audit.log_id_seq');
SQL
  "${dump[@]}" --schema-output="$d/2.sql" -o="$d/2.zip" --base="$d/1.zip.manifest.json"
  local want seq="SELECT last_value FROM audit.log_id_seq"; want="$(inc_pg_totals $IT_NAME-pg-src)"
  inc_refusals pg-incremental restore_pg_dst "$d"
  expect_eq "pg-incremental (the refusals changed nothing)" 0 "$(pg_q $IT_NAME-pg-dst postgres "SELECT count(*) FROM pg_database WHERE datname = 'it_inc'")"
  local chain=(-s="$d/2.sql" -d="$d/full.zip" --increment="$d/1.zip" --increment="$d/2.zip")
  rc_is "pg-incremental (dry run)" 0 "dry run passed" restore_pg_dst "${chain[@]}" --dry-run
  restore_pg_dst "${chain[@]}" --resume="$WORK/res.state"
  compare "pg-incremental (full and two increments)" "$want" "$(inc_pg_totals $IT_NAME-pg-dst)"
  expect_eq "pg-incremental (sequence)" "$(pg_q $IT_NAME-pg-src it_inc "$seq")" "$(pg_q $IT_NAME-pg-dst it_inc "$seq")"
  rc_is "pg-incremental (verify)" 0 "checksum as recorded" verify_ "$d/2.zip.manifest.json" -un=postgres -pn="$PG_DST" --tls=disable
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_inc" >/dev/null

  # Encrypted: the manifest shows fingerprints under the key only.
  local enc=(--encrypt-to="$k/pub/backup.pub") key=(--decrypt-key="$k/backup.key") fk="$k/fp" other="$k/fp2"
  (umask 077; openssl rand -hex 32 >"$fk"; openssl rand -hex 32 >"$other")
  "${dump[@]}" "${enc[@]}" --manifest-checksums -o="$d/nokey.zip"
  ! grep -q '"fingerprint"' "$d/nokey.zip.manifest.json" || { echo "FAIL pg-incremental: an encrypted dump shows fingerprints made without a key" >&2; return 1; }
  rc_is "pg-incremental (an encrypted base without a key)" 4 "--fingerprint-key" "${dump[@]}" "${enc[@]}" --fingerprint-key="$fk" -o="$d/x.zip" --base="$d/nokey.zip.manifest.json"
  "${dump[@]}" "${enc[@]}" --fingerprint-key="$fk" --manifest-checksums --schema-output="$d/ef.sql" -o="$d/ef.zip"
  pg_q $IT_NAME-pg-src it_inc "DELETE FROM edited WHERE id > 90" >/dev/null
  rc_is "pg-incremental (another key)" 4 "another --fingerprint-key" "${dump[@]}" "${enc[@]}" --fingerprint-key="$other" -o="$d/x.zip" --base="$d/ef.zip.manifest.json"
  rc_is "pg-incremental (no key)" 4 "needs the --fingerprint-key" "${dump[@]}" "${enc[@]}" -o="$d/x.zip" --base="$d/ef.zip.manifest.json"
  "${dump[@]}" "${enc[@]}" --fingerprint-key="$fk" --schema-output="$d/e1.sql" -o="$d/e1.zip" --base="$d/ef.zip.manifest.json"
  inc_size "$d/e1.zip.enc" "$d/ef.zip.enc" "pg-incremental (encrypted, little changed)"
  restore_pg_dst -s="$d/e1.sql.enc" -d="$d/ef.zip.enc" --increment="$d/e1.zip.enc" "${key[@]}"
  compare "pg-incremental (encrypted)" "$(inc_pg_totals $IT_NAME-pg-src)" "$(inc_pg_totals $IT_NAME-pg-dst)"
  rc_is "pg-incremental (encrypted, verify)" 0 "checksum as recorded" verify_ "$d/e1.zip.manifest.json" "${key[@]}" -un=postgres -pn="$PG_DST" --tls=disable
  [ ! -e "$d/x.zip" ] && [ ! -e "$d/x.zip.enc" ] || { echo "FAIL pg-incremental: a refused dump wrote a file" >&2; return 1; }
  pg_done it_inc
}

# Bug 0020: a portable restore must notice that a file of the dump is
# missing, before it changes anything, and must not load a file that is
# not part of the dump.
pmf_totals() { # pmf_totals ch|pg <container> <database>
  local t
  for t in small nothing orders events; do
    if [ "$1" = ch ]; then ch_q "$2" "SELECT '$t', count(), sum(id) FROM $3.$t"
    else pg_q "$2" "$3" "SELECT '$t', count(*), coalesce(sum(id), 0) FROM $t" | tr '|' '\t'; fi
  done
}
pmf_drop() { # pmf_drop ch|pg -- the destination database
  if [ "$1" = ch ]; then ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_pmf SYNC"
  else pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_pmf WITH (FORCE)" >/dev/null; fi
}
pmf_there() { # is the destination database there: 0 or 1
  if [ "$1" = ch ]; then ch_q $IT_NAME-ch-dst "SELECT count() FROM system.databases WHERE name = 'it_pmf'"
  else pg_q $IT_NAME-pg-dst postgres "SELECT count(*) FROM pg_database WHERE datname = 'it_pmf'"; fi
}
pmf_engine() { # pmf_engine ch|pg <other engine's restore function> <restore function> <dump function>
  local eng="$1" other="$2" restore="$3" dump="$4" src=$IT_NAME-$1-src dst=$IT_NAME-$1-dst
  local k="$WORK/pmf-$eng-keys" w="$WORK/pmf-$eng" ext x f l want
  enc_keys "$k"
  want="$(pmf_totals "$eng" "$src" it_pmf)"
  for ext in "" .enc; do
    l="portable-missing-file ($eng${ext:+, encrypted})"
    local key=() to=()
    [ -z "$ext" ] || { key=(--decrypt-key="$k/backup.key"); to=(--encrypt-to="$k/pub/backup.pub"); }
    rm -rf "$w"; mkdir -p "$w/full"
    "$dump" -db=it_pmf --only=data -fmt=portable --fetch-batch-size=1000 --schema-output="$w/full/d.dbschema" -o="$w/full/d.dbdata" ${to[@]+"${to[@]}"}
    local s="d.dbschema$ext" d="d.dbdata$ext"
    [ -f "$w/full/d_orders.dbdata$ext" ] || { echo "FAIL $l: no file for the large table" >&2; ls "$w/full" >&2; return 1; }

    # Each file missing: with and without the schema, the manifest, and in
    # a dry run. Nothing may have been created.
    for f in d_orders.dbdata$ext "$d"; do
      x="$w/x"; rm -rf "$x"; cp -R "$w/full" "$x"; rm "$x/$f"
      pmf_drop "$eng"
      rc_is "$l, no $f, schema" 6 "$f" "$restore" -s="$x/$s" -d="$x/$d" ${key[@]+"${key[@]}"}
      rc_is "$l, no $f" 6 "$f" "$restore" -db=it_pmf -d="$x/$d" ${key[@]+"${key[@]}"}
      rc_is "$l, no $f, dry run" 6 "$f" "$restore" -s="$x/$s" -d="$x/$d" --dry-run ${key[@]+"${key[@]}"}
      mv "$x/d.dbdata.manifest.json" "$w/m.json"
      rc_is "$l, no $f, schema, no manifest" 6 "$f" "$restore" -s="$x/$s" -d="$x/$d" ${key[@]+"${key[@]}"}
      expect_eq "$l (the refused restores created nothing)" 0 "$(pmf_there "$eng")"
      # Nothing says what is missing: it goes on, with a note.
      "$restore" -s="$x/$s" ${key[@]+"${key[@]}"}
      rc_is "$l, no $f, neither" 0 "cannot tell whether every file" "$restore" -db=it_pmf -d="$x/$d" ${key[@]+"${key[@]}"}
    done
    x="$w/x"; rm -rf "$x"; cp -R "$w/full" "$x"; rm "$x/d_orders.dbdata$ext"
    pmf_drop "$eng"
    "$restore" -s="$x/$s" -d="$x/$d" --exclude-table=orders ${key[@]+"${key[@]}"}
    if [ "$eng" = ch ]; then ch_q "$dst" "CREATE TABLE it_pmf.orders (id UInt64) ENGINE = MergeTree ORDER BY id"
    else pg_q "$dst" it_pmf "CREATE TABLE orders (id bigint)" >/dev/null; fi
    compare "$l, the missing table left out" "$(echo "$want" | sed $'s/^orders\t.*/orders\t0\t0/')" "$(pmf_totals "$eng" "$dst" it_pmf)"

    pmf_drop "$eng"
    "$restore" -s="$w/full/$s" -d="$w/full/$d" ${key[@]+"${key[@]}"}
    compare "$l, complete" "$want" "$(pmf_totals "$eng" "$dst" it_pmf)"

    # The data alone, from its own directory: each file once (bug 0024).
    pmf_drop "$eng"
    "$restore" -s="$w/full/$s" ${key[@]+"${key[@]}"}
    (cd "$w/full" && "$restore" -db=it_pmf -d="./$d" ${key[@]+"${key[@]}"})
    compare "$l, from ./" "$want" "$(pmf_totals "$eng" "$dst" it_pmf)"

    # The same path again, with every table in the grouped file: the files
    # of the first dump stay, and are not part of the second.
    "$dump" -db=it_pmf --only=data -fmt=portable --fetch-batch-size=100000 --schema-output="$w/full/d.dbschema" -o="$w/full/d.dbdata" ${to[@]+"${to[@]}"}
    [ -f "$w/full/d_orders.dbdata$ext" ] || { echo "FAIL $l: the leftover file is gone" >&2; return 1; }
    pmf_drop "$eng"
    rc_is "$l, leftover files" 0 "is not part of this dump" "$restore" -s="$w/full/$s" -d="$w/full/$d" ${key[@]+"${key[@]}"}
    compare "$l, leftover files" "$want" "$(pmf_totals "$eng" "$dst" it_pmf)"
    pmf_drop "$eng"
    rm "$w/full/d.dbdata.manifest.json"
    rc_is "$l, leftover files, no manifest" 6 "no manifest to say which" "$restore" -s="$w/full/$s" -d="$w/full/$d" ${key[@]+"${key[@]}"}
  done
  # Into the other engine.
  rc_is "portable-missing-file ($eng, other engine)" 6 "d_orders.dbdata" "$other" -s="$w/x/d.dbschema.enc" -d="$w/x/d.dbdata.enc" --decrypt-key="$k/backup.key"
}
case_portable-missing-file() {
  ch_fresh it_pmf; pg_fresh it_pmf
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_pmf.small (id UInt64) ENGINE = MergeTree ORDER BY id;
CREATE TABLE it_pmf.nothing (id UInt64) ENGINE = MergeTree ORDER BY id;
CREATE TABLE it_pmf.orders (id UInt64) ENGINE = MergeTree ORDER BY id;
CREATE TABLE it_pmf.events (id UInt64) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_pmf.small SELECT number FROM numbers(10);
INSERT INTO it_pmf.orders SELECT number FROM numbers(3000);
INSERT INTO it_pmf.events SELECT number * 7 FROM numbers(3000);
SQL
  pg_load $IT_NAME-pg-src it_pmf <<'SQL'
CREATE TABLE small (id bigint PRIMARY KEY);
CREATE TABLE nothing (id bigint PRIMARY KEY);
CREATE TABLE orders (id bigint PRIMARY KEY);
CREATE TABLE events (id bigint PRIMARY KEY);
INSERT INTO small SELECT generate_series(0, 9);
INSERT INTO orders SELECT generate_series(0, 2999);
INSERT INTO events SELECT 7 * generate_series(0, 2999);
ANALYZE;
SQL
  pmf_engine ch restore_pg_dst restore_ch_dst dbdr_ch_src
  pmf_engine pg restore_ch_dst restore_pg_dst dbdr_pg_src
  ch_q $IT_NAME-ch-src "DROP DATABASE it_pmf SYNC"; pmf_drop ch; pmf_drop pg
}

# Bug 0021: a portable dump names each table with its schema, if one is
# outside public.
SCH_TABLES='audit.t public.t audit.log public."x.y" x.y public."p/q"'
sch_totals() { # sch_totals <container> <database>
  local t
  for t in $SCH_TABLES; do
    echo "$t $(pg_q "$1" "$2" "SELECT count(*), sum(hashtext(t::text)::bigint) FROM $t t")"
  done
}
sch_there() { # is the ClickHouse destination there: 0 or 1
  ch_q $IT_NAME-ch-dst "SELECT count() FROM system.databases WHERE name = 'it_sch'"
}
sch_drop() {
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_sch WITH (FORCE)" >/dev/null
  local db; for db in it_sch it_sch_audit it_sch_public; do ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS $db SYNC"; done
}
case_portable-schemas() {
  local w="$WORK/sch" k="$WORK/sch-keys" t ext size want l files
  enc_keys "$k"; pg_fresh it_sch; sch_drop
  { echo 'CREATE SCHEMA audit; CREATE SCHEMA x;'
    for t in $SCH_TABLES; do
      echo "CREATE TABLE $t (id int PRIMARY KEY, v text);"
      echo "INSERT INTO $t SELECT g, (SELECT string_agg(md5('$t' || g::text || i::text), '') FROM generate_series(1, 30) i) FROM generate_series(1, 3000 + length('$t')) g;"
    done; echo 'ANALYZE;'; } | pg_load $IT_NAME-pg-src it_sch
  want="$(sch_totals $IT_NAME-pg-src it_sch)"

  for ext in "" .enc; do
    local key=() to=()
    [ -z "$ext" ] || { key=(--decrypt-key="$k/backup.key"); to=(--encrypt-to="$k/pub/backup.pub"); }
    for size in 100000 1000; do # all in one file, and each in its own
      l="portable-schemas ($size${ext:+, encrypted})"
      rm -rf "$w"; mkdir -p "$w"; sch_drop
      dbdr_pg_src -db=it_sch --only=data -fmt=portable --fetch-batch-size=$size --schema-output="$w/d.dbschema" -o="$w/d.dbdata" ${to[@]+"${to[@]}"}
      files="$(cd "$w" && ls | grep dbdata | grep -v manifest | tr '\n' ' ')"
      if [ $size = 1000 ]; then
        expect_eq "$l (files)" "d_audit.log.dbdata$ext d_audit.t.dbdata$ext d_public.p%2Fq.dbdata$ext d_public.t.dbdata$ext d_public.x%2Ey.dbdata$ext d_x.y.dbdata$ext " "$files"
      else expect_eq "$l (files)" "d.dbdata$ext " "$files"; fi
      expect_eq "$l (format version)" 3 "$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["format_version"])' "$w/d.dbdata.manifest.json")"
      restore_pg_dst -s="$w/d.dbschema$ext" -d="$w/d.dbdata$ext" ${key[@]+"${key[@]}"}
      compare "$l" "$want" "$(sch_totals $IT_NAME-pg-dst it_sch)"
      rc_is "$l, verify" 0 "" verify_ "$w/d.dbdata.manifest.json" ${key[@]+"${key[@]}"} -un=postgres -pn="$PG_DST" --tls=disable

      # Without the manifest the schema file says it, and without both the names do.
      mv "$w/d.dbdata.manifest.json" "$w/m"
      sch_drop; restore_pg_dst -s="$w/d.dbschema$ext" -d="$w/d.dbdata$ext" ${key[@]+"${key[@]}"}
      compare "$l, no manifest" "$want" "$(sch_totals $IT_NAME-pg-dst it_sch)"
      sch_drop; restore_pg_dst -s="$w/d.dbschema$ext" ${key[@]+"${key[@]}"}
      restore_pg_dst -db=it_sch -d="$w/d.dbdata$ext" ${key[@]+"${key[@]}"}
      # A file of its own is only found by its name if something lists it.
      [ $size = 1000 ] || compare "$l, neither" "$want" "$(sch_totals $IT_NAME-pg-dst it_sch)"
      mv "$w/m" "$w/d.dbdata.manifest.json"

      # Into ClickHouse: two tables t.
      sch_drop
      local ch=(restore_ch_dst -s="$w/d.dbschema$ext" -d="$w/d.dbdata$ext" ${key[@]+"${key[@]}"})
      rc_is "$l, to ClickHouse" 4 "audit.t and public.t would be one table" "${ch[@]}"
      rc_is "$l, to ClickHouse, dry run" 4 "audit.t and public.t would be one table" "${ch[@]}" --dry-run
      expect_eq "$l (the refused restores created nothing)" 0 "$(sch_there)"
      "${ch[@]}" -db=it_sch_audit --include-table='audit.*'
      "${ch[@]}" -db=it_sch_public --include-table='public.*'
      expect_eq "$l, to ClickHouse, audit" "3007 3009" "$(ch_q $IT_NAME-ch-dst "SELECT count() FROM it_sch_audit.t") $(ch_q $IT_NAME-ch-dst "SELECT count() FROM it_sch_audit.log")"
      expect_eq "$l, to ClickHouse, public" "3008 3012 3012" "$(ch_q $IT_NAME-ch-dst "SELECT count() FROM it_sch_public.t") $(ch_q $IT_NAME-ch-dst "SELECT count() FROM it_sch_public.\`x.y\`") $(ch_q $IT_NAME-ch-dst "SELECT count() FROM it_sch_public.\`p/q\`")"
      expect_eq "$l, to ClickHouse, tables" 5 "$(ch_q $IT_NAME-ch-dst "SELECT count() FROM system.tables WHERE database LIKE 'it_sch%'")"
    done
  done

  # Some of the tables.
  sch_drop
  restore_pg_dst -s="$w/d.dbschema.enc" -d="$w/d.dbdata.enc" "${key[@]}" --include-table='audit.*'
  expect_eq "portable-schemas (included)" "3007|3009|" "$(pg_q $IT_NAME-pg-dst it_sch "SELECT (SELECT count(*) FROM audit.t), (SELECT count(*) FROM audit.log), to_regclass('public.t')")"
  sch_drop
  restore_pg_dst -s="$w/d.dbschema.enc" -d="$w/d.dbdata.enc" "${key[@]}" --exclude-table='audit.*'
  expect_eq "portable-schemas (excluded)" "|3008" "$(pg_q $IT_NAME-pg-dst it_sch "SELECT to_regclass('audit.t'), (SELECT count(*) FROM public.t)")"

  # A dump and a restore, each killed between the two tables t.
  local st="$WORK/sch.state" one="len({'it_sch/audit.t', 'it_sch/public.t'} & set(s['finished_tables'])) == 1" cmd
  rm -rf "$w" "$st"*; mkdir -p "$w"; sch_drop
  cmd=("$WORK/dbdr" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable -db=it_sch --only=data -fmt=portable --fetch-batch-size=1000 --schema-output="$w/d.dbschema" -o="$w/d.dbdata" --resume="$st")
  res_kill "portable-schemas (dump resumed)" KILL "$st" "$one" "${cmd[@]}" --max-rate=2MB
  "${cmd[@]}"
  cmd=("$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable -s="$w/d.dbschema" -d="$w/d.dbdata" --resume="$st")
  res_kill "portable-schemas (restore resumed)" KILL "$st" "$one" "${cmd[@]}" --max-rate=2MB
  "${cmd[@]}"
  compare "portable-schemas (dump and restore resumed)" "$want" "$(sch_totals $IT_NAME-pg-dst it_sch)"

  # public alone is dumped as before.
  dbdr_pg_src -db=it_sch --only=data -fmt=portable --include-table=public.t --schema-output="$w/p.dbschema" -o="$w/p.dbdata" --fetch-batch-size=1000
  expect_eq "portable-schemas (public only: version, file)" "1 yes" "$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["format_version"])' "$w/p.dbdata.manifest.json") $([ -f "$w/p_t.dbdata" ] && echo yes)"

  # Dumps by v0.20.2, which left the schema out: each table with a name
  # of its own finds its schema, and two with one name are refused.
  local old="$ROOT/cmd/dbdr/testdata/v0.20.2"
  sch_drop; restore_pg_dst -db=it_sch -s="$old/shop.dbschema" -d="$old/shop.dbdata"
  expect_eq "portable-schemas (dump by v0.20.2)" "5|30|7" "$(pg_q $IT_NAME-pg-dst it_sch 'SELECT (SELECT count(*) FROM audit.log), (SELECT count(*) FROM audit.big), (SELECT count(*) FROM "x.y")')"
  sch_drop
  rc_is "portable-schemas (dump by v0.20.2, one name twice)" 6 "audit.t and public.t" restore_pg_dst -db=it_sch -s="$old/twice.dbschema" -d="$old/twice.dbdata"
  expect_eq "portable-schemas (the refused restore created nothing)" 0 "$(pg_q $IT_NAME-pg-dst postgres "SELECT count(*) FROM pg_database WHERE datname = 'it_sch'")"
  sch_drop; pg_done it_sch
}

# ---- hostile-names (bug 0029): names, comments and values that end a
# quote or a comment line early in a file that does not escape them. The
# victim tables, and a file that psql's \! would make, tell whether any of
# them was run.
# hn_ch_totals <container> <database as an SQL string>: each table by its
# name in hex, with its columns, rows and a checksum.
hn_ch_totals() {
  local q
  q="$(ch_q "$1" "SELECT arrayStringConcat(arraySort(groupArray(concat(
      'SELECT ''', hex(t.name), ''', ''', c.cols, ''', count(), sum(cityHash64(*)) FROM \`', replaceRegexpAll(hex(t.database), '(..)', '\\\\\\\\x\\\\1'), '\`.\`', replaceRegexpAll(hex(t.name), '(..)', '\\\\\\\\x\\\\1'), '\`'))), ' UNION ALL ')
    FROM system.tables t JOIN (SELECT table, arrayStringConcat(groupArray(concat(hex(name), ':', hex(comment))), ',') AS cols FROM (SELECT * FROM system.columns WHERE database = $2 ORDER BY table, position) GROUP BY table) c ON c.table = t.name
    WHERE t.database = $2 FORMAT RawBLOB")"
  ch_q "$1" "SELECT * FROM ($q) ORDER BY 1"
}

case_hostile-names() {
  local w="$WORK/hn" want got db
  rm -rf "$w"; mkdir -p "$w"
  hn_ch_drop() { ch_q $IT_NAME-ch-dst 'DROP DATABASE IF EXISTS it_hn SYNC'; ch_q $IT_NAME-ch-dst 'DROP DATABASE IF EXISTS `it_h\\d\`q` SYNC'; ch_q $IT_NAME-ch-dst 'CREATE OR REPLACE TABLE default.hn_victim ENGINE = Memory AS SELECT 1 AS n'; }
  hn_ch_alive() { expect_eq "hostile-names ($1: a table beside the dump)" 1 "$(ch_q $IT_NAME-ch-dst 'SELECT count() FROM default.hn_victim')"; }
  ch_fresh it_hn; ch_q $IT_NAME-ch-src 'DROP DATABASE IF EXISTS `it_h\\d\`q` SYNC'; hn_ch_drop
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_hn.victim (n Int32) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_hn.victim SELECT number FROM numbers(3);
CREATE TABLE it_hn.`a\\b` (n Int32 COMMENT 'back\\slash \\n quote\' end\\') ENGINE = MergeTree ORDER BY n;
INSERT INTO it_hn.`a\\b` SELECT number FROM numbers(4);
CREATE TABLE it_hn.`x\\y` (n Int32) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_hn.`x\\y` SELECT number FROM numbers(3);
CREATE TABLE it_hn.`x\\\\y` (n Int32) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_hn.`x\\\\y` SELECT number FROM numbers(100);
CREATE TABLE it_hn.`tail\\` (n Int32) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_hn.`tail\\` SELECT number FROM numbers(5);
CREATE TABLE it_hn.`nl\nDROP TABLE default.hn_victim SYNC;--` (n Int32) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_hn.`nl\nDROP TABLE default.hn_victim SYNC;--` SELECT number FROM numbers(6);
CREATE TABLE it_hn.`cr\rDROP TABLE default.hn_victim SYNC;\t\0--` (n Int32) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_hn.`cr\rDROP TABLE default.hn_victim SYNC;\t\0--` SELECT number FROM numbers(7);
CREATE TABLE it_hn.`t (n) VALUES FORMAT x` (n Int32) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_hn.`t (n) VALUES FORMAT x` SELECT number FROM numbers(8);
CREATE TABLE it_hn.`../../up` (n Int32) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_hn.`../../up` SELECT number FROM numbers(9);
CREATE TABLE it_hn.inject (`c\\\`) VALUES (5,5); DROP TABLE default.hn_victim SYNC; --` Int32, `c\`` Int32) ENGINE = MergeTree ORDER BY `c\``;
INSERT INTO it_hn.inject SELECT number, number * 2 FROM numbers(10);
CREATE TABLE it_hn.keys (`v?` String, `a,b` Int32, `k$1` Int32, `c(d` Int32, `{x:Int32}` Int32, `k\\t` Int32, `@p` Int32) ENGINE = MergeTree ORDER BY (`a,b`, `k$1`, `c(d`, `{x:Int32}`, `k\\t`, `@p`);
INSERT INTO it_hn.keys SELECT concat('v$1?', toString(number)), intDiv(number, 100), number % 100, 1, 2, 3, 4 FROM numbers(2500);
CREATE TABLE it_hn.bytes (n Int32, s String) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_hn.bytes VALUES (1, unhex('FF80')), (2, unhex('00')), (3, unhex('C3A9FF00275C6E0A0D')), (4, '\\\'); DROP TABLE default.hn_victim SYNC; --');
CREATE TABLE it_hn.vals (s String, t String) ENGINE = MergeTree ORDER BY (s, t);
INSERT INTO it_hn.vals SELECT concat(['\\\') OR 1=1; DROP TABLE default.hn_victim SYNC; --', '$1 ? {a:b} @x', '\\', '\'', unhex('FF8000')][number % 5 + 1], toString(number)), '$2\\' FROM numbers(2500);
CREATE DATABASE `it_h\\d\`q`;
CREATE TABLE `it_h\\d\`q`.`n\xff\x80` (`c\xfe` Int32) ENGINE = MergeTree ORDER BY `c\xfe`;
INSERT INTO `it_h\\d\`q`.`n\xff\x80` SELECT number FROM numbers(11);
SQL
  local n=0
  for db in it_hn 'it_h\d`q'; do
    n=$((n + 1))
    local lit; lit="'$(printf '%s' "$db" | sed 's/\\/\\\\/g')'"
    want="$(hn_ch_totals $IT_NAME-ch-src "$lit")"
    dbdr_ch_src -db="$db" --split-insert-size=1000 --fetch-batch-size=1000 -o="$w/$n.sql"
    hn_ch_drop
    ch_multi $IT_NAME-ch-dst < "$w/$n.sql"
    compare "hostile-names (ClickHouse, SQL, database $n)" "$want" "$(hn_ch_totals $IT_NAME-ch-dst "$lit")"
    hn_ch_alive "SQL"

    dbdr_ch_src -db="$db" --only=schema -o="$w/$n.schema.sql"
    dbdr_ch_src -db="$db" --only=data -fmt=native --fetch-batch-size=1000 -o="$w/$n.zip"
    hn_ch_drop
    restore_ch_dst -db="$db" -s="$w/$n.schema.sql" -d="$w/$n.zip" --dry-run
    restore_ch_dst -db="$db" -s="$w/$n.schema.sql" -d="$w/$n.zip"
    compare "hostile-names (ClickHouse, native, database $n)" "$want" "$(hn_ch_totals $IT_NAME-ch-dst "$lit")"
    hn_ch_alive "native"
    # The schema by clickhouse-client, the rows by dbdr.
    hn_ch_drop
    ch_multi $IT_NAME-ch-dst < "$w/$n.schema.sql"
    restore_ch_dst -db="$db" -d="$w/$n.zip"
    compare "hostile-names (ClickHouse, schema by clickhouse-client, database $n)" "$want" "$(hn_ch_totals $IT_NAME-ch-dst "$lit")"
    hn_ch_alive "schema"
  done
  rc_is "hostile-names (portable, a name that is not UTF-8)" 4 "not UTF-8" dbdr_ch_src -db='it_h\d`q' --only=schema -fmt=portable -o="$w/no.dbschema"

  want="$(hn_ch_totals $IT_NAME-ch-src "'it_hn'")"
  dbdr_ch_src -db=it_hn --only=schema -fmt=portable -o="$w/p.dbschema"
  dbdr_ch_src -db=it_hn --only=data -fmt=portable --fetch-batch-size=1000 -o="$w/p.dbdata"
  hn_ch_drop
  restore_ch_dst -s="$w/p.dbschema" -d="$w/p.dbdata" --dry-run
  restore_ch_dst -s="$w/p.dbschema" -d="$w/p.dbdata"
  # Comments carry dbdr's origin mark after a portable restore: rows only.
  hn_rows() { cut -f1,3-; }
  compare "hostile-names (ClickHouse, portable)" "$(echo "$want" | hn_rows)" "$(hn_ch_totals $IT_NAME-ch-dst "'it_hn'" | hn_rows)"
  hn_ch_alive "portable"
  # A table with another column: refused before any row, and by --dry-run.
  ch_q $IT_NAME-ch-dst 'TRUNCATE TABLE it_hn.inject'; ch_q $IT_NAME-ch-dst 'ALTER TABLE it_hn.inject ADD COLUMN extra Int32'
  rc_is "hostile-names (portable, other columns, dry run)" 4 "extra" restore_ch_dst -db=it_hn -d="$w/p.dbdata" --include-table=inject --dry-run
  rc_is "hostile-names (portable, other columns)" 4 "extra" restore_ch_dst -db=it_hn -d="$w/p.dbdata" --include-table=inject
  expect_eq "hostile-names (portable, other columns: no row)" 0 "$(ch_q $IT_NAME-ch-dst 'SELECT count() FROM it_hn.inject')"

  # ---- PostgreSQL. Both servers read a backslash in a plain string as an
  # escape, which a schema file must not depend on.
  for side in src dst; do pg_q $IT_NAME-pg-$side postgres 'ALTER ROLE postgres SET standard_conforming_strings = off; ALTER ROLE postgres SET escape_string_warning = off' >/dev/null; done
  pg_fresh it_hn
  pg_load $IT_NAME-pg-src it_hn <<'SQL'
SET standard_conforming_strings = on;
CREATE TABLE victim (n int);
INSERT INTO victim SELECT generate_series(1, 3);
CREATE TABLE "a\b" (n int, "c\" text DEFAULT 'd\''; DROP TABLE victim; --');
INSERT INTO "a\b" (n) SELECT generate_series(1, 4);
CREATE TABLE "q""; DROP TABLE victim; --" ("k""\" int PRIMARY KEY);
INSERT INTO "q""; DROP TABLE victim; --" SELECT generate_series(1, 5);
CREATE TABLE "nl
\! touch /tmp/hn_canary
DROP TABLE public.victim;--" (n int);
INSERT INTO "nl
\! touch /tmp/hn_canary
DROP TABLE public.victim;--" SELECT generate_series(1, 6);
CREATE SCHEMA "x.y";
CREATE TABLE "x.y"."../../z.t" (n int);
INSERT INTO "x.y"."../../z.t" SELECT generate_series(1, 7);
CREATE TYPE "e\'" AS ENUM ('a\', 'b''; DROP TABLE victim; --');
CREATE TABLE en (e "e\'");
INSERT INTO en VALUES ('a\'), ('b''; DROP TABLE victim; --');
DO $$ BEGIN
  EXECUTE format('CREATE TABLE %I (n int)', 'cr' || chr(13) || 'DROP TABLE public.victim;--');
  EXECUTE format('INSERT INTO %I VALUES (8)', 'cr' || chr(13) || 'DROP TABLE public.victim;--');
END $$;
SQL
  hn_pg_totals() {
    pg_q "$1" it_hn "SET search_path = public; SELECT encode(convert_to(n.nspname || '.' || c.relname, 'UTF8'), 'hex'), md5((SELECT string_agg(a.attname || a.atttypid::regtype || coalesce(pg_get_expr(d.adbin, d.adrelid), ''), ',' ORDER BY a.attnum) FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum WHERE a.attrelid = c.oid AND a.attnum > 0)),
        md5(query_to_xml(format('SELECT * FROM %I.%I ORDER BY 1', n.nspname, c.relname), true, false, '')::text)
      FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'r' AND n.nspname IN ('public', 'x.y') ORDER BY 1"
  }
  hn_pg_drop() { pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_hn WITH (FORCE)" >/dev/null; docker exec $IT_NAME-pg-dst rm -f /tmp/hn_canary; }
  want="$(hn_pg_totals $IT_NAME-pg-src)"
  dbdr_pg_src -db=it_hn --only=schema -o="$w/pg.sql"
  dbdr_pg_src -db=it_hn --only=data -fmt=native -o="$w/pg.zip"
  hn_pg_drop
  restore_pg_dst -s="$w/pg.sql" -d="$w/pg.zip" --dry-run
  restore_pg_dst -s="$w/pg.sql" -d="$w/pg.zip"
  compare "hostile-names (Postgres, native)" "$want" "$(hn_pg_totals $IT_NAME-pg-dst)"
  hn_pg_drop
  # psql stays in the database it is in, so that one is made first.
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_hn" >/dev/null
  grep -v '^CREATE DATABASE ' "$w/pg.sql" | pg_load $IT_NAME-pg-dst it_hn
  expect_eq "hostile-names (Postgres, psql ran nothing else)" none "$(docker exec $IT_NAME-pg-dst sh -c 'ls /tmp/hn_canary 2>/dev/null || echo none')"
  restore_pg_dst -db=it_hn -d="$w/pg.zip"
  compare "hostile-names (Postgres, schema by psql)" "$want" "$(hn_pg_totals $IT_NAME-pg-dst)"

  dbdr_pg_src -db=it_hn --only=schema -fmt=portable -o="$w/pg.dbschema"
  dbdr_pg_src -db=it_hn --only=data -fmt=portable -o="$w/pg.dbdata"
  hn_pg_drop
  restore_pg_dst -s="$w/pg.dbschema" -d="$w/pg.dbdata"
  hn_pg_counts() {
    pg_q "$1" it_hn "SELECT encode(convert_to(n.nspname || '.' || c.relname, 'UTF8'), 'hex'), (xpath('/row/c/text()', query_to_xml(format('SELECT count(*) AS c FROM %I.%I', n.nspname, c.relname), false, true, '')))[1]
      FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind = 'r' AND n.nspname IN ('public', 'x.y') ORDER BY 1"
  }
  compare "hostile-names (Postgres, portable)" "$(hn_pg_counts $IT_NAME-pg-src)" "$(hn_pg_counts $IT_NAME-pg-dst)"

  # A "/" in a database's name must not lead to another directory.
  ch_q $IT_NAME-ch-src 'CREATE DATABASE IF NOT EXISTS `../b`'; ch_q $IT_NAME-ch-src 'CREATE TABLE `../b`.t (n Int32, m UInt64 MATERIALIZED rand64()) ENGINE = MergeTree ORDER BY n AS SELECT 1 AS n'
  dbdr_ch_src -db='../b' --only=data -fmt=native --schema-output="$w/slash.sql" -o="$w/slash.zip"
  expect_eq "hostile-names (a database with a slash, native)" "..%2Fb/t.native ..%2Fb/columns.json" "$(unzip -Z1 "$w/slash.zip" | paste -sd' ' -)"
  restore_ch_dst -s="$w/slash.sql" -d="$w/slash.zip"
  expect_eq "hostile-names (a database with a slash, rows)" "$(ch_q $IT_NAME-ch-src 'SELECT n, m FROM `../b`.t')" "$(ch_q $IT_NAME-ch-dst 'SELECT n, m FROM `../b`.t')"
  ch_q $IT_NAME-ch-dst 'DROP DATABASE `../b` SYNC'

  mkdir "$w/many"; dbdr_ch_src -db='it_hn,../b' --only=schema -o="$w/many/d.sql"
  expect_eq "hostile-names (a database with a slash, file names)" "d_..%2Fb.sql d_it_hn.sql" "$(cd "$w/many" && ls *.sql | paste -sd' ' -)"
  ch_q $IT_NAME-ch-src 'DROP DATABASE `../b` SYNC'

  for side in src dst; do pg_q $IT_NAME-pg-$side postgres 'ALTER ROLE postgres RESET standard_conforming_strings; ALTER ROLE postgres RESET escape_string_warning' >/dev/null; done
  ch_q $IT_NAME-ch-src 'DROP DATABASE `it_h\\d\`q` SYNC'; ch_q $IT_NAME-ch-src 'DROP DATABASE it_hn SYNC'
  hn_ch_drop; ch_q $IT_NAME-ch-dst 'DROP TABLE default.hn_victim'; pg_done it_hn
}

# The columns of a table of it_val as JSON, one row a line: PostgreSQL and
# ClickHouse write the same, so a line is compared as it is.
val_pg() { # val_pg <container> <database> <table> <column>...
  local c="$1" db="$2" t="$3" q="" x; shift 3
  for x in "$@"; do q="$q${q:+ || ' ' || }coalesce(to_json($x)::text, 'null')"; done
  docker exec -i -e PGOPTIONS="-c DateStyle=ISO -c IntervalStyle=postgres" "$c" psql -X -v ON_ERROR_STOP=1 -U postgres -d "$db" -Atc "SELECT $q FROM $t ORDER BY id"
}
val_ch() { # val_ch <container> <database> <table> <column>...
  local c="$1" db="$2" t="$3" q="" x; shift 3
  for x in "$@"; do q="$q${q:+, ' ', }ifNull(replaceAll(toJSONString($x), '\\\\/', '/'), 'null')"; done
  ch_q "$c" "SELECT concat($q, '') FROM $db.$t ORDER BY id FORMAT TSVRaw"
}
val_version() { python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["format_version"])' "$1.manifest.json"; }

# Values that a portable dump changed without a word, or could not load:
# dates outside 1970 to 2106, fractions of a second, arrays of arrays, NULL
# in an array, bytea, numeric, types without a counterpart (bugs 0027 and
# 0028). From each engine into both, in one run and in two.
case_portable-values() {
  local w="$WORK/val" want st="$WORK/val.state" l cmd t
  rm -rf "$w" "$st"*; mkdir -p "$w"
  pg_fresh it_val; ch_fresh it_val it_valc
  pg_load $IT_NAME-pg-src it_val <<'SQL'
SET TimeZone = 'UTC';
CREATE DOMAIN padded AS character(5);
CREATE TYPE mood AS ENUM ('ok', 'bad');
CREATE TABLE near (id int PRIMARY KEY, d date, ts timestamp, tz timestamptz, t3 timestamp(3), dd date[]);
INSERT INTO near VALUES
  (1, '2026-01-02', '2026-01-02 03:04:05.678901', '2026-01-02 03:04:05.678901+05:30', '2026-01-02 03:04:05.678', '{2026-01-01,1960-01-01}'),
  (2, '2200-01-01', '2200-01-01', '2200-01-01', '1960-05-06 01:02:03', '{}'),
  (3, '1700-05-06', '1700-05-06 01:02:03.5', NULL, NULL, '{2200-02-28}');
CREATE TABLE far (id int PRIMARY KEY, d date, dd date[]);
INSERT INTO far VALUES (1, '9999-12-31', '{0001-01-01}'), (2, '1600-05-06', '{}'), (3, '0001-01-01', NULL);
CREATE TABLE arr (id int PRIMARY KEY, i int[], t text[], m2 int[], m3 text[], n int[], bb bytea[], u uuid[], nn numeric[], jj jsonb[], bo bool[], f real[], i8 bigint[], iv interval[]);
INSERT INTO arr VALUES
  (1, '{1,2}', '{a,"b,c",""}', '{{1,2},{3,4}}', '{{{a},{b}}}', '{1,NULL}', '{"\\x41ff","\\x"}', '{11111111-1111-1111-1111-111111111111}', '{1.50,NULL}', '{"\"x\"","{\"a\": 1.0}"}', '{t,f}', '{1.5}', '{9223372036854775807}', '{"1 day"}'),
  (2, '{}', '{}', '{}', '{}', '{}', '{}', '{}', '{}', '{}', '{}', '{}', '{}', '{}');
CREATE TABLE nul (id int PRIMARY KEY, i int[], t text[]);
INSERT INTO nul VALUES (1, NULL, '{}'), (2, '{1}', NULL), (3, NULL, NULL);
CREATE TABLE oth (id int PRIMARY KEY, b bytea, n numeric, neg numeric(5,-2), tm time, iv interval, r int4range, p point, bi bit(3), pd padded, mo mood, u uuid, ip inet, c5 char(5), n20 numeric(20,0));
INSERT INTO oth VALUES (1, '\x00ff10', 1.50, 12300, '03:04:05.5', '1 day 02:00', '[1,5)', '(1,2)', '101', 'ab', 'ok', '11111111-1111-1111-1111-111111111111', '10.1.0.0/16', 'ab', 18446744073709551615),
  (2, '', 123456789012345678901234567890.123456789, -100, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL);
CREATE TABLE only_pg (id int PRIMARY KEY, d date, ts timestamp, tz timestamptz, n numeric, da date[]);
INSERT INTO only_pg VALUES (1, 'infinity', '-infinity', 'infinity', 'NaN', '{infinity}'), (2, '4713-01-01 BC', '294276-12-31 23:59:59.999999', '0044-03-15 BC', 'Infinity', NULL);
-- For the run that is killed: something to do after the values above.
CREATE TABLE yy AS SELECT g AS id, (SELECT string_agg(md5(g::text || i::text), '') FROM generate_series(1, 30) i) AS v FROM generate_series(1, 2000) g;
ALTER TABLE yy ADD PRIMARY KEY (id);
CREATE TABLE zz AS TABLE yy; ALTER TABLE zz ADD PRIMARY KEY (id);
ANALYZE;
-- The dump must not go by any of these.
ALTER DATABASE it_val SET DateStyle = 'German'; ALTER DATABASE it_val SET IntervalStyle = 'iso_8601';
ALTER DATABASE it_val SET TimeZone = 'America/New_York'; ALTER DATABASE it_val SET bytea_output = 'escape';
SQL
  local pg_all="SELECT string_agg(t.x, E'\n' ORDER BY t.x) FROM ("
  for t in near far arr nul oth only_pg; do pg_all="$pg_all SELECT '$t' || replace(x::text, '+00', '') AS x FROM $t x UNION ALL"; done # a timestamptz comes back as timestamp, in UTC
  pg_all="$pg_all SELECT 'zz' || count(*) || md5(string_agg(v, '' ORDER BY id)) FROM zz) t"
  pg_all="SET TimeZone = 'UTC'; SET DateStyle = 'ISO'; SET IntervalStyle = 'postgres'; SET bytea_output = 'hex'; $pg_all"
  # As ClickHouse has the values. Its driver's text for an inet, the text
  # of a character(n) and the scale of a numeric are PostgreSQL's own.
  local near=("to_char(d, 'YYYY-MM-DD')" "to_char(ts, 'YYYY-MM-DD HH24:MI:SS.US')" "to_char(tz AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.US')" "to_char(t3, 'YYYY-MM-DD HH24:MI:SS.MS')" "dd::text[]")
  local arr=(i t m2 m3 n u "nn::text[]" "jj::text[]" bo f i8) oth=("n::text" "neg::int" "tm::text" "iv::text" "r::text" "p::text" "bi::text" "CASE WHEN pd IS NOT NULL THEN format('%s', pd) END" "mo::text" u "ip::text" "n20::text")
  want="$(pg_q $IT_NAME-pg-src it_val "$pg_all")"

  dbdr_pg_src -db=it_val --only=data -fmt=portable --schema-output="$w/d.dbschema" -o="$w/d.dbdata"
  cmd=("$WORK/dbdr" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable -db=it_val --only=data -fmt=portable --fetch-batch-size=1000 --schema-output="$w/r.dbschema" -o="$w/r.dbdata" --resume="$st")
  res_kill "portable-values (dump resumed)" KILL "$st" "'it_val/public.yy' in s['finished_tables']" "${cmd[@]}" --max-rate=1MB
  "${cmd[@]}"
  for l in d r; do
    expect_eq "portable-values ($l, format version)" 6 "$(val_version "$w/$l.dbdata")"
    pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_val WITH (FORCE)"
    restore_pg_dst -s="$w/$l.dbschema" -d="$w/$l.dbdata"
    compare "portable-values (PostgreSQL to PostgreSQL, $l)" "$want" "$(pg_q $IT_NAME-pg-dst it_val "$pg_all")"
    ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_val SYNC"
    rc_is "portable-values (PostgreSQL to ClickHouse, $l)" 0 'column "i": 2 row(s) had NULL' \
      restore_ch_dst -s="$w/$l.dbschema" -d="$w/$l.dbdata" --exclude-table=public.only_pg
    compare "portable-values (PostgreSQL to ClickHouse, $l, dates)" "$(val_pg $IT_NAME-pg-src it_val near "${near[@]}")" \
      "$(val_ch $IT_NAME-ch-dst it_val near "toString(d)" "toString(ts)" "toString(tz)" "toString(t3)" dd)"
    compare "portable-values (PostgreSQL to ClickHouse, $l, far dates)" "$(val_pg $IT_NAME-pg-src it_val far "to_char(d, 'YYYY-MM-DD')" "coalesce(dd, '{}')")" \
      "$(val_ch $IT_NAME-ch-dst it_val far d dd)"
    compare "portable-values (PostgreSQL to ClickHouse, $l, arrays)" "$(val_pg $IT_NAME-pg-src it_val arr "${arr[@]}")" "$(val_ch $IT_NAME-ch-dst it_val arr i t m2 m3 n u nn jj bo f i8)"
    compare "portable-values (PostgreSQL to ClickHouse, $l, others)" "$(val_pg $IT_NAME-pg-src it_val oth "${oth[@]}")" \
      "$(val_ch $IT_NAME-ch-dst it_val oth n neg tm iv r p bi pd mo u ip "toString(n20)")"
    expect_eq "portable-values (bytea in ClickHouse, $l)" "00FF10  41FF,  |" "$(ch_q $IT_NAME-ch-dst "SELECT arrayStringConcat(groupArray(x), ' ') FROM (SELECT hex(b) AS x FROM it_val.oth ORDER BY id)") $(ch_q $IT_NAME-ch-dst "SELECT arrayStringConcat(arrayMap(x -> hex(x), bb), ',') || '  |' FROM it_val.arr WHERE id = 1")"
    expect_eq "portable-values (NULL arrays are empty in ClickHouse, $l)" "3 0 2" "$(ch_q $IT_NAME-ch-dst "SELECT count(), sum(length(t)), countIf(empty(i)) FROM it_val.nul" | tr '\t' ' ')"
  done

  # What ClickHouse has no value for, and the way out the message names.
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_val SYNC"
  local only=(-s="$w/d.dbschema" --include-table=public.only_pg)
  rc_is "portable-values (infinity into ClickHouse)" 1 'MODIFY COLUMN `d` Nullable(String)' restore_ch_dst "${only[@]}" -d="$w/d.dbdata"
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_val SYNC"
  restore_ch_dst "${only[@]}"
  ch_q $IT_NAME-ch-dst "ALTER TABLE it_val.only_pg MODIFY COLUMN d Nullable(String), MODIFY COLUMN ts Nullable(String), MODIFY COLUMN tz Nullable(String), MODIFY COLUMN da Array(String)"
  restore_ch_dst -db=it_val -d="$w/d.dbdata" --include-table=public.only_pg
  expect_eq "portable-values (as text)" "infinity -infinity infinity NaN ['infinity'] 4713-01-01 BC 294276-12-31 23:59:59.999999 0044-03-15 00:00:00 BC Infinity []" \
    "$(ch_q $IT_NAME-ch-dst "SELECT d, ts, tz, n, da FROM it_val.only_pg ORDER BY id" | tr '\t\n' '  ' | sed 's/ $//')"

  # Into a table that is there: a fraction is cut with a warning, a value
  # that would become another one is refused.
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_val SYNC"; ch_q $IT_NAME-ch-dst "CREATE DATABASE it_val"
  ch_q $IT_NAME-ch-dst "CREATE TABLE it_val.near (id Int32, d Date32, ts DateTime, tz Nullable(DateTime64(6)), t3 Nullable(DateTime64(3)), dd Array(Date32)) ENGINE = MergeTree ORDER BY id"
  rc_is "portable-values (2200 into DateTime)" 1 'holds 2200-01-01 00:00:00, which cannot be loaded as DateTime' restore_ch_dst -db=it_val -d="$w/d.dbdata" --include-table=public.near --append
  pg_q $IT_NAME-pg-src it_val "DELETE FROM near WHERE id > 1; ALTER TABLE near DROP COLUMN dd" >/dev/null
  dbdr_pg_src -db=it_val --only=data -fmt=portable --include-table=public.near --schema-output="$w/n.dbschema" -o="$w/n.dbdata"
  expect_eq "portable-values (no such value, format version)" 1 "$(val_version "$w/n.dbdata")"
  ch_q $IT_NAME-ch-dst "TRUNCATE TABLE it_val.near"
  rc_is "portable-values (a fraction into DateTime)" 0 'column "ts": 1 value(s) had a fraction of a second that DateTime does not hold' restore_ch_dst -db=it_val -d="$w/n.dbdata"
  expect_eq "portable-values (a fraction into DateTime, value)" "2026-01-02 03:04:05" "$(ch_q $IT_NAME-ch-dst "SELECT ts FROM it_val.near")"

  # Arrays that no one type holds.
  pg_q $IT_NAME-pg-src it_val "UPDATE arr SET i = '{{1}}' WHERE id = 2" >/dev/null
  rc_is "portable-values (arrays of 1 and 2 dimensions)" 4 'column "i" has arrays of 1 and of 2 dimensions' dbdr_pg_src -db=it_val --only=data -fmt=portable --schema-output="$w/x.dbschema" -o="$w/x.dbdata"

  # ---- from ClickHouse
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_valc.t (id UInt32, d Date, d32 Date32, dt DateTime, dz DateTime('Asia/Kolkata'), d3 DateTime64(3), d6 Nullable(DateTime64(6, 'UTC')), ad Array(DateTime64(6)), an Array(Nullable(DateTime64(3))), a2 Array(Array(Int32)), ans Array(Nullable(String)), ad32 Array(Date32), e Array(Int32)) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_valc.t VALUES
  (1, '2026-01-02', '1960-05-06', '2026-01-02 03:04:05', '2026-01-02 03:04:05', '2026-01-02 03:04:05.678', '2026-01-02 03:04:05.678901', ['2026-01-02 03:04:05.678901'], ['2026-01-02 03:04:05.678', NULL], [[1, 2], [3, 4]], ['a', NULL], ['1960-01-01'], [7]),
  (2, '2149-06-06', '2299-12-31', '2106-02-07 06:28:15', '2026-01-02 03:04:05', '1910-01-02 03:04:05.678', NULL, ['1910-01-02 03:04:05.678901', '2261-01-02 03:04:05.678901'], [], [], [], [], []);
CREATE TABLE it_valc.nano (id UInt32, d7 DateTime64(7), d8 Array(DateTime64(8)), d9 DateTime64(9)) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_valc.nano VALUES (1, '1910-01-02 03:04:05.1234567', ['2261-01-02 03:04:05.12345678'], '2026-01-02 03:04:05.123456789');
CREATE TABLE it_valc.oth (id UInt32, i6 IPv6, i128 Int128, u256 UInt256, tu Tuple(a Int32, b String), m Map(String, Int32), e Enum8('x' = 1), dec Decimal(40, 10), fs FixedString(3), lc Array(LowCardinality(Nullable(String)))) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_valc.oth VALUES (1, '::ffff:1.2.3.4', -170141183460469231731687303715884105728, 115792089237316195423570985008687907853269984665640564039457584007913129639935, (1, 'z'), {'k': 1}, 'x', 123.4567890123, 'abc', ['q', NULL]);
CREATE TABLE it_valc.late (id UInt32, d DateTime64(3, 'UTC'), d8 DateTime64(8, 'UTC')) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_valc.late SELECT 1, fromUnixTimestamp64Milli(toInt64(253402300799999), 'UTC'), toDateTime64('2299-12-31 23:59:59.12345678', 8, 'UTC');
CREATE TABLE it_valc.zz (id UInt32, v String) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_valc.zz SELECT number, randomPrintableASCII(900) FROM numbers(2000);
CREATE TABLE it_valc.yy ENGINE = MergeTree ORDER BY id AS SELECT * FROM it_valc.zz;
SQL
  val_rows() { # the time zone of dz is not carried, and what has no counterpart is text
    ch_q "$1" "SELECT * REPLACE (toUnixTimestamp(dz) AS dz) FROM it_valc.t ORDER BY id FORMAT JSONEachRow"; ch_q "$1" "SELECT * FROM it_valc.nano FORMAT JSONEachRow"
    ch_q "$1" "SELECT * REPLACE (toString(i128) AS i128, toString(u256) AS u256, toString(tu) AS tu, toString(m) AS m) FROM it_valc.oth FORMAT JSONEachRow"
    ch_q "$1" "SELECT count(), sum(cityHash64(*)) FROM it_valc.zz"
  }
  want="$(val_rows $IT_NAME-ch-src)"
  dbdr_ch_src -db=it_valc --only=data -fmt=portable --schema-output="$w/c.dbschema" -o="$w/c.dbdata"
  cmd=("$WORK/dbdr" -un=default -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable -db=it_valc --only=data -fmt=portable --fetch-batch-size=1000 --schema-output="$w/cr.dbschema" -o="$w/cr.dbdata" --resume="$st")
  res_kill "portable-values (ClickHouse dump resumed)" KILL "$st" "'it_valc/yy' in s['finished_tables']" "${cmd[@]}" --max-rate=1MB
  "${cmd[@]}"
  for l in c cr; do
    expect_eq "portable-values ($l, format version)" 6 "$(val_version "$w/$l.dbdata")"
    ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_valc SYNC"
    restore_ch_dst -s="$w/$l.dbschema" -d="$w/$l.dbdata" --exclude-table=late
    compare "portable-values (ClickHouse to ClickHouse, $l)" "$want" "$(val_rows $IT_NAME-ch-dst)"
    pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_valc WITH (FORCE)"
    rc_is "portable-values (ClickHouse to PostgreSQL, $l)" 0 'column "d9": 1 value(s) had more than the 6 digits' restore_pg_dst -db=it_valc -s="$w/$l.dbschema" -d="$w/$l.dbdata"
    compare "portable-values (ClickHouse to PostgreSQL, $l, dates)" \
      "$(val_ch $IT_NAME-ch-src it_valc t "toString(d)" "toString(d32)" "toString(dt)" "toString(toTimeZone(dz, 'UTC'))" "toString(d3)" "toString(d6)" "arrayMap(x -> toString(x), ad)" "arrayMap(x -> toString(x), an)" a2 ans ad32 e)" \
      "$(val_pg $IT_NAME-pg-dst it_valc t "d::text" "d32::text" "dt::text" "dz::text" "to_char(d3, 'YYYY-MM-DD HH24:MI:SS.MS')" "to_char(d6, 'YYYY-MM-DD HH24:MI:SS.US')" "ad::text[]" "an::text[]" a2 ans "ad32::text[]" e)"
    compare "portable-values (ClickHouse to PostgreSQL, $l, others)" "$(val_ch $IT_NAME-ch-src it_valc oth "toString(i6)" "toString(i128)" "toString(u256)" "toString(tu)" "toString(m)" e "toString(dec)" lc)" \
      "$(val_pg $IT_NAME-pg-dst it_valc oth i6 i128 u256 tu m e "dec::text" lc)"
    expect_eq "portable-values (ClickHouse to PostgreSQL, $l, late)" "9999-12-31 23:59:59.999|2299-12-31 23:59:59.123457|1910-01-02 03:04:05.123456" \
      "$(pg_q $IT_NAME-pg-dst it_valc "SELECT d, (SELECT d8 + '1 microsecond' FROM late), (SELECT d7 FROM nano) FROM late")"
  done
  # Past 2262 dbdr cannot send a DateTime64: it says so, and text holds it.
  rc_is "portable-values (9999 into DateTime64)" 1 'MODIFY COLUMN `d` String' restore_ch_dst -s="$w/c.dbschema" -d="$w/c.dbdata" --include-table=late
  ch_q $IT_NAME-ch-src "INSERT INTO it_valc.t (id, a2) VALUES (3, [[1, 2], [3]])"
  dbdr_ch_src -db=it_valc --only=data -fmt=portable --include-table=t --schema-output="$w/g.dbschema" -o="$w/g.dbdata"
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_valc WITH (FORCE)"
  rc_is "portable-values (arrays of unequal length into PostgreSQL)" 1 'column "a2" holds arrays of unequal length' restore_pg_dst -db=it_valc -s="$w/g.dbschema" -d="$w/g.dbdata"

  # A dump by v0.23.1: all it holds is loaded, and the
  # date that it wrote as 1816-03-29 is 9999-12-31 again.
  local old="$ROOT/cmd/dbdr/testdata/v0.23.1"
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_val WITH (FORCE)"; ch_q $IT_NAME-ch-dst "DROP DATABASE it_val SYNC"
  restore_pg_dst -db=it_val -s="$old/shop.dbschema" -d="$old/shop.dbdata"
  expect_eq "portable-values (dump by v0.23.1 into PostgreSQL)" "1960-05-06|1960-05-06 01:02:03.456789|{2026-01-02}|9999-12-31" "$(pg_q $IT_NAME-pg-dst it_val "SELECT d, ts, a, (SELECT d FROM m WHERE id = 2) FROM m WHERE id = 1")"
  restore_ch_dst -db=it_val -s="$old/shop.dbschema" -d="$old/shop.dbdata"
  expect_eq "portable-values (dump by v0.23.1 into ClickHouse)" "1960-05-06 1960-05-06 01:02:03.456789 ['2026-01-02'] 9999-12-31 2200-01-01 00:00:00.000000" \
    "$(ch_q $IT_NAME-ch-dst "SELECT d, ts, a, (SELECT d FROM it_val.m WHERE id = 2), (SELECT ts FROM it_val.m WHERE id = 2) FROM it_val.m WHERE id = 1" | tr '\t' ' ')"

  if [ -n "${IT_OLD_DBDR:-}" ]; then
    pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_val WITH (FORCE)"
    local prev=("$IT_OLD_DBDR" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable)
    rc_is "portable-values (version 6 with the older dbdr)" 6 "reads versions up to" "${prev[@]}" -s="$w/d.dbschema" -d="$w/d.dbdata"
    expect_eq "portable-values (the refused restore created nothing)" 0 "$(pg_q $IT_NAME-pg-dst postgres "SELECT count(*) FROM pg_database WHERE datname = 'it_val'")"
    "${prev[@]}" -s="$w/n.dbschema" -d="$w/n.dbdata"
    expect_eq "portable-values (version 1 with the older dbdr)" "2026-01-02|2026-01-02 03:04:05.678901" "$(pg_q $IT_NAME-pg-dst it_val "SELECT d, ts FROM near")"
  else echo "skip portable-values (an older dbdr, IT_OLD_DBDR): not given"; fi
  pg_done it_val; pg_done it_valc
  ch_q $IT_NAME-ch-src "DROP DATABASE it_val SYNC"; ch_q $IT_NAME-ch-src "DROP DATABASE it_valc SYNC"
}

# Constraints that the rows of the source break (bug 0028).
case_pg-not-valid() {
  pg_fresh it_nv
  pg_load $IT_NAME-pg-src it_nv <<'SQL'
CREATE DOMAIN pos AS int;
CREATE TABLE plain (id int PRIMARY KEY, v int, p pos, w int CONSTRAINT w_ok CHECK (w > 0));
INSERT INTO plain VALUES (1, -1, -1, 1);
ALTER DOMAIN pos ADD CONSTRAINT pos_ok CHECK (VALUE > 0) NOT VALID;
ALTER TABLE plain ADD CONSTRAINT v_ok CHECK (v > 0) NOT VALID;
CREATE TABLE top (id int, v int) PARTITION BY RANGE (id);
CREATE TABLE part1 PARTITION OF top FOR VALUES FROM (0) TO (10);
CREATE TABLE part2 PARTITION OF top FOR VALUES FROM (10) TO (20);
INSERT INTO top VALUES (1, -1), (11, -1);
ALTER TABLE part1 ADD CONSTRAINT both_ok CHECK (v > 0) NOT VALID;
ALTER TABLE top ADD CONSTRAINT both_ok CHECK (v > 0) NOT VALID;
ALTER TABLE top ADD CONSTRAINT top_ok CHECK (v > 1) NOT VALID;
CREATE TABLE par (id int, v int); CREATE TABLE chi () INHERITS (par); INSERT INTO chi VALUES (1, -1);
ALTER TABLE chi ADD CONSTRAINT inh_ok CHECK (v > 0) NOT VALID; ALTER TABLE par ADD CONSTRAINT inh_ok CHECK (v > 0) NOT VALID;
ANALYZE;
SQL
  local q="SELECT coalesce(nullif(conrelid::regclass::text, '-'), contypid::regtype::text), conname, convalidated, conislocal, coninhcount, pg_get_constraintdef(oid) FROM pg_constraint WHERE connamespace = 'public'::regnamespace AND contype <> 'n' OR conname LIKE '%nn' ORDER BY 1, 2"
  if [ "$(pg_q $IT_NAME-pg-src it_nv "SHOW server_version_num")" -ge 180000 ]; then
    pg_q $IT_NAME-pg-src it_nv "INSERT INTO plain VALUES (2, NULL, 1, 1); ALTER TABLE plain ADD CONSTRAINT v_nn NOT NULL v NOT VALID; ALTER TABLE plain ADD CONSTRAINT id_ne CHECK (id > 5) NOT ENFORCED; ALTER TABLE top ADD CONSTRAINT top_nn NOT NULL v NOT VALID" >/dev/null
  fi
  local fmt rows="SELECT * FROM plain ORDER BY id" want
  want="$(pg_q $IT_NAME-pg-src it_nv "$q"; pg_q $IT_NAME-pg-src it_nv "$rows"; pg_q $IT_NAME-pg-src it_nv "SELECT * FROM top ORDER BY id")"
  dbdr_pg_src -db=it_nv --only=data -fmt=native --schema-output="$WORK/nv.sql" -o="$WORK/nv.zip"
  restore_pg_dst -s="$WORK/nv.sql" -d="$WORK/nv.zip"
  compare "pg-not-valid (rows and constraints)" "$want" "$(pg_q $IT_NAME-pg-dst it_nv "$q"; pg_q $IT_NAME-pg-dst it_nv "$rows"; pg_q $IT_NAME-pg-dst it_nv "SELECT * FROM top ORDER BY id")"
  expect_fail "pg-not-valid (table, a new row)" v_ok pg_q $IT_NAME-pg-dst it_nv "INSERT INTO plain VALUES (9, -5, 1, 1)"
  expect_fail "pg-not-valid (domain, a new row)" pos_ok pg_q $IT_NAME-pg-dst it_nv "INSERT INTO plain VALUES (9, 5, -1, 1)"
  expect_fail "pg-not-valid (partition, a new row)" top_ok pg_q $IT_NAME-pg-dst it_nv "INSERT INTO part2 VALUES (12, 1)"
  pg_done it_nv
}

# The values of MATERIALIZED columns, which the server computed anew at the
# destination (bug 0028).
case_ch-materialized() {
  ch_fresh it_mat
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_mat.t (id UInt32, r UInt64 MATERIALIZED rand64(), at DateTime64(6, 'UTC') MATERIALIZED now64(6), twice UInt32 MATERIALIZED id * 2, al UInt32 ALIAS id + 1, ep UInt32 EPHEMERAL 3) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_mat.t SELECT number FROM numbers(3000);
CREATE TABLE it_mat.plain (id UInt32) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_mat.plain SELECT number FROM numbers(10);
CREATE MATERIALIZED VIEW it_mat.mv (id UInt32, r UInt64 MATERIALIZED rand64()) ENGINE = MergeTree ORDER BY id AS SELECT id FROM it_mat.plain;
INSERT INTO it_mat.plain SELECT number + 10 FROM numbers(10);
SQL
  local q="SELECT (SELECT sum(cityHash64(id, r, at, twice)) FROM it_mat.t), (SELECT count() FROM it_mat.plain), (SELECT sum(cityHash64(id, r)) FROM it_mat.mv)" want
  want="$(ch_q $IT_NAME-ch-src "$q")"

  dbdr_ch_src -db=it_mat --split-insert-size=500 --fetch-batch-size=1000 -o="$WORK/mat.sql"
  dbdr_ch_src -db=it_mat --only=data -fmt=native --fetch-batch-size=1000 --schema-output="$WORK/mats.sql" -o="$WORK/mat.zip"
  expect_eq "ch-materialized (tables with a column list)" "mv t" "$(unzip -p "$WORK/mat.zip" it_mat/columns.json | python3 -c 'import json, sys; print(*sorted(json.load(sys.stdin)["tables"]))')"
  restore_ch_dst -s="$WORK/mats.sql" -d="$WORK/mat.zip"
  compare "ch-materialized (native)" "$want" "$(ch_q $IT_NAME-ch-dst "$q")"
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_mat SYNC"

  # Without the view: a file that is replayed sets it off.
  dbdr_ch_src -db=it_mat --include-table=t --split-insert-size=500 --fetch-batch-size=1000 -o="$WORK/mat-t.sql"
  ch_multi $IT_NAME-ch-dst < "$WORK/mat-t.sql"
  local qt="SELECT count(), sum(cityHash64(id, r, at, twice)) FROM it_mat.t"
  compare "ch-materialized (sql)" "$(ch_q $IT_NAME-ch-src "$qt")" "$(ch_q $IT_NAME-ch-dst "$qt")"
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_mat SYNC"

  rc_is "ch-materialized (portable, what is left out)" 0 "it_mat.t.al: ALIAS column, holds no data, left out" \
    dbdr_ch_src -db=it_mat --only=data -fmt=portable --fetch-batch-size=1000 --include-table=t --schema-output="$WORK/mat.dbschema" -o="$WORK/mat.dbdata"
  restore_ch_dst -s="$WORK/mat.dbschema" -d="$WORK/mat.dbdata"
  compare "ch-materialized (portable)" "$(ch_q $IT_NAME-ch-src "$qt")" "$(ch_q $IT_NAME-ch-dst "$qt")"
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_mat SYNC"

  # A destination that computes the column, or has it not.
  ch_q $IT_NAME-ch-dst "CREATE DATABASE it_mat"
  ch_q $IT_NAME-ch-dst "CREATE TABLE it_mat.t (id UInt32, r UInt64 MATERIALIZED 7, at UInt8 ALIAS 1, more UInt8 MATERIALIZED 9) ENGINE = MergeTree ORDER BY id"
  local out; out="$(restore_ch_dst -db=it_mat -d="$WORK/mat.zip" --include-table=t 2>&1)" || { echo "$out" >&2; return 1; }
  [[ "$out" == *'does not store column(s) "at", "twice" of the archive, left out'* && "$out" == *'no values of the MATERIALIZED column(s) "more"'* ]] || { echo "FAIL ch-materialized (another table): $out" >&2; return 1; }
  expect_eq "ch-materialized (another table)" "$(ch_q $IT_NAME-ch-src "SELECT sum(cityHash64(id, r)) FROM it_mat.t") 9" "$(ch_q $IT_NAME-ch-dst "SELECT sum(cityHash64(id, r)), any(more) FROM it_mat.t" | tr '\t' ' ')"
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_mat SYNC"

  # An archive by v0.23.1, which left the values out.
  local old="$ROOT/cmd/dbdr/testdata/v0.23.1"
  rc_is "ch-materialized (archive by v0.23.1)" 0 'no values of the MATERIALIZED column(s) "m"; the server computed them anew' restore_ch_dst -s="$old/materialized.sql" -d="$old/materialized.zip"
  expect_eq "ch-materialized (archive by v0.23.1, values)" "0 100 1 101 2 102" "$(ch_q $IT_NAME-ch-dst "SELECT id, m FROM it_mat.t ORDER BY id" | tr '\t\n' '  ' | sed 's/ $//')"
  if [ -n "${IT_OLD_DBDR:-}" ]; then
    ch_q $IT_NAME-ch-dst "DROP DATABASE it_mat SYNC"
    "$IT_OLD_DBDR" restore -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -s="$WORK/mats.sql" -d="$WORK/mat.zip"
    expect_eq "ch-materialized (loaded by the older dbdr)" "3000 8997000 3000" "$(ch_q $IT_NAME-ch-dst "SELECT count(), sum(twice), uniqExact(r) FROM it_mat.t" | tr '\t' ' ')"
  else echo "skip ch-materialized (an older dbdr, IT_OLD_DBDR): not given"; fi
  ch_q $IT_NAME-ch-src "DROP DATABASE it_mat SYNC"; ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_mat SYNC"
}

# Bug 0026: the rows of an SQL dump are written by the server, so every
# type comes back as it was. Loaded with dbdr restore and with
# clickhouse-client, by a login in another time zone.
ty_hash() { docker exec -i "$1" clickhouse-client --password "$PASSWORD" --query "SELECT * FROM it_ty.$2 ORDER BY id FORMAT RowBinary" </dev/null | shasum -a 256; }
case_ch-sql-types() {
  ch_fresh it_ty
  # Time is a type of newer servers; 24.8 has Variant, Dynamic and JSON as
  # an experiment.
  local new=1 time=", enable_time_time64_type = 1" exp="SELECT 1"
  [ "$(ch_q $IT_NAME-ch-src "SELECT toUInt32(splitByChar('.', version())[1])")" -ge 25 ] ||
    { new=0; time=""; exp="SET allow_experimental_variant_type = 1, allow_experimental_dynamic_type = 1, allow_experimental_json_type = 1"; }
  # A column of each type; the first expression is row 1, the second row 2.
  local cols="" one="1" two="2" n=0 t a b
  while IFS='~' read -r t a b; do
    [ -n "$t" ] || continue
    if [ $new = 0 ]; then
      [[ "$t" != Time* ]] || continue
      a="${a/01:02:03.004/01:02:03}"; b="${b/3.4028235e38/0.1}"; b="${b/23:59:59.5/23:59:59}"
    fi
    n=$((n + 1)); cols+=", \`c$n\` $t"; one+=", $a"; two+=", $b"
  done <<'TYPES'
Tuple(b Int32, a Int32)~(10, 20)~(-1, 0)
Tuple(`z z` String, `a'b` Int32, `10` Nullable(String))~('x', 1, NULL)~('it\'s', 2, 'y')
Array(Tuple(b Int32, a String))~[(1, 'x'), (2, 'y')]~[]
Map(String, Tuple(b Int32, a Int32))~map('k', (1, 2))~map()
Tuple(b Tuple(d Int32, c Int32), a Int32)~((1, 2), 3)~((4, 5), 6)
Tuple(Int32, String)~(1, 'x')~(2, '')
Nested(b Int32, a String)~[1, 2], ['x', 'y']~[], []
String~unhex('FF00FE41C3')~unhex('00090A0D275C2D2D3B08')
Array(String)~[unhex('FF41'), 'a']~['b;', '-- c']
FixedString(3)~unhex('FF00FE')~'abc'
Map(String, Int32)~map('b', 1, 'a', 2)~map('a', 1, 'a', 2)
Time~'12:34:56'~'-01:02:03'
Time64(3)~'12:34:56.789'~'00:00:00.001'
Date~'2149-06-06'~'1970-01-01'
Date32~'1925-05-06'~'2299-12-31'
DateTime~1767323045~0
DateTime('Europe/Berlin')~1761442200~1761438600
DateTime64(3)~'1925-05-06 01:02:03.004'~'2026-01-02 03:04:05.678'
DateTime64(9, 'America/New_York')~'2026-01-02 03:04:05.123456789'~'1969-12-31 23:59:59.5'
Array(Nullable(DateTime))~[1761442200, NULL]~[]
Int128~'-170141183460469231731687303715884105728'~5
UInt256~'115792089237316195423570985008687907853269984665640564039457584007913129639935'~0
Array(Int128)~[1, -2]~[]
Array(UInt8)~[0, 255]~[]
Decimal(38, 10)~'1234567890123456789012345678.0123456789'~'-0.1'
Decimal(76, 3)~'1.250'~'0'
Float64~nan~0.1
Float32~-inf~3.4028235e38
Bool~true~false
UUID~'12345678-1234-1234-1234-123456789abc'~generateUUIDv4()
IPv4~'1.2.3.4'~'0.0.0.0'
IPv6~'::ffff:1.2.3.4'~'2001:db8::1'
Enum8('JSON' = 1, 'a\'b' = -2)~'JSON'~'a\'b'
LowCardinality(Nullable(String))~NULL~'x'
Nullable(String)~NULL~'NULL'
IntervalDay~INTERVAL 5 DAY~INTERVAL -1 DAY
Point~(1.5, 2.5)~(0, 0)
Polygon~[[(0, 0), (1, 0), (1, 1)]]~[]
SimpleAggregateFunction(max, Int32)~3~4
TYPES
  ch_multi $IT_NAME-ch-src <<SQL
SET max_threads = 4$time;
CREATE TABLE it_ty.t (id Int32$cols, m Int32 MATERIALIZED id * 2, al Int32 ALIAS id * 3) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_ty.t SELECT $one;
INSERT INTO it_ty.t SELECT $two;
CREATE TABLE it_ty.agg (id Int32, s AggregateFunction(sum, Int64), u AggregateFunction(uniq, String)) ENGINE = AggregatingMergeTree ORDER BY id;
INSERT INTO it_ty.agg SELECT number % 3 AS id, sumState(toInt64(number)), uniqState(toString(number)) FROM numbers(50) GROUP BY id;
SQL
  local t want_t want_a load
  want_t="$(ty_hash $IT_NAME-ch-src t)"; want_a="$(ty_hash $IT_NAME-ch-src agg)"
  ch_q $IT_NAME-ch-dst "CREATE USER OR REPLACE it_kolkata IDENTIFIED BY '$PASSWORD' SETTINGS session_timezone = 'Asia/Kolkata', date_time_input_format = 'basic'$time"
  ch_q $IT_NAME-ch-dst "GRANT CURRENT GRANTS ON *.* TO it_kolkata"
  for load in single split; do
    rm -f "$WORK"/ty.sql*
    dbdr_ch_src -db=it_ty -o="$WORK/ty.sql" $([ $load = single ] || echo --split-insert-size=100)
    ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_ty SYNC"
    restore_ch_dst -un=it_kolkata -s="$WORK/ty.sql" 2> "$WORK/ty.log"
    if [ $new = 0 ]; then grep -q "reads some values of an SQL dump as others" "$WORK/ty.log"
    else ! grep warning: "$WORK/ty.log" | grep -v "tls=disable" || return 1; fi
    compare "ch-sql-types ($load, dbdr restore)" "$want_t $want_a" "$(ty_hash $IT_NAME-ch-dst t) $(ty_hash $IT_NAME-ch-dst agg)"
    ch_q $IT_NAME-ch-dst "DROP DATABASE it_ty SYNC"
    docker exec -i $IT_NAME-ch-dst clickhouse-client --user it_kolkata --password "$PASSWORD" --multiquery < "$WORK/ty.sql"
    compare "ch-sql-types ($load, clickhouse-client)" "$want_t $want_a" "$(ty_hash $IT_NAME-ch-dst t) $(ty_hash $IT_NAME-ch-dst agg)"
  done

  # A login whose settings write another text, and one that may not change them.
  local digits=", output_format_float_precision = 2"; [ $new = 1 ] || digits=""
  ch_q $IT_NAME-ch-src "CREATE USER OR REPLACE it_odd IDENTIFIED BY '$PASSWORD' SETTINGS output_format_values_escape_quote_with_quote = 1$digits, interval_output_format = 'kusto'"
  ch_q $IT_NAME-ch-src "CREATE USER OR REPLACE it_ro IDENTIFIED BY '$PASSWORD' SETTINGS readonly = 1"
  ch_q $IT_NAME-ch-src "GRANT SELECT ON it_ty.* TO it_odd, it_ro"
  ch_q $IT_NAME-ch-src "GRANT SELECT ON system.parts TO it_ro"
  dbdr_ch_src -un=it_odd -db=it_ty -o="$WORK/ty-odd.sql" --split-insert-size=100
  compare "ch-sql-types (settings of the login)" "$(grep -v '^-- generated' "$WORK/ty.sql" | shasum)" "$(grep -v '^-- generated' "$WORK/ty-odd.sql" | shasum)"
  rc_is "ch-sql-types (readonly = 1)" 4 "date_time_output_format = 'iso'" dbdr_ch_src -un=it_ro -db=it_ty -o="$WORK/ty-ro.sql"
  rc_is "ch-sql-types (readonly = 1, dry run)" 4 "date_time_output_format = 'iso'" dbdr_ch_src -un=it_ro -db=it_ty -o="$WORK/ty-ro.sql" --dry-run
  dbdr_ch_src -un=it_ro -db=it_ty --include-table=agg -o="$WORK/ty-ro.sql"

  # Types whose values do not say what they are.
  ch_multi $IT_NAME-ch-src <<SQL
$exp;
CREATE TABLE it_ty.v (id Int32, v Variant(Int32, String), d Array(Dynamic), j JSON, \`JSON\` Int32) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_ty.v VALUES (1, 5, [5], '{"a": 1}', 1);
SQL
  rc_is "ch-sql-types (Variant, Dynamic, JSON)" 4 "v (Variant), d (Dynamic), j (JSON). Use --format=native" dbdr_ch_src -db=it_ty -o="$WORK/ty-v.sql"
  [ ! -e "$WORK/ty-v.sql" ] || { echo "FAIL ch-sql-types: the refused dump left a file" >&2; return 1; }
  dbdr_ch_src -db=it_ty --only=schema -o="$WORK/ty-s.sql"
  ! grep -q date_time_input_format "$WORK/ty-s.sql"
}

# Bug 0026: "a.b".c and a."b.c" are two tables, and so are "b/c".t of the
# database it_dot and c.t of it_dot/b.
dot_totals() { pg_q "$1" it_dot 'SELECT count(*), sum(id), min(m::text) FROM "a.b".c UNION ALL SELECT count(*), sum(ref), min(m::text) FROM a."b.c" UNION ALL SELECT count(*), sum(id), min(v) FROM "x%y".t'; }
dot_drop() { local d; for d in it_dot it_dot/b; do pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS \"$d\" WITH (FORCE)" >/dev/null; done; }
case_pg-dotted-names() {
  pg_fresh it_dot '"it_dot/b"'
  pg_load $IT_NAME-pg-src it_dot <<'SQL'
CREATE SCHEMA "a.b"; CREATE SCHEMA a; CREATE SCHEMA "x%y"; CREATE SCHEMA "b/c";
CREATE TYPE "a.b".mood AS ENUM ('x'); CREATE TYPE a."b.mood" AS ENUM ('y');
CREATE FUNCTION "a.b".f() RETURNS int LANGUAGE sql AS 'SELECT 1'; CREATE FUNCTION a."b.f"() RETURNS int LANGUAGE sql AS 'SELECT 2';
CREATE TABLE "a.b".c (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, m "a.b".mood, n int DEFAULT "a.b".f(), pad text DEFAULT repeat('x', 400));
CREATE TABLE a."b.c" (id serial PRIMARY KEY, m a."b.mood", ref int REFERENCES "a.b".c, pad text DEFAULT repeat('y', 400));
CREATE TABLE "x%y".t (id int PRIMARY KEY, v text);
CREATE TABLE "b/c".t (id int PRIMARY KEY);
CREATE VIEW "a.b".v AS SELECT * FROM a."b.c"; CREATE VIEW a."b.v" AS SELECT * FROM "a.b".c;
INSERT INTO "a.b".c (m) SELECT 'x' FROM generate_series(1, 3000);
INSERT INTO a."b.c" (m, ref) SELECT 'y', g FROM generate_series(1, 2500) g;
INSERT INTO "x%y".t SELECT g, 'v' || g FROM generate_series(1, 20) g;
INSERT INTO "b/c".t SELECT generate_series(1, 10);
SQL
  pg_load $IT_NAME-pg-src 'it_dot/b' <<'SQL'
CREATE SCHEMA c; CREATE TABLE c.t (id int PRIMARY KEY); INSERT INTO c.t SELECT generate_series(1, 20);
SQL
  local w="$WORK/dot" want fmt res d s l b
  want="$(dot_totals $IT_NAME-pg-src)"
  for fmt in native portable; do
    s=sql d=zip; [ $fmt = native ] || { s=dbschema; d=dbdata; }
    for res in "" --resume; do
      l="pg-dotted-names ($fmt$res)"
      rm -rf "$w"; mkdir -p "$w"; dot_drop
      dbdr_pg_src -db=it_dot,it_dot/b --only=schema -fmt=$([ $fmt = native ] && echo sql || echo portable) -o="$w/s.$s"
      dbdr_pg_src -db=it_dot,it_dot/b --only=data -fmt=$fmt --fetch-batch-size=1000 --manifest-checksums -o="$w/d.$d" ${res:+$res="$w/st"}
      for b in it_dot it_dot%2Fb; do restore_pg_dst -s="$w/s_$b.$s" -d="$w/d_$b.$d" ${res:+$res="$w/st2"}; done
      compare "$l" "$want" "$(dot_totals $IT_NAME-pg-dst)"
      expect_eq "$l (a slash in the database's name)" "10 20" "$(pg_q $IT_NAME-pg-dst it_dot 'SELECT count(*) FROM "b/c".t') $(pg_q $IT_NAME-pg-dst it_dot/b 'SELECT count(*) FROM c.t')"
      rc_is "$l, verify" 0 "table it_dot.a%2Eb.c: 3000 rows, checksum as recorded" verify_ "$w/d.$d.manifest.json" -un=postgres -pn="$PG_DST" --tls=disable
    done
    [ $fmt = portable ] || expect_eq "pg-dotted-names (sequence)" 3001 "$(pg_q $IT_NAME-pg-dst it_dot "INSERT INTO \"a.b\".c (m) VALUES ('x') RETURNING id" | head -1)"
  done

  # Killed between the two tables, both ways.
  local st="$WORK/dot.state" one="len({'it_dot/a%2Eb.c', 'it_dot/a.b.c'} & set(s['finished_tables'])) == 1" cmd
  rm -rf "$w" "$st"*; mkdir -p "$w"; dot_drop
  cmd=("$WORK/dbdr" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable -db=it_dot --only=data -fmt=native --fetch-batch-size=1000 --schema-output="$w/s.sql" -o="$w/d.zip" --resume="$st")
  res_kill "pg-dotted-names (dump resumed)" KILL "$st" "$one" "${cmd[@]}" --max-rate=256KiB
  "${cmd[@]}"
  cmd=("$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable -s="$w/s.sql" -d="$w/d.zip" --resume="$st")
  res_kill "pg-dotted-names (restore resumed)" KILL "$st" "$one" "${cmd[@]}" --max-rate=256KiB
  "${cmd[@]}"
  compare "pg-dotted-names (dump and restore resumed)" "$want" "$(dot_totals $IT_NAME-pg-dst)"

  # Only an archive with such a name has the later version.
  dbdr_pg_src -db=it_dot --only=data -fmt=native --include-table='b/c.t' -o="$w/n.zip"
  expect_eq "pg-dotted-names (versions)" "5 5 1 1" "$(mt_version "$w/d.zip") $(mt_version "$w/n.zip")"

  # An archive by v0.23.1, whose names are as they were. It is no base for
  # an increment with such a schema.
  local old="$ROOT/cmd/dbdr/testdata/v0.23.1"
  pg_fresh it_dot_old
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_dot_old" >/dev/null
  restore_pg_dst -s="$old/dots.sql" -d="$old/dots.zip"
  rc_is "pg-dotted-names (archive by v0.23.1)" 0 'table it_dot_old.x%25y.t: 7 rows, checksum as recorded' verify_ "$old/dots.zip.manifest.json" -un=postgres -pn="$PG_DST" --tls=disable
  # Its a.b.c can be two tables here: refused, and neither gets a row.
  pg_q $IT_NAME-pg-dst it_dot_old 'TRUNCATE a."b.c", "x%y".t; CREATE SCHEMA "a.b"; CREATE TABLE "a.b".c (LIKE a."b.c")' >/dev/null
  rc_is "pg-dotted-names (archive by v0.23.1, two tables, dry run)" 4 "cannot tell them apart" restore_pg_dst -db=it_dot_old -d="$old/dots.zip" --dry-run
  for b in "" --append; do
    rc_is "pg-dotted-names (archive by v0.23.1, two tables${b:+, $b})" 4 "cannot tell them apart" restore_pg_dst -db=it_dot_old -d="$old/dots.zip" $b
  done
  expect_eq "pg-dotted-names (archive by v0.23.1, two tables, no row)" 0 "$(pg_q $IT_NAME-pg-dst it_dot_old 'SELECT (SELECT count(*) FROM a."b.c") + (SELECT count(*) FROM "a.b".c)')"
  pg_load $IT_NAME-pg-src it_dot_old <<'SQL'
CREATE SCHEMA "a.b"; CREATE TABLE "a.b".c (id int);
SQL
  # Its names do not say where the schema's ends: the server does.
  if [ -n "${IT_OLD_DBDR:-}" ]; then
    pg_q $IT_NAME-pg-src it_dot_old "INSERT INTO \"a.b\".c SELECT generate_series(1, 9)" >/dev/null
    dbdr_pg_src -db=it_dot_old --only=schema -o="$w/old.sql"
    "$IT_OLD_DBDR" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable -db=it_dot_old --only=data -fmt=native -o="$w/old.zip"
    pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_dot_old" >/dev/null
    restore_pg_dst -s="$w/old.sql" -d="$w/old.zip"
    expect_eq "pg-dotted-names (a dot in the schema, archive by the older dbdr)" 9 "$(pg_q $IT_NAME-pg-dst it_dot_old 'SELECT count(*) FROM "a.b".c')"
  else echo "skip pg-dotted-names (an older dbdr, IT_OLD_DBDR): not given"; fi
  rc_is "pg-dotted-names (base by v0.23.1)" 4 "Take a full dump first" dbdr_pg_src -db=it_dot_old --only=data -fmt=native --base="$old/dots.zip.manifest.json" -o="$w/inc.zip"
  dbdr_pg_src -db=it_dot --only=data -fmt=native --manifest-checksums -o="$w/full.zip"
  pg_q $IT_NAME-pg-src it_dot "UPDATE \"a.b\".c SET n = 5 WHERE id = 1" >/dev/null
  dbdr_pg_src -db=it_dot --only=data -fmt=native --manifest-checksums --base="$w/full.zip.manifest.json" -o="$w/inc.zip"
  expect_eq "pg-dotted-names (increment holds)" "it_dot/a%2Eb.c.native" "$(unzip -Z1 "$w/inc.zip" | grep native)"
  dot_drop; restore_pg_dst -s="$w/s.sql" -d="$w/full.zip" --increment="$w/inc.zip"
  expect_eq "pg-dotted-names (increment restored)" "3002" "$(pg_q $IT_NAME-pg-dst it_dot 'SELECT count(*) + max(n) - 3 FROM "a.b".c')"
  dot_drop; pg_done it_dot; pg_done '"it_dot/b"'; pg_done it_dot_old
}

# Bug 0026: a schema dump writes what a database is made of, or says that it
# does not. pg_dump, which knows every kind of object, describes the source
# and the restore in the same words.
full_dump() { docker exec "$1" pg_dump -U postgres --schema-only ${2:+$2 --no-privileges} it_full | grep -v -E '^\\(un)?restrict '; }
# Where each sequence stands, as the sequence itself has it.
full_seqs() {
  docker exec -i "$1" psql -X -q -v ON_ERROR_STOP=1 -U postgres -d it_full -At <<'SQL'
SELECT format('SELECT %L, last_value, is_called FROM %I.%I', relname, relnamespace::regnamespace, relname) FROM pg_class WHERE relkind = 'S' ORDER BY relname
\gexec
SQL
}
case_pg-schema-complete() {
  pg_done it_full it_full_reader it_full_app
  pg_fresh it_full
  pg_roles_fresh it_full_reader it_full_app
  pg_load $IT_NAME-pg-src it_full <<'SQL'
CREATE EXTENSION citext; CREATE EXTENSION btree_gist;
CREATE SCHEMA "odd s.%";
CREATE COLLATION nocase (PROVIDER = icu, LOCALE = 'und-u-ks-level2', DETERMINISTIC = false);
CREATE COLLATION "odd s.%"."C 2" (PROVIDER = libc, LC_COLLATE = 'C', LC_CTYPE = 'POSIX');
CREATE COLLATION rules (PROVIDER = icu, LOCALE = 'und', RULES = '& V << w <<< W');
CREATE DOMAIN dom AS text COLLATE nocase CONSTRAINT dom_not_empty CHECK (VALUE <> '');
CREATE DOMAIN dom2 AS int CONSTRAINT "never null" NOT NULL;
CREATE TYPE pair AS (a int, b text COLLATE "C");
CREATE TYPE mood AS ENUM ('sad', 'ok');
CREATE TABLE names (name text COLLATE nocase UNIQUE, plain text, d dom, c text COLLATE "odd s.%"."C 2");
CREATE TABLE of_pair OF pair (a PRIMARY KEY);
CREATE UNLOGGED TABLE cache (id serial PRIMARY KEY, g int GENERATED ALWAYS AS IDENTITY, v text);
CREATE UNLOGGED TABLE cache2 (id int GENERATED ALWAYS AS IDENTITY);
ALTER SEQUENCE cache2_id_seq SET LOGGED;
CREATE UNLOGGED SEQUENCE quick START 5;
CREATE TABLE booking (id int GENERATED BY DEFAULT AS IDENTITY (SEQUENCE NAME booking_numbers START 1000 INCREMENT 10 MINVALUE 500 MAXVALUE 9000 CACHE 5 CYCLE) PRIMARY KEY,
  room int, during tsrange, EXCLUDE USING gist (room WITH =, during WITH &&),
  CONSTRAINT booking_room_excl2 EXCLUDE USING gist (room WITH =) WHERE (room > 100) DEFERRABLE);
CREATE TABLE down (id bigint GENERATED ALWAYS AS IDENTITY (INCREMENT -1), s smallint GENERATED ALWAYS AS IDENTITY);
-- A unique index that a foreign key uses.
CREATE TABLE parent (id int, code text); CREATE UNIQUE INDEX parent_id ON parent (id); CREATE UNIQUE INDEX parent_code ON parent (code) INCLUDE (id);
CREATE TABLE child (pid int REFERENCES parent (id));
CREATE TABLE serials (a serial, b bigserial, c smallserial);
ALTER SEQUENCE serials_a_seq CACHE 20 INCREMENT 2; ALTER SEQUENCE serials_c_seq MAXVALUE 9;
CREATE TABLE stored (a text, b text COMPRESSION lz4, c text, d int, e bytea, f text COMPRESSION pglz)
  WITH (fillfactor = 70, toast.autovacuum_enabled = false, autovacuum_vacuum_threshold = 99);
ALTER TABLE stored ALTER a SET STORAGE EXTERNAL, ALTER c SET STORAGE MAIN, ALTER d SET STATISTICS 500, ALTER d SET (n_distinct = -0.5, n_distinct_inherited = 7), ALTER e SET STORAGE PLAIN, ALTER f SET STATISTICS 0;
CREATE INDEX stored_expr ON stored (lower(a), d); ALTER INDEX stored_expr ALTER COLUMN 1 SET STATISTICS 300;
CREATE INDEX stored_d ON stored (d) WITH (fillfactor = 60); ALTER TABLE stored CLUSTER ON stored_d;
ALTER TABLE stored REPLICA IDENTITY FULL; ALTER TABLE parent REPLICA IDENTITY NOTHING;
CREATE TABLE ident (id int NOT NULL); CREATE UNIQUE INDEX ident_id ON ident (id); ALTER TABLE ident REPLICA IDENTITY USING INDEX ident_id;
CREATE VIEW v AS SELECT a, d FROM stored; ALTER VIEW v ALTER d SET DEFAULT 42;
CREATE FUNCTION touch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER v_ins INSTEAD OF INSERT ON v FOR EACH ROW EXECUTE FUNCTION touch();
CREATE MATERIALIZED VIEW mv AS SELECT a, d FROM stored; ALTER MATERIALIZED VIEW mv ALTER a SET STORAGE EXTERNAL, ALTER d SET STATISTICS 77;
CREATE TABLE parted (id int NOT NULL, k text COLLATE "C", note text DEFAULT 'x') PARTITION BY RANGE (id);
CREATE TABLE parted_1 PARTITION OF parted FOR VALUES FROM (0) TO (10); CREATE UNLOGGED TABLE parted_2 PARTITION OF parted FOR VALUES FROM (10) TO (20);
ALTER TABLE parted ADD PRIMARY KEY (id); CREATE INDEX parted_k ON parted (k); ALTER TABLE parted_1 ALTER k SET STATISTICS 9;
CREATE TRIGGER parted_t BEFORE INSERT ON parted FOR EACH ROW EXECUTE FUNCTION touch();
-- Bug 0036: a partitioned table and a partition that somebody else owns.
ALTER TABLE parted OWNER TO it_full_app; ALTER TABLE parted_1 OWNER TO it_full_app;
CREATE TABLE base (id int NOT NULL, v text); CREATE TABLE kid (id int NOT NULL, v text, w int) INHERITS (base);
CREATE FUNCTION f(a int, b text DEFAULT 'q') RETURNS int LANGUAGE sql AS 'SELECT 1'; CREATE PROCEDURE p(n int) LANGUAGE sql AS 'SELECT 1';
CREATE AGGREGATE total(int) (SFUNC = int4pl, STYPE = int);
ALTER TABLE parent ENABLE ROW LEVEL SECURITY; CREATE POLICY pol ON parent USING (true);
CREATE TABLE "odd s.%"."T ""x"" on y" ("c on. d" int CONSTRAINT "k on z" CHECK ("c on. d" > 0));
CREATE DOMAIN "odd s.%"."d on e" AS int CONSTRAINT "c on d" CHECK (VALUE > 0);
COMMENT ON TABLE names IS 'it''s; a \ backslash
and a second line -- dbdr:section grants';
COMMENT ON COLUMN names.name IS 'name'; COMMENT ON COLUMN v.d IS 'of a view'; COMMENT ON COLUMN mv.d IS 'of a matview'; COMMENT ON COLUMN pair.b IS 'of a type';
COMMENT ON VIEW v IS 'view'; COMMENT ON MATERIALIZED VIEW mv IS 'matview'; COMMENT ON SEQUENCE quick IS 'seq'; COMMENT ON SEQUENCE booking_numbers IS 'identity seq';
COMMENT ON INDEX stored_d IS 'index'; COMMENT ON INDEX names_name_key IS 'index of a constraint'; COMMENT ON CONSTRAINT booking_room_excl2 ON booking IS 'excl';
COMMENT ON CONSTRAINT dom_not_empty ON DOMAIN dom IS 'domain check'; COMMENT ON CONSTRAINT "c on d" ON DOMAIN "odd s.%"."d on e" IS 'odd domain check';
COMMENT ON CONSTRAINT "k on z" ON "odd s.%"."T ""x"" on y" IS 'odd'; COMMENT ON COLUMN "odd s.%"."T ""x"" on y"."c on. d" IS 'odd column';
COMMENT ON CONSTRAINT child_pid_fkey ON child IS 'fk'; COMMENT ON TRIGGER v_ins ON v IS 'trigger'; COMMENT ON TRIGGER parted_t ON parted_1 IS 'a copy'; COMMENT ON INDEX parted_1_k_idx IS 'a partition''s index';
COMMENT ON POLICY pol ON parent IS 'policy'; COMMENT ON FUNCTION f(int, text) IS 'function'; COMMENT ON PROCEDURE p(int) IS 'procedure'; COMMENT ON AGGREGATE total(int) IS 'aggregate';
COMMENT ON TYPE mood IS 'enum'; COMMENT ON DOMAIN dom IS 'domain'; COMMENT ON SCHEMA "odd s.%" IS 'schema'; COMMENT ON SCHEMA public IS 'ours'; COMMENT ON COLLATION nocase IS 'collation';
COMMENT ON EXTENSION citext IS 'our own words';
GRANT USAGE ON SEQUENCE booking_numbers TO it_full_reader; GRANT SELECT ON names TO it_full_reader;
INSERT INTO names VALUES ('abc', 'x', 'y', 'z'); INSERT INTO cache (v) SELECT 'v' FROM generate_series(1, 5);
INSERT INTO booking (room, during) SELECT g, tsrange(now()::timestamp, NULL) FROM generate_series(1, 3) g;
INSERT INTO parent VALUES (1, 'a'); INSERT INTO child VALUES (1); INSERT INTO parted VALUES (1, 'a'), (11, 'b');
-- Sequences: set back, set forward and not used, used up, never used.
CREATE SEQUENCE seq_restart; SELECT nextval('seq_restart'); ALTER SEQUENCE seq_restart RESTART WITH 101;
CREATE SEQUENCE seq_set START 7; SELECT setval('seq_set', 55, false); CREATE SEQUENCE seq_new START 7;
CREATE SEQUENCE seq_max MAXVALUE 3; SELECT nextval('seq_max') FROM generate_series(1, 3);
SELECT setval('serials_b_seq', 40, false);
CREATE TABLE after_load (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY); INSERT INTO after_load OVERRIDING SYSTEM VALUE SELECT generate_series(1, 100);
ALTER TABLE after_load ALTER id RESTART WITH 101;
COMMENT ON DATABASE it_full IS 'it''s the database';
SQL
  if [ "$(pg_q $IT_NAME-pg-src it_full "SELECT current_setting('server_version_num')::int >= 180000")" = t ]; then
    pg_load $IT_NAME-pg-src it_full <<'SQL'
CREATE TABLE nn (a int CONSTRAINT "a there" NOT NULL, b int NOT NULL NO INHERIT, c int GENERATED ALWAYS AS (a * 2) VIRTUAL);
CREATE TABLE nn_p (a int CONSTRAINT "p there" NOT NULL) PARTITION BY LIST (a); CREATE TABLE nn_p1 PARTITION OF nn_p FOR VALUES IN (1);
SQL
  fi
  local want seqs
  # A catalog this list does not have is a kind of object nobody has decided on.
  expect_eq "pg-schema-complete (every catalog of this server is accounted for)" "" "$(pg_q $IT_NAME-pg-src it_full "SELECT relname FROM pg_class WHERE relnamespace = 'pg_catalog'::regnamespace AND relkind = 'r'" | tr -d '\r' | grep -vxF -f <(cut -d' ' -f1 "$ROOT/internal/dumper/postgres/testdata/catalogs.txt") || true)"
  want="$(full_dump $IT_NAME-pg-src)"; seqs="$(full_seqs $IT_NAME-pg-src)"
  dbdr_pg_src -db=it_full --only=data -fmt=native --strict-schema --schema-output="$WORK/full.sql" -o="$WORK/full.zip"
  restore_pg_dst -s="$WORK/full.sql" -d="$WORK/full.zip"
  compare "pg-schema-complete (pg_dump --schema-only of source and restore)" "$want" "$(full_dump $IT_NAME-pg-dst)"
  compare "pg-schema-complete (where the sequences stand)" "$seqs" "$(full_seqs $IT_NAME-pg-dst)"
  expect_eq "pg-schema-complete (comment on the database)" "it's the database" "$(pg_q $IT_NAME-pg-dst it_full "SELECT shobj_description(oid, 'pg_database') FROM pg_database WHERE datname = 'it_full'")"
  expect_eq "pg-schema-complete (the next row)" 101 "$(pg_q $IT_NAME-pg-dst it_full 'INSERT INTO after_load DEFAULT VALUES RETURNING id' | head -1)"
  expect_fail "pg-schema-complete (UNIQUE ignores case, as at the source)" "names_name_key" pg_q $IT_NAME-pg-dst it_full "INSERT INTO names (name) VALUES ('ABC')"
  expect_fail "pg-schema-complete (EXCLUDE refuses an overlap)" "booking_room_during_excl" pg_q $IT_NAME-pg-dst it_full "INSERT INTO booking (id, room, during) SELECT 1, room, during FROM booking LIMIT 1"

  # A login that is not a superuser, into a database it creates.
  want="$(full_dump $IT_NAME-pg-src --no-owner)"
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_full WITH (FORCE)" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "ALTER ROLE it_full_app CREATEDB" >/dev/null
  "$WORK/dbdr" restore -e=postgres -un=it_full_app -pn="$PG_DST" --tls=disable -s="$WORK/full.sql" -d="$WORK/full.zip" --no-owner --no-privileges
  compare "pg-schema-complete (restored by a login that is not a superuser)" "$want" "$(full_dump $IT_NAME-pg-dst --no-owner)"

  # With drops, over itself, materialized view included (bug 0032).
  dbdr_pg_src -db=it_full --only=schema --add-drop-statement -o="$WORK/fulldrop.sql"
  want="$(full_dump $IT_NAME-pg-src)"
  grep -q '^DROP MATERIALIZED VIEW IF EXISTS "public"."mv" CASCADE;' "$WORK/fulldrop.sql"
  restore_pg_dst -s="$WORK/fulldrop.sql"
  compare "pg-schema-complete (with drops, applied twice)" "$want" "$(full_dump $IT_NAME-pg-dst)"

  # A database that sorts text another way.
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_full WITH (FORCE)" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_full TEMPLATE template0 LOCALE 'C'" >/dev/null
  rc_is "pg-schema-complete (another locale is said)" 0 "Text can sort in another order" restore_pg_dst -s="$WORK/full.sql" -d="$WORK/full.zip"

  # A login that may read the tables and not the sequences.
  pg_q $IT_NAME-pg-src it_full "DO \$\$ DECLARE n text; BEGIN FOREACH n IN ARRAY ARRAY['public', '\"odd s.%\"'] LOOP EXECUTE 'GRANT USAGE ON SCHEMA ' || n || ' TO it_full_app; GRANT SELECT ON ALL TABLES IN SCHEMA ' || n || ' TO it_full_app; GRANT SELECT ON ALL SEQUENCES IN SCHEMA ' || n || ' TO it_full_app'; END LOOP; END \$\$; ALTER TABLE parent DISABLE ROW LEVEL SECURITY; REVOKE SELECT ON SEQUENCE cache_id_seq, seq_set, seq_new FROM it_full_app; GRANT USAGE ON SEQUENCE cache_id_seq TO it_full_app" >/dev/null
  local app=("$WORK/dbdr" -e=postgres -un=it_full_app -pn="$PG_SRC" --tls=disable -db=it_full)
  "${app[@]}" --only=data -fmt=native --schema-output="$WORK/app.sql" -o="$WORK/app.zip" 2>"$WORK/app.err" || { cat "$WORK/app.err" >&2; return 1; }
  grep -qF "or this is a standby) (2): public.seq_new, public.seq_set" "$WORK/app.err" || { echo "FAIL pg-schema-complete: the unread sequences are not named" >&2; cat "$WORK/app.err" >&2; return 1; }
  if grep -q "setval.*seq_set" "$WORK/app.sql" || ! grep -q "setval.*cache_id_seq.*5, true" "$WORK/app.sql"; then
    echo "FAIL pg-schema-complete: setval of a sequence that may not be read" >&2; grep setval "$WORK/app.sql" >&2; return 1
  fi
  echo "ok   pg-schema-complete (sequences that may not be read are named, and have no setval)"
  rc_is "pg-schema-complete (dry run: the same sequences)" 0 "may not read the value of 2 sequence" "${app[@]}" --only=data -fmt=native --schema-output="$WORK/x.sql" -o="$WORK/x.zip" --dry-run
  rc_is "pg-schema-complete (--strict-schema: the same sequences)" 4 "value of a sequence" "${app[@]}" --only=schema --strict-schema -o="$WORK/x.sql"
  pg_done it_full it_full_reader it_full_app
}

# Bug 0026: each kind of object that is not written is named, alone makes
# --strict-schema fail, and no password is among what is said.
case_pg-reported() {
  local c n=0 what sql undo
  pg_done it_rep it_rep_role
  pg_fresh it_rep
  pg_roles_fresh it_rep_role
  docker exec $IT_NAME-pg-src sh -c 'mkdir -p /tmp/it_ts && chown postgres /tmp/it_ts'
  pg_q $IT_NAME-pg-src postgres "DROP TABLESPACE IF EXISTS it_ts" >/dev/null
  pg_q $IT_NAME-pg-src postgres "CREATE TABLESPACE it_ts LOCATION '/tmp/it_ts'" >/dev/null
  pg_q $IT_NAME-pg-src it_rep "CREATE TABLE t (id int); CREATE TABLE x (id int); CREATE VIEW v AS SELECT id FROM t" >/dev/null
  while IFS='|' read -r what sql undo <&3; do
    n=$((n + 1))
    pg_q $IT_NAME-pg-src it_rep "$sql" >/dev/null
    dbdr_pg_src -db=it_rep --only=schema -o="$WORK/rep.sql" 2>"$WORK/rep.err"
    for c in "$WORK/rep.err" "$WORK/rep.sql" "$WORK/rep.sql.manifest.json"; do
      grep -qF -- "$what" "$c" || { echo "FAIL pg-reported: [$what] is not in ${c##*/}" >&2; cat "$WORK/rep.err" >&2; return 1; }
      if grep -q "sesame" "$c"; then echo "FAIL pg-reported: a password is in ${c##*/}" >&2; return 1; fi
    done
    rc_is "pg-reported" 4 "$what" dbdr_pg_src -db=it_rep --only=schema --strict-schema -o="$WORK/strict.sql"
    pg_q $IT_NAME-pg-src it_rep "$undo" >/dev/null
  done 3<<'LIST'
table in a tablespace (1): public.x in it_ts|ALTER TABLE x SET TABLESPACE it_ts|ALTER TABLE x SET TABLESPACE pg_default
index in a tablespace (1): public.x_i in it_ts|CREATE INDEX x_i ON x (id) TABLESPACE it_ts|DROP INDEX x_i
subscription (1): it_sub|CREATE SUBSCRIPTION it_sub CONNECTION 'host=localhost password=sesame' PUBLICATION p WITH (connect = false, slot_name = NONE)|DROP SUBSCRIPTION it_sub
foreign-data wrapper (1): it_fdw|CREATE FOREIGN DATA WRAPPER it_fdw|DROP FOREIGN DATA WRAPPER it_fdw
user mapping (1): server it_srv for it_rep_role|CREATE FOREIGN DATA WRAPPER it_fdw; CREATE SERVER it_srv FOREIGN DATA WRAPPER it_fdw; CREATE USER MAPPING FOR it_rep_role SERVER it_srv OPTIONS (password 'sesame')|DROP FOREIGN DATA WRAPPER it_fdw CASCADE
text search configuration (1): public.it_cfg|CREATE TEXT SEARCH CONFIGURATION it_cfg (COPY = simple)|DROP TEXT SEARCH CONFIGURATION it_cfg
text search dictionary (1): public.it_dict|CREATE TEXT SEARCH DICTIONARY it_dict (TEMPLATE = simple)|DROP TEXT SEARCH DICTIONARY it_dict
text search parser (1): public.it_prs|CREATE TEXT SEARCH PARSER it_prs (START = prsd_start, GETTOKEN = prsd_nexttoken, END = prsd_end, LEXTYPES = prsd_lextype)|DROP TEXT SEARCH PARSER it_prs
text search template (1): public.it_tpl|CREATE TEXT SEARCH TEMPLATE it_tpl (LEXIZE = dsimple_lexize)|DROP TEXT SEARCH TEMPLATE it_tpl
operator class (1): public.it_ops for btree|CREATE OPERATOR CLASS it_ops FOR TYPE int USING btree AS OPERATOR 1 <, FUNCTION 1 btint4cmp(int, int)|DROP OPERATOR FAMILY it_ops USING btree
operator family (1): public.it_fam for hash|CREATE OPERATOR FAMILY it_fam USING hash|DROP OPERATOR FAMILY it_fam USING hash
conversion (1): public.it_conv|CREATE CONVERSION it_conv FOR 'LATIN1' TO 'UTF8' FROM iso8859_1_to_utf8|DROP CONVERSION it_conv
language (1): it_lang|CREATE LANGUAGE it_lang HANDLER plpgsql_call_handler|DROP LANGUAGE it_lang
transform (1): integer for sql|CREATE TRANSFORM FOR int LANGUAGE sql (FROM SQL WITH FUNCTION prsd_lextype(internal))|DROP TRANSFORM FOR int LANGUAGE sql
access method (1): it_heap|CREATE ACCESS METHOD it_heap TYPE TABLE HANDLER heap_tableam_handler|DROP ACCESS METHOD it_heap
setting of the database (2): search_path for role it_rep_role, work_mem|ALTER DATABASE it_rep SET work_mem = '5MB'; ALTER ROLE it_rep_role IN DATABASE it_rep SET search_path = sesame|ALTER DATABASE it_rep RESET ALL; ALTER ROLE it_rep_role IN DATABASE it_rep RESET ALL
property of the database (2): connection limit 5, privileges|ALTER DATABASE it_rep CONNECTION LIMIT 5; GRANT CREATE ON DATABASE it_rep TO it_rep_role|ALTER DATABASE it_rep CONNECTION LIMIT -1
LIST
  expect_eq "pg-reported (kinds)" 17 "$n"
  pg_q $IT_NAME-pg-src postgres "DROP DATABASE it_rep WITH (FORCE)" >/dev/null; pg_q $IT_NAME-pg-src postgres "CREATE DATABASE it_rep OWNER it_rep_role" >/dev/null

  # The owner of the database is named. Every database has one, so that is
  # no failure.
  rc_is "pg-reported (owner of the database)" 0 "owner of the database (1): it_rep_role" dbdr_pg_src -db=it_rep --only=schema --strict-schema -o="$WORK/rep.sql"
  # What belongs to a table that is left out is left out with it.
  pg_q $IT_NAME-pg-src it_rep "CREATE TABLE t (id int); CREATE TABLE x (id int) TABLESPACE it_ts; CREATE RULE r AS ON DELETE TO x DO NOTHING; COMMENT ON TABLE x IS 'gone'" >/dev/null
  dbdr_pg_src -db=it_rep --only=schema --strict-schema --exclude-table=x -o="$WORK/rep.sql"
  expect_eq "pg-reported (a table left out)" 0 "$(grep -c "gone\|it_ts\|rule" "$WORK/rep.sql")"
  pg_done it_rep it_rep_role
  pg_q $IT_NAME-pg-src postgres "DROP TABLESPACE it_ts" >/dev/null
}

# A portable dump of what a portable restore made and someone changed, and
# one loaded into its original schema.
case_portable-again() {
  ch_fresh it_pa it_pa2
  local w="$WORK/pa" q="SELECT *, toTypeName(n), toTypeName(d) FROM it_pa.t ORDER BY id"
  rm -rf "$w"; mkdir -p "$w"
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_pa.t (id Int32, n Int32, a Array(UInt8), d Decimal(9, 2), f Float32) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_pa.t VALUES (1, 7, [1, 2], 1.25, 0.5);
SQL
  dbdr_ch_src -db=it_pa -fmt=portable --only=schema -o="$w/one.dbschema"
  dbdr_ch_src -db=it_pa -fmt=portable --only=data -o="$w/one.dbdata"
  ch_q $IT_NAME-ch-src "DROP DATABASE it_pa SYNC"
  "$WORK/dbdr" restore -un=default -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable -s="$w/one.dbschema" -d="$w/one.dbdata"
  ch_multi $IT_NAME-ch-src <<'SQL'
ALTER TABLE it_pa.t MODIFY COLUMN n Int64, MODIFY COLUMN a Array(UInt32), MODIFY COLUMN d Decimal(18, 6), MODIFY COLUMN f Float64;
INSERT INTO it_pa.t VALUES (2, 5000000000, [70000], 1.234567, 0.1);
SQL
  dbdr_ch_src -db=it_pa -fmt=portable --only=schema -o="$w/two.dbschema"
  dbdr_ch_src -db=it_pa -fmt=portable --only=data -o="$w/two.dbdata"
  restore_ch_dst -s="$w/two.dbschema" -d="$w/two.dbdata"
  compare "portable-again (columns made wider)" "$(ch_q $IT_NAME-ch-src "$q")" "$(ch_q $IT_NAME-ch-dst "$q")"

  q="SELECT *, r FROM it_pa2.t ORDER BY id"
  ch_multi $IT_NAME-ch-src <<'SQL'
CREATE TABLE it_pa2.t (id Int32, r UInt64 MATERIALIZED rand64()) ENGINE = MergeTree ORDER BY id;
INSERT INTO it_pa2.t SELECT number FROM numbers(1000);
SQL
  dbdr_ch_src -db=it_pa2 --only=schema -o="$w/orig.sql"
  dbdr_ch_src -db=it_pa2 -fmt=portable --only=data -o="$w/mat.dbdata"
  restore_ch_dst -s="$w/orig.sql"
  restore_ch_dst -db=it_pa2 -d="$w/mat.dbdata"
  compare "portable-again (into the original schema)" "$(ch_q $IT_NAME-ch-src "$q")" "$(ch_q $IT_NAME-ch-dst "$q")"

  # An older dbdr dumps the rows of an Alias too.
  if [ -z "${IT_OLD_DBDR:-}" ]; then echo "skip portable-again (an older dbdr, IT_OLD_DBDR): not given"; return 0; fi
  ch_fresh it_pa
  ch_multi $IT_NAME-ch-src <<'SQL' || { echo "skip portable-again (Alias): not on this server"; return 0; }
SET allow_experimental_alias_table_engine = 1;
CREATE TABLE it_pa.t (id Int32) ENGINE = MergeTree ORDER BY id;
CREATE TABLE it_pa.ali ENGINE = Alias('t');
INSERT INTO it_pa.t SELECT number FROM numbers(10);
SQL
  "$IT_OLD_DBDR" -un=default -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable -db=it_pa -fmt=portable --only=data -o="$w/ali.dbdata"
  dbdr_ch_src -db=it_pa --only=schema -o="$w/ali.sql"
  restore_ch_dst -s="$w/ali.sql"
  restore_ch_dst -db=it_pa -d="$w/ali.dbdata"
  compare "portable-again (an Alias, archive by v0.23.1)" 10 "$(ch_q $IT_NAME-ch-dst "SELECT count() FROM it_pa.t")"
}

# ---- views on restore (bug 0025). They also run on ClickHouse 24.8.

# vw_config -- what these cases need of the servers: a keeper, for a
# database with the engine Replicated, and the settings that an older
# release wants before it creates some of the objects.
vw_config() {
  local c old
  [ -n "${VW_RELEASE:-}" ] || VW_RELEASE="$(ch_q $IT_NAME-ch-dst "SELECT toUInt32(splitByChar('.', version())[1])")"
  docker exec $IT_NAME-ch-dst test -e /etc/clickhouse-server/config.d/it-keeper.xml && return 0
  old=""; [ "$VW_RELEASE" -ge 25 ] || old="<allow_experimental_refreshable_materialized_view>1</allow_experimental_refreshable_materialized_view><allow_experimental_window_view>1</allow_experimental_window_view><allow_experimental_analyzer>0</allow_experimental_analyzer>"
  for c in $IT_NAME-ch-src $IT_NAME-ch-dst; do
    docker exec -i $c sh -c 'cat > /etc/clickhouse-server/users.d/it-views.xml' <<XML
<clickhouse><profiles><default>$old<allow_experimental_time_series_table>1</allow_experimental_time_series_table><allow_experimental_database_replicated>1</allow_experimental_database_replicated></default></profiles></clickhouse>
XML
    docker exec -i $c sh -c 'cat > /etc/clickhouse-server/config.d/it-keeper.xml' <<'XML'
<clickhouse>
  <keeper_server><tcp_port>9181</tcp_port><server_id>1</server_id>
    <log_storage_path>/var/lib/clickhouse/coordination/log</log_storage_path><snapshot_storage_path>/var/lib/clickhouse/coordination/snapshots</snapshot_storage_path>
    <raft_configuration><server><id>1</id><hostname>localhost</hostname><port>9234</port></server></raft_configuration></keeper_server>
  <zookeeper><node><host>localhost</host><port>9181</port></node></zookeeper>
  <macros><shard>s1</shard><replica>r1</replica></macros>
</clickhouse>
XML
    docker restart $c >/dev/null
    wait_for "$c" ch_q "$c" "SELECT 1"
  done
}
# vw_counts <container> <database> <table>... -- "<rows> <rows> ..."
vw_counts() {
  local c="$1" db="$2" t out=""; shift 2
  for t in "$@"; do out="$out $(ch_q "$c" "SELECT count() FROM $db.$t")"; done
  echo "${out# }"
}
# vw_until <container> <wanted> <query> -- polls until the server says so
vw_until() {
  local got
  for _ in $(seq 1 300); do got="$(ch_q "$1" "$3")"; [ "$got" != "$2" ] || return 0; sleep 0.1; done
  echo "FAIL waiting for [$2] from: $3; the last answer was [$got]" >&2; return 1
}

# Views that write through tables which keep no rows.
case_ch-view-through() {
  vw_config
  local d="$WORK/vt" src=$IT_NAME-ch-src dst=$IT_NAME-ch-dst; rm -rf "$d"; mkdir -p "$d"
  ch_fresh it_vt
  ch_multi $src <<'SQL'
CREATE TABLE it_vt.src (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE TABLE it_vt.t_dist AS it_vt.src;
CREATE TABLE it_vt.t_buf AS it_vt.src;
CREATE TABLE it_vt.t_two AS it_vt.src;
CREATE TABLE it_vt.t_null AS it_vt.src;
CREATE TABLE it_vt.t_chain AS it_vt.src;
CREATE TABLE it_vt.dist AS it_vt.src ENGINE = Distributed('default', 'it_vt', 't_dist');
CREATE TABLE it_vt.buf AS it_vt.src ENGINE = Buffer('it_vt', 't_buf', 1, 1, 1, 1, 1, 1, 1);
CREATE TABLE it_vt.two AS it_vt.src ENGINE = Distributed('default', 'it_vt', 't_two');
CREATE TABLE it_vt.two_buf AS it_vt.src ENGINE = Buffer('it_vt', 'two', 1, 1, 1, 1, 1, 1, 1);
CREATE TABLE it_vt.nul AS it_vt.src ENGINE = Null;
CREATE MATERIALIZED VIEW it_vt.v_dist TO it_vt.dist AS SELECT n FROM it_vt.src;
CREATE MATERIALIZED VIEW it_vt.v_buf TO it_vt.buf AS SELECT n FROM it_vt.src;
CREATE MATERIALIZED VIEW it_vt.v_two TO it_vt.two_buf AS SELECT n FROM it_vt.src;
CREATE MATERIALIZED VIEW it_vt.v_nul TO it_vt.nul AS SELECT n FROM it_vt.src;
CREATE MATERIALIZED VIEW it_vt.v_nul2 TO it_vt.t_null AS SELECT n FROM it_vt.nul;
CREATE MATERIALIZED VIEW it_vt.v_chain TO it_vt.t_chain AS SELECT n FROM it_vt.t_dist;
SQL
  local tables="src t_dist t_buf t_two t_null t_chain" one="1 1 1 1 1 1"
  if [ "$VW_RELEASE" -ge 25 ]; then
    ch_multi $src <<'SQL'
CREATE TABLE it_vt.t_al AS it_vt.src;
CREATE TABLE it_vt.al ENGINE = Alias('t_al');
CREATE MATERIALIZED VIEW it_vt.v_al TO it_vt.al AS SELECT n FROM it_vt.src;
SQL
    tables="$tables t_al"; one="$one 1"
  fi
  vt_settle() { ch_q "$1" "OPTIMIZE TABLE it_vt.two_buf"; ch_q "$1" "OPTIMIZE TABLE it_vt.buf"; ch_q "$1" "SYSTEM FLUSH DISTRIBUTED it_vt.dist"; ch_q "$1" "SYSTEM FLUSH DISTRIBUTED it_vt.two"; }
  ch_q $src "INSERT INTO it_vt.src SELECT number FROM numbers(100)"; vt_settle $src
  ch_q $src "ALTER TABLE it_vt.src DELETE WHERE n < 50 SETTINGS mutations_sync = 2"
  # No broker listens there: an insert that reaches this view fails.
  ch_q $src "CREATE TABLE it_vt.out (n UInt64) ENGINE = Kafka('127.0.0.1:1', 'it', 'it', 'CSV')"
  ch_q $src "CREATE MATERIALIZED VIEW it_vt.v_out TO it_vt.out AS SELECT n FROM it_vt.src"
  local want; want="$(vw_counts $src it_vt $tables)"
  expect_eq "ch-view-through fixture" "50 $(echo "$one" | sed 's/^1 //; s/1/100/g')" "$want"

  dbdr_ch_src -db=it_vt --only=data -fmt=native --schema-output="$d/s.sql" -o="$d/full.zip" 2>"$d/dump.log"
  restore_ch_dst -s="$d/s.sql" -d="$d/full.zip" 2>"$d/r.log"; vt_settle $dst
  expect_eq "ch-view-through (native)" "$want" "$(vw_counts $dst it_vt $tables)"
  echo "ok   ch-view-through (native: every target once)"
  mt_said "ch-view-through" "detached materialized view it_vt.v_two while it_vt.t_two is loaded from the archive (it writes there through it_vt.two_buf, it_vt.two)" "$d/r.log"
  mt_said "ch-view-through" "detached materialized view it_vt.v_out for the load: it writes to it_vt.out, whose engine Kafka does not keep rows on this server; nothing is sent there" "$d/r.log"
  expect_eq "ch-view-through (that view is on again)" 1 "$(ch_q $dst "SELECT count() FROM system.tables WHERE database = 'it_vt' AND name = 'v_out'")"
  ch_q $dst "DROP TABLE it_vt.v_out SYNC"; ch_q $dst "INSERT INTO it_vt.src VALUES (1000)"; vt_settle $dst
  local t one_more=""; for t in $want; do one_more="$one_more $((t + 1))"; done
  expect_eq "ch-view-through (one new row reaches every target once)" "${one_more# }" "$(vw_counts $dst it_vt $tables)"
  echo "ok   ch-view-through (one new row reaches every target once)"

  mt_drop it_vt
  dbdr_ch_src -db=it_vt --rebuild-mv-data -o="$d/r.sql" 2>/dev/null
  ch_multi $dst < "$d/r.sql"; vt_settle $dst
  # t_null and t_chain are filled by their views, from what the run loads.
  expect_eq "ch-view-through (SQL, --rebuild-mv-data)" "50 100 100 100 50 100" "$(vw_counts $dst it_vt src t_dist t_buf t_two t_null t_chain)"
  echo "ok   ch-view-through (SQL, --rebuild-mv-data)"

  if [ "$VW_RELEASE" -ge 25 ]; then
    # An archive of v0.23.1 has the rows of an Alias as well.
    mt_drop it_vt
    mt_zip "$d/full.zip" "$d/old.zip" "e['it_vt/al.native'] = e['it_vt/t_al.native']"
    restore_ch_dst -s="$d/s.sql" -d="$d/old.zip" 2>"$d/old.log"
    mt_said "ch-view-through (an Alias in an old archive)" "it_vt.al: the archive has its rows twice, also as it_vt.t_al; loaded once" "$d/old.log"
    expect_eq "ch-view-through (an Alias in an old archive)" 100 "$(vw_counts $dst it_vt t_al)"
  fi
  mt_drop it_vt; ch_q $src "DROP DATABASE it_vt SYNC"
}

# Views with a schedule of their own. The sources have lost rows since the
# last refresh, so a refresh during the restore shows.
case_ch-view-refresh() {
  vw_config
  local d="$WORK/vr" src=$IT_NAME-ch-src dst=$IT_NAME-ch-dst st="$WORK/vr.state" v pid rc; rm -rf "$d" "$st"; mkdir -p "$d"
  ch_fresh it_vr
  ch_multi $src <<'SQL'
CREATE TABLE it_vr.src (day Date, n UInt64, pad String) ENGINE = MergeTree PARTITION BY day ORDER BY n;
INSERT INTO it_vr.src SELECT toDate('2026-01-01') + number % 2, number, randomPrintableASCII(20) FROM numbers(100);
CREATE TABLE it_vr.t (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE TABLE it_vr.zlast (n UInt64, pad String) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_vr.zlast SELECT number, randomPrintableASCII(100) FROM numbers(30000);
CREATE MATERIALIZED VIEW it_vr.own REFRESH EVERY 10 YEAR ENGINE = MergeTree ORDER BY n AS SELECT n FROM it_vr.src;
CREATE MATERIALIZED VIEW it_vr.to_t REFRESH EVERY 10 YEAR TO it_vr.t AS SELECT n FROM it_vr.src;
SQL
  local tables="src own t" after="50 50 50" plus="50 100 100"
  if [ "$VW_RELEASE" -ge 25 ]; then
    ch_multi $src <<'SQL'
CREATE TABLE it_vr.ta (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE MATERIALIZED VIEW it_vr.to_ta REFRESH EVERY 10 YEAR APPEND TO it_vr.ta AS SELECT n FROM it_vr.src;
CREATE MATERIALIZED VIEW it_vr.own_a REFRESH EVERY 10 YEAR APPEND ENGINE = MergeTree ORDER BY n AS SELECT n FROM it_vr.src;
SQL
    tables="$tables ta own_a"; after="$after 150 150"; plus="$plus 100 100"
  fi
  local status="SELECT arrayStringConcat(arraySort(groupUniqArray(status)), ' ') FROM system.view_refreshes WHERE database = 'it_vr'"
  for v in $tables; do vw_until $src 100 "SELECT count() FROM it_vr.$v"; done
  ch_q $src "ALTER TABLE it_vr.src DROP PARTITION '2026-01-01'"
  local want; want="$(vw_counts $src it_vr $tables)"
  expect_eq "ch-view-refresh fixture" "$plus" "$want"
  vr_right() { # vr_right <label> -- the rows are the source's, and the views work
    expect_eq "ch-view-refresh ($1)" "$want" "$(vw_counts $dst it_vr $tables)"
    expect_eq "ch-view-refresh ($1: every view is on)" Scheduled "$(ch_q $dst "$status")"
    echo "ok   ch-view-refresh ($1)"
  }

  dbdr_ch_src -db=it_vr --only=data -fmt=native --schema-output="$d/s.sql" -o="$d/full.zip" 2>/dev/null
  restore_ch_dst -s="$d/s.sql" -d="$d/full.zip" 2>"$d/r.log"
  vr_right "native"
  mt_said "ch-view-refresh" "stopped materialized view it_vr.to_t while it_vr.t is loaded from the archive" "$d/r.log"
  mt_said "ch-view-refresh" "started materialized view it_vr.own again; it refreshes on its schedule" "$d/r.log"
  for v in $(ch_q $dst "SELECT view FROM system.view_refreshes WHERE database = 'it_vr'"); do ch_q $dst "SYSTEM REFRESH VIEW it_vr.$v"; done
  for v in $tables; do vw_until $dst "$(echo "$after" | tr ' ' '\n' | sed -n "$(echo "$tables" | tr ' ' '\n' | grep -nx "$v" | cut -d: -f1)p")" "SELECT count() FROM it_vr.$v"; done
  echo "ok   ch-view-refresh (a refresh afterwards does what the view is for)"

  mt_drop it_vr
  dbdr_ch_src -db=it_vr --split-insert-size=10000 -o="$d/all.sql" 2>/dev/null
  ch_multi $dst < "$d/all.sql"
  vr_right "SQL"
  for v in native sql; do
    mt_drop it_vr
    if [ $v = native ]; then
      dbdr_ch_src -db=it_vr --only=data -fmt=native --rebuild-mv-data -o="$d/rb.zip" 2>"$d/rb.log"
      restore_ch_dst -s="$d/s.sql" -d="$d/rb.zip" 2>/dev/null
    else
      dbdr_ch_src -db=it_vr --split-insert-size=10000 --rebuild-mv-data -o="$d/rb.sql" 2>/dev/null
      ch_multi $dst < "$d/rb.sql"
    fi
    vr_right "--rebuild-mv-data, $v"
  done
  mt_said "ch-view-refresh" "it_vr.t: data dumped (--rebuild-mv-data does not apply: to_t refreshes on a schedule)" "$d/rb.log"

  # An increment, whose partition replaces one.
  ch_q $src "INSERT INTO it_vr.src SELECT toDate('2026-01-02'), number, '' FROM numbers(200, 7)"
  dbdr_ch_src -db=it_vr --only=data -fmt=native -o="$d/1.zip" --base="$d/full.zip.manifest.json" 2>/dev/null
  mt_drop it_vr
  restore_ch_dst -s="$d/s.sql" -d="$d/full.zip" --increment="$d/1.zip" 2>/dev/null
  want="$(vw_counts $src it_vr $tables)"
  vr_right "an increment"

  # One that the operator stopped stays stopped.
  mt_drop it_vr; restore_ch_dst -s="$d/s.sql" 2>/dev/null
  vw_until $dst Scheduled "$status"
  ch_q $dst "SYSTEM STOP VIEW it_vr.to_t"
  restore_ch_dst -d="$d/full.zip" --increment="$d/1.zip" 2>"$d/op.log"
  expect_eq "ch-view-refresh (a view that was stopped before)" "$want Disabled" "$(vw_counts $dst it_vr $tables) $(ch_q $dst "SELECT status FROM system.view_refreshes WHERE database = 'it_vr' AND view = 'to_t'")"
  mt_said "ch-view-refresh" "materialized view it_vr.to_t was stopped before this restore and stays so" "$d/op.log"
  dbdr_ch_src -db=it_vr --only=schema -o="$d/none.sql" 2>/dev/null
  # A dump of a server like that says so.
  "$WORK/dbdr" -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -db=it_vr --only=data -fmt=native -o="$d/op.zip" 2>"$d/op.log"
  mt_said "ch-view-refresh (a dump)" 'it_vr.to_t does not refresh on this server (SYSTEM START VIEW `it_vr`.`to_t`). An interrupted restore can be the cause' "$d/op.log"

  # A login that may not stop a view.
  mt_drop it_vr; restore_ch_dst -s="$d/s.sql" 2>/dev/null
  vw_until $dst Scheduled "$status"
  ch_q $dst "CREATE USER OR REPLACE it_vr_lim IDENTIFIED BY '$PASSWORD'"
  ch_q $dst "GRANT SELECT, INSERT, SHOW, CREATE TABLE, DROP VIEW ON it_vr.* TO it_vr_lim"; ch_q $dst "GRANT SELECT ON system.view_refreshes TO it_vr_lim"
  local lim=("$WORK/dbdr" restore -un=it_vr_lim -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -d="$d/full.zip")
  if [ "$VW_RELEASE" -ge 25 ]; then rc_is "ch-view-refresh (no grant, --dry-run)" 4 "GRANT SYSTEM VIEWS ON" "${lim[@]}" --dry-run; fi
  rc_is "ch-view-refresh (no grant)" 4 "GRANT SYSTEM VIEWS ON" "${lim[@]}"
  expect_eq "ch-view-refresh (the refusal loaded nothing, and every view is on)" "0 0 Scheduled" "$(vw_counts $dst it_vr src t) $(ch_q $dst "$status")"
  ch_q $dst "GRANT SYSTEM VIEWS ON it_vr.* TO it_vr_lim"
  "${lim[@]}" --increment="$d/1.zip" 2>"$d/lim.log"; ch_q $dst "DROP USER it_vr_lim"
  vr_right "with the grant"
  mt_said "ch-view-refresh (a login that may not see what is off)" "it_vr: not checked for detached tables (this login may not read system.detached_tables)" "$d/lim.log"

  # Killed while the views are stopped. zlast is loaded last.
  local cmd=("$WORK/dbdr" restore -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -s="$d/s.sql" -d="$d/full.zip" --increment="$d/1.zip" --resume="$st") slow="s.get('stopped') and s.get('current') == 'it_vr/zlast'"
  mt_drop it_vr
  res_kill "ch-view-refresh (killed)" KILL "$st" "$slow" "${cmd[@]}" --max-rate=500KB
  expect_eq "ch-view-refresh (killed: the views are stopped)" Disabled "$(ch_q $dst "$status")"
  "${cmd[@]}" 2>"$d/res.log"
  vr_right "killed and resumed"
  expect_eq "ch-view-refresh (killed and resumed: the last table)" 30000 "$(vw_counts $dst it_vr zlast)"

  # Killed without --resume: the next restore names what is off.
  mt_drop it_vr
  "$WORK/dbdr" restore -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -s="$d/s.sql" -d="$d/full.zip" --max-rate=500KB >/dev/null 2>&1 & pid=$!
  vw_until $dst 1 "SELECT count() > 0 AND countIf(status != 'Disabled') = 0 AND (SELECT count() FROM system.tables WHERE database = 'it_vr') > 0 FROM system.view_refreshes WHERE database = 'it_vr'"
  kill -KILL $pid; wait $pid 2>/dev/null || true
  "$WORK/dbdr" -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -db=it_vr --only=data -fmt=native -o="$d/left.zip" 2>"$d/left.log"
  mt_said "ch-view-refresh (killed without --resume)" 'it_vr.own does not refresh on this server (SYSTEM START VIEW `it_vr`.`own`)' "$d/left.log"

  # Started by somebody during the load: not a success.
  mt_drop it_vr
  "$WORK/dbdr" restore -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -s="$d/s.sql" -d="$d/full.zip" --max-rate=500KB >"$d/ran.log" 2>&1 & pid=$!
  until grep -q "loading it_vr.zlast" "$d/ran.log"; do kill -0 $pid || { cat "$d/ran.log" >&2; return 1; }; sleep 0.05; done
  ch_q $dst "SYSTEM START VIEW it_vr.to_t"; rc=0; wait $pid || rc=$?
  expect_eq "ch-view-refresh (a view that was started during the load)" 1 "$rc"
  mt_said "ch-view-refresh" "materialized view(s) it_vr.to_t refresh themselves and were started during the load" "$d/ran.log"

  # A database with the engine Replicated: such a view runs on one replica
  # and is stopped on all. Any other view cannot be taken off there.
  if [ "$VW_RELEASE" -ge 25 ]; then
    mt_drop it_vr; ch_q $src "DROP DATABASE it_vr SYNC"
    ch_q $src "CREATE DATABASE it_vr"
    ch_multi $src <<'SQL'
CREATE TABLE it_vr.src (n UInt64) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_vr.src SELECT number FROM numbers(100);
CREATE TABLE it_vr.t (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE TABLE it_vr.zlast (n UInt64, pad String) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_vr.zlast SELECT number, randomPrintableASCII(100) FROM numbers(30000);
CREATE MATERIALIZED VIEW it_vr.to_t REFRESH EVERY 10 YEAR APPEND TO it_vr.t AS SELECT n FROM it_vr.src;
SQL
    vw_until $src 100 "SELECT count() FROM it_vr.t"
    dbdr_ch_src -db=it_vr --only=data -fmt=native --schema-output="$d/rep.sql" -o="$d/rep.zip" 2>/dev/null
    ch_q $dst "CREATE DATABASE it_vr ENGINE = Replicated('/it/vr$BASE', 's1', 'r1')" >/dev/null
    rm -f "$st"*
    cmd=("$WORK/dbdr" restore -un=default -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" --tls=disable -s="$d/rep.sql" -d="$d/rep.zip" --resume="$st")
    res_kill "ch-view-refresh (Replicated, killed)" KILL "$st" "$slow" "${cmd[@]}" --max-rate=500KB
    expect_eq "ch-view-refresh (Replicated, killed: the view is stopped)" Disabled "$(ch_q $dst "$status")"
    "${cmd[@]}"
    expect_eq "ch-view-refresh (Replicated)" "100 100 Scheduled" "$(vw_counts $dst it_vr src t) $(ch_q $dst "$status")"
    echo "ok   ch-view-refresh (a Replicated database)"
    ch_q $dst "TRUNCATE TABLE it_vr.zlast" >/dev/null; ch_q $dst "TRUNCATE TABLE it_vr.src" >/dev/null; ch_q $dst "TRUNCATE TABLE it_vr.t" >/dev/null
    ch_q $dst "CREATE MATERIALIZED VIEW it_vr.plain TO it_vr.t AS SELECT n FROM it_vr.src" >/dev/null
    rc_is "ch-view-refresh (Replicated, --dry-run)" 4 "has the engine Replicated" restore_ch_dst -d="$d/rep.zip" --dry-run
    rc_is "ch-view-refresh (Replicated, a view without a schedule)" 4 "has the engine Replicated" restore_ch_dst -d="$d/rep.zip"
    expect_eq "ch-view-refresh (Replicated: nothing was loaded)" "0 0 Scheduled" "$(vw_counts $dst it_vr src t) $(ch_q $dst "$status")"
  fi
  mt_drop it_vr; ch_q $src "DROP DATABASE it_vr SYNC"
}

# --database gives the tables to another database, whose views still write
# to the old one.
case_ch-view-renamed() {
  local d="$WORK/vn" src=$IT_NAME-ch-src dst=$IT_NAME-ch-dst; rm -rf "$d"; mkdir -p "$d"
  ch_fresh it_vn it_vn2
  ch_multi $src <<'SQL'
CREATE TABLE it_vn.src (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE TABLE it_vn.t (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE MATERIALIZED VIEW it_vn.mv TO it_vn.t AS SELECT n FROM it_vn.src;
INSERT INTO it_vn.src SELECT number FROM numbers(100);
SQL
  dbdr_ch_src -db=it_vn --only=data -fmt=native --schema-output="$d/s.sql" -o="$d/full.zip" 2>/dev/null
  dbdr_ch_src -db=it_vn --only=data -fmt=native --rebuild-mv-data -o="$d/rb.zip" 2>/dev/null
  restore_ch_dst -s="$d/s.sql" -d="$d/full.zip" 2>/dev/null
  vn_copy() {
    mt_drop it_vn2
    ch_multi $dst <<'SQL'
CREATE DATABASE it_vn2;
CREATE TABLE it_vn2.src AS it_vn.src;
CREATE TABLE it_vn2.t AS it_vn.t;
CREATE MATERIALIZED VIEW it_vn2.mv TO it_vn.t AS SELECT n FROM it_vn2.src;
SQL
  }
  vn_counts() { echo "$(vw_counts $dst it_vn src t) $(vw_counts $dst it_vn2 src t)"; }
  vn_copy
  restore_ch_dst -db=it_vn2 -d="$d/full.zip" 2>"$d/r.log"
  expect_eq "ch-view-renamed" "100 100 100 100" "$(vn_counts)"
  mt_said "ch-view-renamed" "detached materialized view it_vn2.mv for the load: it writes to database it_vn, which the archive does not hold; rows inserted into it_vn2.src from now on go to it_vn.t" "$d/r.log"
  vn_copy
  rc_is "ch-view-renamed (--rebuild-mv-data, --dry-run)" 4 'Create it again with TO `it_vn2`.`t`' restore_ch_dst -db=it_vn2 -d="$d/rb.zip" --dry-run
  rc_is "ch-view-renamed (--rebuild-mv-data)" 4 'Create it again with TO `it_vn2`.`t`' restore_ch_dst -db=it_vn2 -d="$d/rb.zip"
  expect_eq "ch-view-renamed (the refusal loaded nothing)" "100 100 0 0" "$(vn_counts)"
  ch_multi $dst <<'SQL'
DROP TABLE it_vn2.mv SYNC;
CREATE MATERIALIZED VIEW it_vn2.mv TO it_vn2.t AS SELECT n FROM it_vn2.src;
SQL
  restore_ch_dst -db=it_vn2 -d="$d/rb.zip" 2>/dev/null
  expect_eq "ch-view-renamed (as the message says to)" "100 100 100 100" "$(vn_counts)"
  # An archive from before the mark for --rebuild-mv-data.
  vn_copy; mt_zip "$d/rb.zip" "$d/old.zip" pass
  restore_ch_dst -db=it_vn2 -d="$d/old.zip" 2>"$d/old.log"
  mt_said "ch-view-renamed (an archive without the mark)" "it_vn2.t stays empty: the archive has no rows of it" "$d/old.log"
  expect_eq "ch-view-renamed (it_vn never changes)" "100 100 100 0" "$(vn_counts)"
  echo "ok   ch-view-renamed (it_vn never changes)"
  mt_drop it_vn it_vn2
}

# What is detached is in no dump.
case_ch-detached() {
  vw_config
  local d="$WORK/vd" src=$IT_NAME-ch-src dst=$IT_NAME-ch-dst; rm -rf "$d"; mkdir -p "$d"
  ch_fresh it_vd
  ch_multi $src <<'SQL'
CREATE TABLE it_vd.src (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE TABLE it_vd.t (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE MATERIALIZED VIEW it_vd.mv ENGINE = MergeTree ORDER BY n AS SELECT n FROM it_vd.src;
INSERT INTO it_vd.src SELECT number FROM numbers(7);
DETACH TABLE it_vd.mv;
DETACH TABLE it_vd.t PERMANENTLY;
SQL
  vd_left() { python3 -c 'import json, sys; print("\n".join(json.load(open(sys.argv[1]))["databases"][0].get("left_out", [])))' "$1" >"$d/left"; }
  dbdr_ch_src -db=it_vd --only=data -fmt=native --schema-output="$d/s.sql" -o="$d/full.zip" 2>"$d/dump.log"
  vd_left "$d/full.zip.manifest.json"
  local f
  for f in dump.log left; do
    mt_said "ch-detached ($f)" 'it_vd.mv: detached, not in this dump (ATTACH TABLE `it_vd`.`mv` to include it)' "$d/$f"
    mt_said "ch-detached ($f)" 'it_vd.t: detached, not in this dump' "$d/$f"
    mt_said "ch-detached ($f)" 'the table of a view that is not there, detached or not shown to this login; its 7 row(s) are not in this dump' "$d/$f"
  done
  mt_said "ch-detached" "3 thing(s) of the source are not in the dump" "$d/dump.log"
  expect_eq "ch-detached (each is said once)" 1 "$(grep -c 'it_vd.mv: detached' "$d/dump.log")"
  local fmt; for fmt in sql portable; do
    if [ $fmt = sql ]; then dbdr_ch_src -db=it_vd -o="$d/x.sql" 2>/dev/null; vd_left "$d/x.sql.manifest.json"
    else dbdr_ch_src -db=it_vd --only=data -fmt=portable -o="$d/x.dbdata" 2>/dev/null; vd_left "$d/x.dbdata.manifest.json"; fi
    mt_said "ch-detached ($fmt)" 'it_vd.mv: detached, not in this dump' "$d/left"
  done

  # A login that may not read the list still learns of the rows.
  ch_q $src "CREATE USER OR REPLACE it_vd_lim IDENTIFIED BY '$PASSWORD'"; ch_q $src "GRANT SELECT ON it_vd.* TO it_vd_lim"; ch_q $src "GRANT SELECT ON system.parts TO it_vd_lim"
  "$WORK/dbdr" -un=it_vd_lim -pn="$CH_SRC_TCP" --http-port="$CH_SRC_HTTP" --tls=disable -db=it_vd --only=data -fmt=native -o="$d/lim.zip" 2>/dev/null
  ch_q $src "DROP USER it_vd_lim"; vd_left "$d/lim.zip.manifest.json"
  mt_said "ch-detached (no grant)" "it_vd: not checked for detached tables (this login may not read system.detached_tables)" "$d/left"
  mt_said "ch-detached (no grant)" "its 7 row(s) are not in this dump" "$d/left"

  # The restore names what is off at the destination, and leaves it.
  restore_ch_dst -s="$d/s.sql" 2>/dev/null
  ch_q $dst "CREATE MATERIALIZED VIEW it_vd.mv ENGINE = MergeTree ORDER BY n AS SELECT n FROM it_vd.src"; ch_q $dst "DETACH TABLE it_vd.mv"
  restore_ch_dst -d="$d/full.zip" 2>"$d/r.log"
  mt_said "ch-detached (restore)" 'it_vd.mv is detached and will stay so (ATTACH TABLE `it_vd`.`mv`). An interrupted restore can be the cause' "$d/r.log"
  expect_eq "ch-detached (it stays so)" "7 0" "$(vw_counts $dst it_vd src) $(ch_q $dst "SELECT count() FROM system.tables WHERE database = 'it_vd' AND name = 'mv'")"
  mt_drop it_vd; ch_q $src "DROP DATABASE it_vd SYNC"
}

# Engines with rows that a SELECT does not give, or not here.
case_ch-engines() {
  vw_config
  local d="$WORK/ve" src=$IT_NAME-ch-src dst=$IT_NAME-ch-dst; rm -rf "$d"; mkdir -p "$d"
  ch_fresh it_ve it_ve2
  ch_multi $src <<'SQL'
CREATE TABLE it_ve2.far (n UInt64) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_ve2.far VALUES (1);
CREATE TABLE it_ve.src (n UInt64, ts DateTime) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_ve.src SELECT number, now() FROM numbers(5);
CREATE TABLE it_ve.t (n UInt64) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_ve.t VALUES (1), (2);
CREATE TABLE it_ve.buf AS it_ve.t ENGINE = Buffer('it_ve', 't', 1, 10000, 10000, 1000000, 1000000, 100000000, 100000000);
INSERT INTO it_ve.buf VALUES (3), (4), (5);
CREATE TABLE it_ve.buf_empty AS it_ve.t ENGINE = Buffer('it_ve', 't', 1, 10000, 10000, 1000000, 1000000, 100000000, 100000000);
CREATE TABLE it_ve.no_file (n UInt64) ENGINE = File(CSV);
CREATE TABLE it_ve.file (n UInt64) ENGINE = File(CSV);
INSERT INTO it_ve.file VALUES (1), (2);
CREATE TABLE it_ve.members (n UInt64) ENGINE = Set;
INSERT INTO it_ve.members VALUES (1), (2), (3);
CREATE TABLE it_ve.series ENGINE = TimeSeries;
SQL
  if [ "$VW_RELEASE" -ge 25 ]; then
    ch_q $src "CREATE TABLE it_ve.al ENGINE = Alias('t')"; ch_q $src "CREATE TABLE it_ve.al2 ENGINE = Alias('it_ve2', 'far')"
    ch_q $src "INSERT INTO it_ve.al VALUES (6)"
  else
    ch_q $src "CREATE WINDOW VIEW it_ve.win ENGINE = MergeTree ORDER BY c AS SELECT count(n) AS c FROM it_ve.src GROUP BY tumble(ts, INTERVAL '1' SECOND) AS wid"
  fi
  dbdr_ch_src -db=it_ve --only=data -fmt=native --schema-output="$d/s.sql" -o="$d/full.zip" 2>"$d/dump.log"
  python3 -c 'import json, sys; print("\n".join(json.load(open(sys.argv[1]))["databases"][0].get("left_out", [])))' "$d/full.zip.manifest.json" >"$d/left"
  mt_said "ch-engines" 'it_ve.buf: 3 row(s) not yet in it_ve.t, and not in this dump (OPTIMIZE TABLE `it_ve`.`buf` writes them on)' "$d/left"
  mt_said "ch-engines" "it_ve.members: this server cannot read a table with engine Set; its rows are not in this dump" "$d/left"
  if [ "$VW_RELEASE" -ge 25 ]; then
    mt_said "ch-engines" "it_ve.al2: an Alias of it_ve2.far; its rows are not in this dump, dump database it_ve2 as well" "$d/left"
    expect_eq "ch-engines (what is left out)" 3 "$(wc -l <"$d/left" | tr -d ' ')"
  else
    mt_said "ch-engines" "it_ve.win: a window view with a table of its own; the rows in it are not in this dump" "$d/left"
    mt_said "ch-engines" "it_ve.series: this server cannot read a table with engine TimeSeries; its rows are not in this dump" "$d/left"
    expect_eq "ch-engines (what is left out)" 4 "$(wc -l <"$d/left" | tr -d ' ')"
    # This release does not take back its own statement for that table.
    ch_q $src "DROP TABLE it_ve.series SYNC"
    dbdr_ch_src -db=it_ve --only=data -fmt=native --schema-output="$d/s.sql" -o="$d/full.zip" 2>/dev/null
  fi
  ch_q $dst "CREATE DATABASE it_ve2"; ch_q $dst "CREATE TABLE it_ve2.far (n UInt64) ENGINE = MergeTree ORDER BY n"
  restore_ch_dst -s="$d/s.sql" -d="$d/full.zip" 2>"$d/r.log"
  if [ "$VW_RELEASE" -ge 25 ]; then
    expect_eq "ch-engines (restore)" "5 3 2 0 0" "$(vw_counts $dst it_ve src t file members) $(vw_counts $dst it_ve2 far)"
  else
    expect_eq "ch-engines (restore)" "5 2 2" "$(vw_counts $dst it_ve src t file)"
  fi
  echo "ok   ch-engines (native)"
  # The other formats read the same tables.
  dbdr_ch_src -db=it_ve -o="$d/x.sql" 2>/dev/null
  dbdr_ch_src -db=it_ve --only=data -fmt=portable -o="$d/x.dbdata" 2>/dev/null
  echo "ok   ch-engines (SQL and portable dumps do not stop)"
  dbdr_ch_src -db=it_ve --only=data -fmt=native -o="$d/dry.zip" --dry-run >/dev/null 2>&1
  mt_drop it_ve it_ve2; ch_q $src "DROP DATABASE it_ve SYNC"; ch_q $src "DROP DATABASE it_ve2 SYNC"
}

# A portable load among the views of the destination, whose HTTP port dbdr
# does not need for that.
case_portable-views() {
  vw_config
  local d="$WORK/vp" src=$IT_NAME-ch-src dst=$IT_NAME-ch-dst v; rm -rf "$d"; mkdir -p "$d"
  ch_fresh it_vp it_vp2; pg_fresh it_vp
  ch_multi $src <<'SQL'
CREATE TABLE it_vp.src (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE TABLE it_vp.t (n UInt64) ENGINE = MergeTree ORDER BY n;
INSERT INTO it_vp.src SELECT number FROM numbers(50);
INSERT INTO it_vp.t SELECT number FROM numbers(100);
SQL
  pg_q $IT_NAME-pg-src it_vp "CREATE TABLE src AS SELECT g::bigint AS n FROM generate_series(1, 50) g; CREATE TABLE t AS SELECT g::bigint AS n FROM generate_series(1, 100) g" >/dev/null
  dbdr_ch_src -db=it_vp --only=data -fmt=portable -o="$d/ch.dbdata" 2>/dev/null
  dbdr_pg_src -db=it_vp --only=data -fmt=portable -o="$d/pg.dbdata" 2>/dev/null
  vp_dst() {
    mt_drop it_vp it_vp2
    ch_multi $dst <<'SQL'
CREATE DATABASE it_vp; CREATE DATABASE it_vp2;
CREATE TABLE it_vp.src (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE TABLE it_vp.t (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE TABLE it_vp2.log (n UInt64) ENGINE = MergeTree ORDER BY n;
CREATE MATERIALIZED VIEW it_vp.mv TO it_vp.t AS SELECT n FROM it_vp.src;
CREATE MATERIALIZED VIEW it_vp.far TO it_vp2.log AS SELECT n FROM it_vp.src;
CREATE MATERIALIZED VIEW it_vp.sched REFRESH EVERY 10 YEAR TO it_vp.t EMPTY AS SELECT n FROM it_vp.src;
SQL
  }
  local no_http=("$WORK/dbdr" restore -un=default -pn="$CH_DST_TCP" --http-port=1 --tls=disable -db=it_vp)
  for v in ch pg; do
    vp_dst
    "${no_http[@]}" -d="$d/$v.dbdata" 2>"$d/r.log"
    expect_eq "portable-views (from $v)" "50 100 0" "$(vw_counts $dst it_vp src t) $(vw_counts $dst it_vp2 log)"
    echo "ok   portable-views (from $v, without the HTTP port)"
    mt_said "portable-views" "detached materialized view it_vp.mv while it_vp.t is loaded from the archive" "$d/r.log"
    mt_said "portable-views" "stopped materialized view it_vp.sched while it_vp.t is loaded from the archive" "$d/r.log"
    mt_said "portable-views" 'insert them by hand: INSERT INTO `it_vp2`.`log`' "$d/r.log"
    ch_q $dst "INSERT INTO it_vp.src VALUES (1000)"
    expect_eq "portable-views (the views are on again)" "51 101 1 Scheduled" \
      "$(vw_counts $dst it_vp src t) $(vw_counts $dst it_vp2 log) $(ch_q $dst "SELECT status FROM system.view_refreshes WHERE database = 'it_vp'")"
  done
  vp_dst
  "${no_http[@]}" -d="$d/ch.dbdata" --dry-run >"$d/dry.log" 2>&1
  mt_said "portable-views (--dry-run)" "ok   views" "$d/dry.log"
  mt_drop it_vp it_vp2; pg_done it_vp
}

# Bug 0032: an extension that has every kind of member. Version 1.1 lacks a
# sequence and a function of 1.0; 2.0 has another condition for tiny.config;
# in 3.0 a table with rows refers to a registered one with a cascade.
ext_install() { # ext_install <container> <default version>
  local dir v extra; dir="$(pg_q "$1" postgres "SELECT setting FROM pg_config() WHERE name = 'SHAREDIR'" | tr -d '\r')/extension"
  docker exec -i -u root "$1" sh -c "cat > $dir/it_ext.control" <<<"comment = 'every kind of member'
default_version = '$2'
relocatable = false
superuser = false"
  for v in 1.0 1.1 2.0 3.0; do
    extra=""
    [ $v = 1.1 ] || extra="CREATE SEQUENCE tiny.sq; SELECT pg_catalog.pg_extension_config_dump('tiny.sq', '');
CREATE FUNCTION tiny.f() RETURNS int LANGUAGE sql AS 'SELECT 1';"
    [ $v != 3.0 ] || extra="$extra CREATE TABLE tiny.uses (a int REFERENCES tiny.allcfg ON DELETE CASCADE); INSERT INTO tiny.uses VALUES (1);"
    [ $v != 2.0 ] || extra="$extra SELECT pg_catalog.pg_extension_config_dump('tiny.config', 'WHERE id > 1');"
    docker exec -i -u root "$1" sh -c "cat > $dir/it_ext--$v.sql" <<SQL
CREATE SCHEMA tiny;
CREATE TYPE tiny.mood AS ENUM ('ok', 'bad');
CREATE DOMAIN tiny.pos AS int CHECK (VALUE > 0);
CREATE TYPE tiny.pair AS (a int, b int);
CREATE TABLE tiny.config (id int PRIMARY KEY, v text, builtin bool DEFAULT false);
INSERT INTO tiny.config VALUES (1, 'shipped', true);
CREATE TABLE tiny.allcfg (id serial PRIMARY KEY, v text);
INSERT INTO tiny.allcfg (v) VALUES ('shipped');
CREATE TABLE tiny.sub (a int REFERENCES tiny.allcfg ON DELETE CASCADE, v text);
INSERT INTO tiny.sub VALUES (1, 'shipped');
CREATE TABLE tiny.plain (id int PRIMARY KEY, v text);
INSERT INTO tiny.plain VALUES (1, 'shipped');
CREATE SEQUENCE tiny.internal;
CREATE VIEW tiny.vw AS SELECT * FROM tiny.config;
CREATE MATERIALIZED VIEW tiny.mv AS SELECT * FROM tiny.config;
CREATE UNIQUE INDEX mv_ix ON tiny.mv (id);
CREATE RULE r AS ON DELETE TO tiny.plain DO ALSO NOTHING;
CREATE STATISTICS tiny.st ON id, v FROM tiny.plain;
CREATE FUNCTION tiny.trg() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END';
CREATE FUNCTION tiny.keep() RETURNS trigger LANGUAGE plpgsql AS \$\$ BEGIN RAISE EXCEPTION 'the rows of % must stay', TG_TABLE_NAME; END \$\$;
CREATE TRIGGER t BEFORE INSERT ON tiny.plain FOR EACH ROW EXECUTE FUNCTION tiny.trg();
CREATE TRIGGER keep BEFORE DELETE ON tiny.allcfg FOR EACH ROW EXECUTE FUNCTION tiny.keep();
ALTER TABLE tiny.allcfg ENABLE ALWAYS TRIGGER keep;
ALTER TABLE tiny.plain ENABLE ROW LEVEL SECURITY;
CREATE POLICY pol ON tiny.plain USING (true);
GRANT SELECT ON tiny.vw TO PUBLIC;
SELECT pg_catalog.pg_extension_config_dump('tiny.config', 'WHERE NOT builtin');
SELECT pg_catalog.pg_extension_config_dump('tiny.allcfg', '');
SELECT pg_catalog.pg_extension_config_dump('tiny.sub', '');
$extra
SQL
  done
}
ext_dst() { pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_ext WITH (FORCE)" >/dev/null; }
# What pg_dump has to say of it, rows included, in any order.
ext_dump() { docker exec "$1" pg_dump -U postgres --inserts "${@:2}" it_ext | grep -v -E '^\\(un)?restrict |^--|setval|^$' | sort; }
ext_rows() { pg_q "$1" it_ext "SELECT (SELECT string_agg(c::text, ' ' ORDER BY id) FROM tiny.config c), (SELECT string_agg(c::text, ' ' ORDER BY id) FROM tiny.allcfg c), (SELECT string_agg(c::text, ' ' ORDER BY a) FROM tiny.sub c), (SELECT string_agg(c::text, ' ' ORDER BY id) FROM tiny.plain c), (SELECT count(*) FROM users)" | tr -d '\r'; }
case_pg-extension() {
  local w="$WORK/ext" c want; rm -rf "$w"; mkdir -p "$w"
  pg_done it_ext it_ext_app it_ext_reader
  pg_fresh it_ext
  pg_roles_fresh it_ext_app it_ext_reader
  for c in src dst; do ext_install $IT_NAME-pg-$c 1.0; done

  # An extension with nothing of the user's: no line, no failure.
  pg_load $IT_NAME-pg-src it_ext <<<"CREATE EXTENSION pg_stat_statements; CREATE TABLE t (id int); INSERT INTO t VALUES (1)"
  dbdr_pg_src -db=it_ext --only=data -fmt=native --strict-schema --schema-output="$w/s.sql" -o="$w/s.zip" 2>"$w/s.err"
  expect_eq "pg-extension (pg_stat_statements: nothing is left out)" 0 "$(grep -c "stat_statements\|belong to an ext" "$w/s.err")"
  restore_pg_dst -s="$w/s.sql" -d="$w/s.zip"
  compare "pg-extension (pg_stat_statements: pg_dump of source and restore)" "$(ext_dump $IT_NAME-pg-src)" "$(ext_dump $IT_NAME-pg-dst)"

  pg_fresh it_ext
  pg_load $IT_NAME-pg-src it_ext <<'SQL'
CREATE EXTENSION it_ext;
-- 4: the condition is neither true nor false. 1: a shipped row, edited.
INSERT INTO tiny.config VALUES (2, 'mine', false), (3, 'mine too', false), (4, 'unknown', NULL);
UPDATE tiny.config SET v = 'edited' WHERE id = 1;
INSERT INTO tiny.allcfg (v) VALUES ('a'), ('b');
UPDATE tiny.allcfg SET v = 'edited' WHERE id = 1;
INSERT INTO tiny.sub VALUES (2, 'mine');
INSERT INTO tiny.plain VALUES (2, 'mine');
SELECT nextval('tiny.sq') FROM generate_series(1, 41); SELECT nextval('tiny.internal');
CREATE TABLE users (id int PRIMARY KEY, c int REFERENCES tiny.config ON DELETE CASCADE, m tiny.mood, p tiny.pos);
INSERT INTO users SELECT g, 2, 'ok', g FROM generate_series(1, 5) g;
CREATE VIEW uses_ext AS SELECT * FROM tiny.config;
CREATE TABLE heir (extra int) INHERITS (tiny.plain); INSERT INTO heir VALUES (9, 'heir', 1);
CREATE FUNCTION audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER audit AFTER INSERT ON tiny.config FOR EACH ROW EXECUTE FUNCTION audit();
GRANT USAGE ON SCHEMA tiny TO it_ext_reader; GRANT SELECT, INSERT ON tiny.config TO it_ext_reader; GRANT SELECT ON tiny.config TO it_ext_app WITH GRANT OPTION;
GRANT SELECT (v), UPDATE (v, id) ON tiny.plain TO it_ext_reader; REVOKE SELECT ON tiny.vw FROM PUBLIC;
GRANT SELECT ON tiny.vw TO it_ext_reader; GRANT USAGE ON SEQUENCE tiny.sq TO it_ext_reader;
REVOKE EXECUTE ON FUNCTION tiny.f() FROM PUBLIC; REVOKE USAGE ON TYPE tiny.mood FROM PUBLIC; REVOKE USAGE ON LANGUAGE plpgsql FROM PUBLIC;
SQL
  want="$(ext_rows $IT_NAME-pg-src)"
  # The rows that are not dumped are those that CREATE EXTENSION makes.
  local got='(1,shipped,t) (2,mine,f) (3,"mine too",f)|(1,edited) (2,a) (3,b)|(1,shipped) (2,mine)|(1,shipped) (9,heir)|5'
  local cmd=(dbdr_pg_src -db=it_ext --only=data -fmt=native --strict-schema --manifest-checksums --schema-output="$w/x.sql" -o="$w/x.zip")
  "${cmd[@]}" 2>"$w/x.err" || { cat "$w/x.err" >&2; return 1; }
  for c in "does not mark for a dump (1): tiny.plain of it_ext" "are its own (1): tiny.config 2" "value of a sequence that its extension does not mark for a dump (1): tiny.internal of it_ext" "a portable dump has them"; do
    grep -q "$c" "$w/x.err" || { echo "FAIL pg-extension: not said: $c" >&2; cat "$w/x.err" >&2; return 1; }
  done
  grep -q "tiny.plain of it_ext" "$w/x.zip.manifest.json"
  dbdr_pg_src -db=it_ext --only=schema --strict-schema -o="$w/only.sql"
  rc_is "pg-extension (dry run of the dump)" 0 "the login may read all" "${cmd[@]}" --dry-run

  restore_pg_dst -s="$w/x.sql" -d="$w/x.zip" 2>"$w/r.err" || { cat "$w/r.err" >&2; return 1; }
  expect_eq "pg-extension (no warning)" "" "$(grep -A1 '^warning: not' "$w/r.err" || true)"
  expect_eq "pg-extension (rows)" "$got" "$(ext_rows $IT_NAME-pg-dst)"
  # pg_dump loses the trigger of the user, so it is not in this comparison.
  # Nor is heir: its columns become its own (Known limitations).
  compare "pg-extension (pg_dump of source and restore)" "$(ext_dump $IT_NAME-pg-src -T heir)" "$(ext_dump $IT_NAME-pg-dst -T heir)"
  expect_eq "pg-extension (a table that inherits from the extension's)" "tiny.plain" "$(pg_q $IT_NAME-pg-dst it_ext "SELECT inhparent::regclass FROM pg_inherits WHERE inhrelid = 'heir'::regclass")"
  local trg="SELECT string_agg(tgrelid::regclass || ' ' || tgname || ' ' || tgenabled::text, ', ' ORDER BY tgrelid::regclass::text) FROM pg_trigger WHERE NOT tgisinternal"
  expect_eq "pg-extension (triggers)" "tiny.allcfg keep A, tiny.config audit O, tiny.plain t O" "$(pg_q $IT_NAME-pg-dst it_ext "$trg")"
  expect_eq "pg-extension (the next number of each sequence)" "4 42" "$(pg_q $IT_NAME-pg-dst it_ext "SELECT nextval('tiny.allcfg_id_seq') || ' ' || nextval('tiny.sq')")"
  rc_is "pg-extension (verify)" 0 "table it_ext.tiny.config: 2 rows, checksum as recorded" verify_ "$w/x.zip.manifest.json" -e=postgres -un=postgres -pn="$PG_DST" --tls=disable
  pg_q $IT_NAME-pg-dst it_ext "UPDATE tiny.config SET v = 'x' WHERE id = 3" >/dev/null
  rc_is "pg-extension (verify finds a changed row)" 7 "the content differs" verify_ "$w/x.zip.manifest.json" -e=postgres -un=postgres -pn="$PG_DST" --tls=disable
  pg_q $IT_NAME-pg-dst it_ext "UPDATE tiny.config SET v = 'x' WHERE id = 1" >/dev/null

  # The rows of a user are there: refused. What to do about them depends on
  # whether the dump has all of the table.
  rc_is "pg-extension (a second restore)" 4 "do not TRUNCATE" restore_pg_dst -d="$w/x.zip" --include-table=tiny.config
  rc_is "pg-extension (a second restore, no condition)" 4 "TRUNCATE it if" restore_pg_dst -d="$w/x.zip" --include-table=tiny.sub
  # The extension was there before this restore: its rows are not replaced.
  ext_dst; pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_ext" >/dev/null; pg_q $IT_NAME-pg-dst it_ext "CREATE EXTENSION it_ext" >/dev/null
  rc_is "pg-extension (an extension from before)" 4 "TRUNCATE it if" restore_pg_dst -s="$w/x.sql" -d="$w/x.zip"
  expect_eq "pg-extension (its rows are there)" "1|shipped" "$(pg_q $IT_NAME-pg-dst it_ext "SELECT * FROM tiny.allcfg")"

  # A run that is killed, and goes on.
  ext_dst
  local st="$w/state" res=("$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable --resume="$w/state" -s="$w/x.sql" -d="$w/x.zip")
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_ext" >/dev/null
  pg_q $IT_NAME-pg-dst it_ext "CREATE TABLE users (id int)" >/dev/null
  rc_is "pg-extension (a restore that fails after CREATE EXTENSION)" 1 "already exists" "${res[@]}"
  expect_eq "pg-extension (the shipped rows are gone by then)" "0 1" "$(pg_q $IT_NAME-pg-dst it_ext "SELECT (SELECT count(*) FROM tiny.allcfg) || ' ' || (SELECT count(*) FROM tiny.config)")"
  pg_q $IT_NAME-pg-dst it_ext "DROP TABLE users; ALTER TABLE tiny.config ADD CONSTRAINT stop CHECK (id < 3)" >/dev/null
  rc_is "pg-extension (a restore that fails in the table with a condition)" 1 "stop" "${res[@]}"
  # As if that load had been cut off after its rows were in.
  pg_q $IT_NAME-pg-dst it_ext "ALTER TABLE tiny.config DROP CONSTRAINT stop; INSERT INTO tiny.config VALUES (2, 'half', false)" >/dev/null
  rc_is "pg-extension (it goes on)" 0 "emptied, to be loaded again" "${res[@]}"
  expect_eq "pg-extension (rows, resumed)" "$got" "$(ext_rows $IT_NAME-pg-dst)"

  # The connection is lost after the server has stored the rows: the load is
  # repeated, and only the rows of the load go before that.
  ext_dst; restore_pg_dst -s="$w/x.sql" --section=pre-data
  : > "$WORK/faultproxy.log"; start_proxy "$PG_DST" drop-copy
  "$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PROXY" --tls=disable -d="$w/x.zip" --include-table=tiny.config 2>"$w/f.err" || { cat "$w/f.err" >&2; return 1; }
  stop_proxy
  grep -q "dropped the server's reply" "$WORK/faultproxy.log"; grep -q "table emptied" "$w/f.err"
  expect_eq "pg-extension (connection lost: the shipped row stays, the others are there once)" '(1,shipped,t) (2,mine,f) (3,"mine too",f)' "$(pg_q $IT_NAME-pg-dst it_ext "SELECT string_agg(c::text, ' ' ORDER BY id) FROM tiny.config c" | tr -d '\r')"
  echo "ok   pg-extension (connection lost after the rows were in)"

  # Increments.
  local inc=(dbdr_pg_src -db=it_ext --only=data -fmt=native)
  "${inc[@]}" --manifest-checksums --schema-output="$w/i0.sql" -o="$w/i0.zip"
  pg_q $IT_NAME-pg-src it_ext "INSERT INTO tiny.config VALUES (5, 'later', false)" >/dev/null
  "${inc[@]}" --base="$w/i0.zip.manifest.json" --schema-output="$w/i1.sql" -o="$w/i1.zip"
  pg_q $IT_NAME-pg-src it_ext "UPDATE tiny.config SET v = 'shipped, edited again' WHERE id = 1" >/dev/null
  "${inc[@]}" --base="$w/i1.zip.manifest.json" --schema-output="$w/i2.sql" -o="$w/i2.zip" 2>"$w/i2.err"
  grep -q 'config": unchanged' "$w/i2.err"
  ext_dst; restore_pg_dst -s="$w/i2.sql" -d="$w/i0.zip" --increment="$w/i1.zip" --increment="$w/i2.zip"
  expect_eq "pg-extension (increments)" "${got/\"mine too\",f)/\"mine too\",f) (5,later,f)}" "$(ext_rows $IT_NAME-pg-dst)"
  pg_q $IT_NAME-pg-src it_ext "DELETE FROM tiny.config WHERE id = 5; UPDATE tiny.config SET v = 'edited' WHERE id = 1" >/dev/null

  # Another version of the extension at the destination.
  ext_dst; ext_install $IT_NAME-pg-dst 1.1
  restore_pg_dst -s="$w/x.sql" -d="$w/x.zip" 2>"$w/v.err" || { cat "$w/v.err" >&2; return 1; }
  expect_eq "pg-extension (version 1.1: what it lacks is a warning)" "3" "$(grep -c '^warning: not applied' "$w/v.err")"
  grep -q "setval('\"tiny\".\"sq\"', 41, true)" "$w/v.err"
  expect_eq "pg-extension (version 1.1, rows)" "$got" "$(ext_rows $IT_NAME-pg-dst)"
  for c in 2.0 3.0; do
    ext_dst; ext_install $IT_NAME-pg-dst $c
    want='WHERE id > 1'; [ $c = 2.0 ] || want='a foreign key of tiny.uses would change or remove'
    rc_is "pg-extension (version $c)" 4 "$want" restore_pg_dst -s="$w/x.sql" -d="$w/x.zip"
    expect_eq "pg-extension (version $c: nothing was created)" 0 "$(pg_q $IT_NAME-pg-dst it_ext "SELECT count(*) FROM pg_extension WHERE extname = 'it_ext'")"
  done
  # The dry run sees it where the extension is there, and verify does.
  ext_dst; ext_install $IT_NAME-pg-dst 2.0; pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_ext" >/dev/null; pg_q $IT_NAME-pg-dst it_ext "CREATE EXTENSION it_ext" >/dev/null
  rc_is "pg-extension (dry run, another condition)" 4 "WHERE id > 1" restore_pg_dst -s="$w/x.sql" -d="$w/x.zip" --dry-run
  rc_is "pg-extension (verify, another condition)" 7 "WHERE id > 1" verify_ "$w/x.zip.manifest.json" -e=postgres -un=postgres -pn="$PG_DST" --tls=disable
  ext_install $IT_NAME-pg-dst 1.0

  # A login that is not a superuser: it creates the extension, and then one
  # that a superuser created before, with tables that are not the login's.
  ext_dst; pg_q $IT_NAME-pg-dst postgres "ALTER ROLE it_ext_app CREATEDB" >/dev/null
  local app=("$WORK/dbdr" restore -e=postgres -un=it_ext_app -pn="$PG_DST" --tls=disable -s="$w/x.sql" -d="$w/x.zip" --no-owner)
  "${app[@]}" 2>"$w/a.err" || { cat "$w/a.err" >&2; return 1; }
  expect_eq "pg-extension (not a superuser, rows)" "$got" "$(ext_rows $IT_NAME-pg-dst)"
  ext_dst; pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_ext OWNER it_ext_app" >/dev/null
  pg_q $IT_NAME-pg-dst it_ext "CREATE EXTENSION it_ext; GRANT USAGE ON SCHEMA tiny TO it_ext_app; GRANT ALL ON ALL TABLES IN SCHEMA tiny TO it_ext_app; SET session_replication_role = replica; ALTER TABLE tiny.allcfg DISABLE TRIGGER keep; TRUNCATE tiny.allcfg, tiny.sub" >/dev/null
  # Only the owner of a table may let another inherit from it.
  dbdr_pg_src -db=it_ext --only=data -fmt=native --exclude-table=heir --schema-output="$w/h.sql" -o="$w/h.zip"
  "${app[@]:0:6}" -s="$w/h.sql" -d="$w/h.zip" --no-owner 2>"$w/a.err" || { cat "$w/a.err" >&2; return 1; }
  # The server says of the last one only that it did nothing.
  for c in "and the restore goes on: SELECT pg_catalog.setval('\"tiny\".\"sq\"', 41, true)" "and the restore goes on: GRANT USAGE ON SEQUENCE \"tiny\".\"sq\" TO" "or not all of it: GRANT USAGE ON SCHEMA \"tiny\" TO"; do
    grep -qF "warning: not applied, $c" "$w/a.err" || { echo "FAIL pg-extension: no warning about $c" >&2; cat "$w/a.err" >&2; return 1; }
  done
  expect_eq "pg-extension (not a superuser, not its extension, rows)" "${got/ (9,heir)/}" "$(ext_rows $IT_NAME-pg-dst)"

  # Portable: every table with all rows, into both engines.
  dbdr_pg_src -db=it_ext --only=data -fmt=portable --schema-output="$w/p.dbschema" -o="$w/p.dbdata" 2>"$w/p.err"
  grep -q 'plain" belongs to extension it_ext' "$w/p.err"
  ext_dst; restore_pg_dst -s="$w/p.dbschema" -d="$w/p.dbdata"
  want="4 3 2 2"
  expect_eq "pg-extension (portable into PostgreSQL)" "$want" "$(pg_q $IT_NAME-pg-dst it_ext "SELECT (SELECT count(*) FROM tiny.config) || ' ' || (SELECT count(*) FROM tiny.allcfg) || ' ' || (SELECT count(*) FROM tiny.sub) || ' ' || (SELECT count(*) FROM tiny.plain)")"
  ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_ext SYNC"; restore_ch_dst -s="$w/p.dbschema" -d="$w/p.dbdata"
  expect_eq "pg-extension (portable into ClickHouse)" "$want" "$(ch_q $IT_NAME-ch-dst "SELECT (SELECT count() FROM it_ext.config) || ' ' || (SELECT count() FROM it_ext.allcfg) || ' ' || (SELECT count() FROM it_ext.sub) || ' ' || (SELECT count() FROM it_ext.plain)")"
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_ext SYNC"
  ext_dst; pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_ext" >/dev/null; pg_q $IT_NAME-pg-dst it_ext "CREATE EXTENSION it_ext" >/dev/null
  rc_is "pg-extension (portable, the extension is there)" 4 "leave the table out with --exclude-table" restore_pg_dst -s="$w/p.dbschema" -d="$w/p.dbdata"

  # A dump by the older dbdr has the extension's tables, with all rows. It is
  # restored with --resume: each run gets past one table that is there.
  if [ -n "${IT_OLD_DBDR:-}" ]; then
    "$IT_OLD_DBDR" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable -db=it_ext --only=data -fmt=native --schema-output="$w/old.sql" -o="$w/old.zip" 2>/dev/null
    ext_dst; local n=0 rc out
    while n=$((n + 1)); do
      rc=0; out="$(restore_pg_dst -s="$w/old.sql" -d="$w/old.zip" --resume="$w/old.state" 2>&1)" || rc=$?
      if [ $rc = 0 ] || [ $n = 40 ]; then break; fi
      if [ $rc = 4 ] && [[ "$out" == *"TRUNCATE it if"* ]]; then
        pg_q $IT_NAME-pg-dst it_ext "TRUNCATE tiny.config, tiny.allcfg, tiny.sub, tiny.plain CASCADE" >/dev/null
      elif [[ "$out" != *"already exists"* ]]; then echo "$out" | tail -4 >&2; break; fi
    done
    [ $rc = 0 ] || { echo "FAIL pg-extension: the older dump was not restored in $n runs" >&2; echo "$out" | tail -4 >&2; return 1; }
    echo "ok   pg-extension (a dump by the older dbdr, in $n runs)"
    expect_eq "pg-extension (a dump by the older dbdr, rows)" "$(ext_rows $IT_NAME-pg-src)" "$(ext_rows $IT_NAME-pg-dst)"
  else echo "skip pg-extension (an older dbdr, IT_OLD_DBDR): not given"; fi
  pg_done it_ext it_ext_app it_ext_reader
}

# A managed server: somebody else made the database, a schema and the
# extensions, and the login may only create. What it may not do to those is a
# warning, and so is what an older server does not know.
own_comments() { pg_q "$1" it_own "SELECT string_agg(x, ', ' ORDER BY x COLLATE \"C\") FROM (SELECT i.type || ' ' || i.identity AS x FROM pg_description d, LATERAL pg_identify_object(d.classoid, d.objoid, d.objsubid) i WHERE d.description LIKE 'ours%' AND d.classoid NOT IN ('pg_namespace'::regclass, 'pg_extension'::regclass, 'pg_constraint'::regclass)) t" | tr -d '\r'; }
own_rows() { pg_q "$1" it_own "SELECT cnt(*) || ' ' || \"odd()\"(id) || ' ' || many(1, id) || ' ' || anyof(ARRAY[id])::text || ' ' || nextval('u_id_seq') FROM u" | tr -d '\r'; }
case_pg-not-owner() {
  local w="$WORK/own" c src18 dst18 want; rm -rf "$w"; mkdir -p "$w"
  pg_done it_own it_own_app it_own_reader it_own_cloud
  pg_fresh it_own
  pg_roles_fresh it_own_app it_own_reader
  pg_q $IT_NAME-pg-src postgres "CREATE ROLE it_own_cloud" >/dev/null
  src18="$(pg_q $IT_NAME-pg-src postgres "SELECT current_setting('server_version_num')::int >= 180000" | tr -d '\r')"
  dst18="$(pg_q $IT_NAME-pg-dst postgres "SELECT current_setting('server_version_num')::int >= 180000" | tr -d '\r')"
  pg_load $IT_NAME-pg-src it_own <<'SQL'
CREATE EXTENSION citext; CREATE EXTENSION pg_stat_statements;
CREATE SCHEMA made; CREATE TABLE made.t (id int); COMMENT ON TABLE made.t IS 'ours';
COMMENT ON DATABASE it_own IS 'ours'; COMMENT ON SCHEMA public IS 'ours'; COMMENT ON SCHEMA made IS 'ours'; COMMENT ON EXTENSION citext IS 'ours';
-- As a managed service does, with a role that other servers do not have.
GRANT SELECT ON pg_stat_statements TO it_own_cloud WITH GRANT OPTION;
CREATE AGGREGATE cnt(*) (SFUNC = int8inc, STYPE = int8, INITCOND = '0');
CREATE AGGREGATE "odd()"(int) (SFUNC = int4pl, STYPE = int);
CREATE FUNCTION addup(int, VARIADIC int[]) RETURNS int LANGUAGE sql AS 'SELECT $1 + $2[1] + $2[2]';
CREATE AGGREGATE many(VARIADIC int[]) (SFUNC = addup, STYPE = int, INITCOND = '0');
CREATE AGGREGATE anyof(anycompatiblearray) (SFUNC = array_cat, STYPE = anycompatiblearray);
CREATE AGGREGATE mid(float8 ORDER BY anyelement) (SFUNC = ordered_set_transition, STYPE = internal, FINALFUNC = percentile_disc_final, FINALFUNC_EXTRA);
CREATE FUNCTION fnone() RETURNS int LANGUAGE sql AS 'SELECT 1'; CREATE FUNCTION fsome(a int, OUT b int, VARIADIC c text[]) LANGUAGE sql AS 'SELECT 1';
CREATE PROCEDURE pnone() LANGUAGE sql AS 'SELECT 1'; CREATE PROCEDURE pout(a int, OUT b int, INOUT c text) LANGUAGE sql AS 'SELECT 1, ''x''';
COMMENT ON AGGREGATE cnt(*) IS 'ours'; COMMENT ON AGGREGATE "odd()"(int) IS 'ours'; COMMENT ON AGGREGATE many(VARIADIC int[]) IS 'ours'; COMMENT ON AGGREGATE anyof(anycompatiblearray) IS 'ours';
COMMENT ON AGGREGATE mid(float8 ORDER BY anyelement) IS 'left out';
COMMENT ON FUNCTION fnone() IS 'ours'; COMMENT ON FUNCTION fsome(int, text[]) IS 'ours'; COMMENT ON PROCEDURE pnone() IS 'ours'; COMMENT ON PROCEDURE pout(int, text) IS 'ours';
DO $$ DECLARE r text; BEGIN FOR r IN SELECT oid::regprocedure FROM pg_proc WHERE pronamespace = 'public'::regnamespace AND proname IN ('cnt', 'odd()', 'many', 'anyof', 'addup', 'fnone', 'fsome', 'pnone', 'pout') LOOP
  EXECUTE 'ALTER ROUTINE ' || r || ' OWNER TO it_own_reader'; EXECUTE 'REVOKE EXECUTE ON ROUTINE ' || r || ' FROM PUBLIC'; EXECUTE 'GRANT EXECUTE ON ROUTINE ' || r || ' TO it_own_app'; END LOOP; END $$;
CREATE UNLOGGED TABLE u (id serial PRIMARY KEY, v text COMPRESSION lz4); INSERT INTO u (v) VALUES ('a'), ('b');
CREATE TYPE zz AS ENUM ('last'); COMMENT ON TYPE zz IS 'ours';
SQL
  if [ $src18 = t ]; then pg_load $IT_NAME-pg-src it_own <<'SQL'
CREATE TABLE nn (a int CONSTRAINT a_there NOT NULL NO INHERIT, b int, c int CONSTRAINT "c there" NOT NULL) WITH (fillfactor = 70, autovacuum_vacuum_max_threshold = 99);
ALTER TABLE nn ADD CONSTRAINT b_there NOT NULL b NOT VALID;
COMMENT ON CONSTRAINT a_there ON nn IS 'ours'; INSERT INTO nn VALUES (1, 2, 3);
SQL
  fi
  # Before 18 a child must have the NOT NULL of its parent.
  [ $src18$dst18 != tt ] || pg_q $IT_NAME-pg-src it_own "CREATE TABLE nn_kid () INHERITS (nn)" >/dev/null
  want="$(own_comments $IT_NAME-pg-src)"
  dbdr_pg_src -db=it_own --only=data -fmt=native --schema-output="$w/x.sql" -o="$w/x.zip"
  local nn="SELECT string_agg(conrelid::regclass || ' ' || conname || ' ' || connoinherit || ' ' || convalidated, ', ' ORDER BY conrelid::regclass::text, conname) FROM pg_constraint WHERE contype = 'n' AND conrelid = 'nn'::regclass"
  local plain="SELECT string_agg(attname || ' ' || attnotnull, ', ' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 'nn'::regclass AND attnum > 0"

  # A superuser: owners and grants too, and pg_dump sees no difference.
  own_dump() { docker exec "$1" pg_dump -U postgres --schema-only it_own | grep -v -E '^\\(un)?restrict |^--|it_own_cloud|^$'; }
  restore_pg_dst -s="$w/x.sql" -d="$w/x.zip" 2>"$w/s.err" || { cat "$w/s.err" >&2; return 1; }
  expect_eq "pg-not-owner (superuser, comments)" "$want" "$(own_comments $IT_NAME-pg-dst)"
  if [ $src18 = $dst18 ]; then
    # nn_kid is made with INHERITS, and mid is on the list of what is left out.
    expect_eq "pg-not-owner (superuser: only the role that is not there)" 1 "$(grep -c '^warning: not applied' "$w/s.err")"
    grep -q 'role "it_own_cloud" does not exist' "$w/s.err"
    pg_q $IT_NAME-pg-src it_own "DROP TABLE IF EXISTS nn_kid; DROP AGGREGATE mid(float8 ORDER BY anyelement)" >/dev/null; pg_q $IT_NAME-pg-dst it_own "DROP TABLE IF EXISTS nn_kid" >/dev/null
    compare "pg-not-owner (superuser, pg_dump of source and restore)" "$(own_dump $IT_NAME-pg-src)" "$(own_dump $IT_NAME-pg-dst)"
  fi

  # The login that owns nothing that was there before.
  pg_q $IT_NAME-pg-dst postgres "DROP DATABASE it_own WITH (FORCE)" >/dev/null; pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_own" >/dev/null
  pg_q $IT_NAME-pg-dst it_own "CREATE EXTENSION citext; CREATE EXTENSION pg_stat_statements; CREATE SCHEMA made; GRANT CREATE ON DATABASE it_own TO it_own_app; GRANT ALL ON SCHEMA public, made TO it_own_app" >/dev/null
  "$WORK/dbdr" restore -e=postgres -un=it_own_app -pn="$PG_DST" --tls=disable -s="$w/x.sql" -d="$w/x.zip" --no-owner --no-privileges 2>"$w/a.err" || { cat "$w/a.err" >&2; return 1; }
  for c in "must be owner of database" "must be owner of schema public" "must be owner of schema made" "must be owner of extension citext"; do
    grep -qF "$c" "$w/a.err" || { echo "FAIL pg-not-owner: no warning: $c" >&2; cat "$w/a.err" >&2; return 1; }
  done
  expect_eq "pg-not-owner (every other comment is there)" "$want" "$(own_comments $IT_NAME-pg-dst)"
  expect_eq "pg-not-owner (aggregates, and the next number of an unlogged sequence)" "$(own_rows $IT_NAME-pg-src)" "$(own_rows $IT_NAME-pg-dst)"
  expect_eq "pg-not-owner (unlogged, lz4)" "u u l" "$(pg_q $IT_NAME-pg-dst it_own "SELECT (SELECT relpersistence::text FROM pg_class WHERE relname = 'u') || ' ' || (SELECT relpersistence::text FROM pg_class WHERE relname = 'u_id_seq') || ' ' || (SELECT attcompression::text FROM pg_attribute WHERE attrelid = 'u'::regclass AND attname = 'v')" | tr -d '\r')"
  if [ $src18 = t ] && [ $dst18 = t ]; then
    expect_eq "pg-not-owner (NOT NULL of PostgreSQL 18)" "nn a_there true true, nn b_there false false, nn c there false true" "$(pg_q $IT_NAME-pg-dst it_own "$nn" | tr -d '\r')"
    expect_eq "pg-not-owner (warnings)" 4 "$(grep -c '^warning: not applied' "$w/a.err")"
  elif [ $src18 = t ]; then
    expect_eq "pg-not-owner (from 18 to an older server: columns)" "a true, b false, c true" "$(pg_q $IT_NAME-pg-dst it_own "$plain" | tr -d '\r')"
    for c in 'ALTER CONSTRAINT "a_there" NO INHERIT' 'NOT NULL b NOT VALID' 'autovacuum_vacuum_max_threshold' 'COMMENT ON CONSTRAINT a_there'; do
      grep "^warning: not applied" "$w/a.err" | grep -qF "$c" || { echo "FAIL pg-not-owner: no warning about $c" >&2; cat "$w/a.err" >&2; return 1; }
    done
    expect_eq "pg-not-owner (from 18 to an older server: warnings)" 8 "$(grep -c '^warning: not applied' "$w/a.err")"
  else
    expect_eq "pg-not-owner (warnings)" 4 "$(grep -c '^warning: not applied' "$w/a.err")"
  fi
  pg_done it_own it_own_app it_own_reader it_own_cloud
}

# Bug 0033: large objects. A row has the number of one and no more, so each
# must come back with its own number, with the bytes the server gives for it
# (not what dbdr reads), its owner, privileges and comment.
lo_sum() { # lo_sum <container> <database> -- as the server has the content
  pg_q "$1" "$2" "SELECT count(*), coalesce(sum(length(d)), 0), md5(coalesce(string_agg(oid || ' ' || encode(sha256(d), 'hex'), ',' ORDER BY oid), '')) FROM (SELECT oid, lo_get(oid) AS d FROM pg_largeobject_metadata) t"
}
lo_meta() { # lo_meta <container> <database> -- owner, privileges, comment
  pg_q "$1" "$2" "SELECT oid || ' ' || pg_get_userbyid(lomowner) || ' [' || coalesce((SELECT string_agg(CASE WHEN a.grantee = 0 THEN 'public' ELSE quote_ident(pg_get_userbyid(a.grantee)) END || ' ' || a.privilege_type || ' ' || a.is_grantable, ', ' ORDER BY a.grantee = 0, pg_get_userbyid(a.grantee) COLLATE \"C\", a.privilege_type) FROM aclexplode(coalesce(lomacl, acldefault('L', lomowner))) a), '') || '] ' || coalesce(obj_description(oid, 'pg_largeobject'), '-') FROM pg_largeobject_metadata WHERE oid < 100000 OR oid > 2000000000 ORDER BY oid"
}
lo_drop_dst() { local d; for d in "$@"; do pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS $d WITH (FORCE)" >/dev/null; done; }
# lo_flip <zip> <entry> <offset in its content> -- changes one byte of an
# entry that is stored as it is.
lo_flip() { python3 - "$@" <<'PY'
import struct, sys, zipfile
path, name, at = sys.argv[1], sys.argv[2], int(sys.argv[3])
i = zipfile.ZipFile(path).getinfo(name)
assert i.compress_type == zipfile.ZIP_STORED
f = open(path, "r+b"); f.seek(i.header_offset + 26); n, x = struct.unpack("<HH", f.read(4))
p = i.header_offset + 30 + n + x + (at if at >= 0 else i.file_size + at); f.seek(p); b = f.read(1); f.seek(p); f.write(bytes([b[0] ^ 1]))
PY
}
# lo_manifest <manifest> <expression on m, its first database's large objects>
lo_manifest() { python3 -c 'import json, sys; m = json.load(open(sys.argv[1])); l = m["databases"][0].get("large_objects"); print(eval(sys.argv[2]))' "$1" "$2"; }
# lo_stop <state file> <command...> -- runs a dump and kills it when its state
# says that the large objects are written and the database is not finished.
# That is a short moment, so it is tried again.
lo_stop() { python3 - "$@" <<'PY'
import glob, json, os, signal, subprocess, sys
state, cmd = sys.argv[1], sys.argv[2:]
def read():
    try: return json.load(open(state))
    except (FileNotFoundError, ValueError): return {}
for _ in range(20):
    for f in glob.glob(state + "*"): os.remove(f)
    p = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    while p.poll() is None and not read().get("finished_large_objects"): pass
    if p.poll() is None: p.send_signal(signal.SIGKILL)
    p.wait(); s = read()
    if s.get("finished_large_objects") and not s.get("finished_databases"): sys.exit()
sys.exit("the dump was never caught between its large objects and its end")
PY
}
lo_as() { local r="$1" p="$2"; shift 2; "$WORK/dbdr" -e=postgres -un="$r" -pn="$p" --tls=disable "$@"; }
lo_restore_as() { local r="$1"; shift; "$WORK/dbdr" restore -e=postgres -un="$r" -pn="$PG_DST" --tls=disable "$@"; }

case_pg-large-objects() {
  local d="$WORK/lo" k="$WORK/lo-keys" all want meta n dst18 roles="it_lo_app it_lo_reader it_lo_heir it_lo_apart it_lo_all it_lo_maker"
  rm -rf "$d"; mkdir -p "$d"; enc_keys "$k"
  pg_done it_lo; pg_done it_lo2; pg_done it_lo3 $roles '"it lo ""x"'
  pg_fresh it_lo; pg_roles_fresh $roles
  for n in $IT_NAME-pg-src $IT_NAME-pg-dst; do pg_q $n postgres 'CREATE ROLE "it lo ""x"; GRANT it_lo_app TO it_lo_heir WITH INHERIT TRUE, SET FALSE; GRANT it_lo_app TO it_lo_apart WITH INHERIT FALSE, SET TRUE; GRANT pg_read_all_data TO it_lo_all; ALTER ROLE it_lo_maker CREATEROLE CREATEDB' >/dev/null; done
  dst18="$(pg_q $IT_NAME-pg-dst postgres "SELECT current_setting('server_version_num')::int >= 180000")"
  # What a page, a piece of 1 MiB and a transaction can get wrong: no bytes,
  # fewer than a page, gaps in front, between and as whole pieces, zeros at
  # the end, exactly a piece, more than a transaction, the highest numbers.
  pg_load $IT_NAME-pg-src it_lo <<'SQL'
CREATE TABLE docs (id int PRIMARY KEY, body oid, note text);
SELECT lo_create(20001);
SELECT lo_from_bytea(20002, '\x0001020304');
SELECT lo_from_bytea(20003, '\x0102030405'), lo_put(20003, 5000, 'after a gap');
SELECT lo_create(20004), lo_put(20004, 3000000, 'x');
SELECT lo_from_bytea(20005, decode(repeat('00', 2097162), 'hex'));
SELECT lo_from_bytea(20006, 'x' || decode(repeat('00', 1048580), 'hex'));
SELECT lo_from_bytea(20007, decode(repeat('ab', 1048576), 'hex'));
SELECT lo_from_bytea(20008, decode(repeat('cd', 2048), 'hex'));
SELECT lo_from_bytea(20009, (SELECT string_agg(sha512(g::text::bytea), '' ORDER BY g) FROM generate_series(1, 400000) g));
SELECT lo_from_bytea(2147483648, 'high'), lo_from_bytea(4294967295, 'highest');
-- Truncated in the middle of a page.
SELECT lo_from_bytea(20010, decode(repeat('ef', 10000), 'hex'));
DO $$ DECLARE f int; BEGIN f := lo_open(20010, 131072 | 262144); PERFORM lo_truncate(f, 5000); PERFORM lo_close(f); END $$;
SELECT count(lo_from_bytea(100000 + g, sha256(g::text::bytea))) FROM generate_series(1, 2500) g;
INSERT INTO docs SELECT row_number() OVER (ORDER BY oid), oid FROM pg_largeobject_metadata;
ALTER LARGE OBJECT 20001 OWNER TO it_lo_app; ALTER LARGE OBJECT 20002 OWNER TO it_lo_app; ALTER LARGE OBJECT 20003 OWNER TO "it lo ""x"; ALTER LARGE OBJECT 20009 OWNER TO it_lo_app; ALTER LARGE OBJECT 4294967295 OWNER TO it_lo_app;
GRANT SELECT ON LARGE OBJECT 20001 TO PUBLIC; GRANT SELECT, UPDATE ON LARGE OBJECT 20002 TO it_lo_reader WITH GRANT OPTION; GRANT UPDATE ON LARGE OBJECT 20003 TO it_lo_reader;
GRANT SELECT ON LARGE OBJECT 20009 TO "it lo ""x"; REVOKE ALL ON LARGE OBJECT 20004 FROM postgres; REVOKE UPDATE ON LARGE OBJECT 20005 FROM postgres;
COMMENT ON LARGE OBJECT 20001 IS 'it''s
two \ lines'; COMMENT ON LARGE OBJECT 20006 IS 'plain';
SQL
  want="$(lo_sum $IT_NAME-pg-src it_lo)"; meta="$(lo_meta $IT_NAME-pg-src it_lo)"
  local dump=(dbdr_pg_src -db=it_lo --only=data -fmt=native) back=(restore_pg_dst -s="$d/s.sql")
  "${dump[@]}" --manifest-checksums --schema-output="$d/s.sql" -o="$d/a.zip" --result-json="$d/r.json" 2>"$d/err"
  expect_eq "pg-large-objects (manifest)" "7 2 2512 False" "$(lo_manifest "$d/a.zip.manifest.json" "m['format_version'], m['manifest_version'], l['count'], 'large object' in str(m['databases'][0].get('left_out'))" | tr -d '(),')"
  grep -q '"large_objects"' "$d/r.json"; ! grep -q "large object (" "$d/err"
  "${back[@]}" -d="$d/a.zip"
  compare "pg-large-objects (content, as the server has it)" "$want" "$(lo_sum $IT_NAME-pg-dst it_lo)"
  compare "pg-large-objects (owners, privileges, comments)" "$meta" "$(lo_meta $IT_NAME-pg-dst it_lo)"
  expect_eq "pg-large-objects (every row has its object)" 0 "$(pg_q $IT_NAME-pg-dst it_lo "SELECT count(*) FROM docs WHERE body NOT IN (SELECT oid FROM pg_largeobject_metadata)")"
  local v=(verify_ "$d/a.zip.manifest.json" -pn="$PG_DST" --tls=disable)
  rc_is "pg-large-objects (verify)" 0 "ok   large objects of it_lo: 2512 with" "${v[@]}" -un=postgres
  rc_is "pg-large-objects (verify, a member of pg_read_all_data)" 0 "checksum as recorded" "${v[@]}" -un=it_lo_all
  pg_q $IT_NAME-pg-dst it_lo "GRANT SELECT ON ALL TABLES IN SCHEMA public TO it_lo_reader" >/dev/null
  rc_is "pg-large-objects (verify by a login that may not read all)" 7 "large objects of it_lo: not compared: the login may not read" "${v[@]}" -un=it_lo_reader
  pg_q $IT_NAME-pg-dst it_lo "SELECT lo_put(20005, 2000000, '\\x01')" >/dev/null
  rc_is "pg-large-objects (verify: one byte changed)" 7 "the content differs" "${v[@]}" -un=postgres
  if [ -n "${IT_OLD_DBDR:-}" ]; then
    rc_is "pg-large-objects (an older dbdr restores)" 6 "version" "$IT_OLD_DBDR" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable -d="$d/a.zip"
    rc_is "pg-large-objects (an older dbdr verifies)" 6 "manifest version" "$IT_OLD_DBDR" verify "$d/a.zip.manifest.json" -un=postgres -pn="$PG_DST" --tls=disable
    rc_is "pg-large-objects (an older dbdr makes an increment)" 1 "manifest version" "$IT_OLD_DBDR" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable -db=it_lo --only=data -fmt=native --base="$d/a.zip.manifest.json" -o="$d/no.zip"
  else echo "skip pg-large-objects (an older dbdr, IT_OLD_DBDR): not given"; fi

  # Dropping the tables leaves the objects. What the refusal advises works.
  pg_q $IT_NAME-pg-dst it_lo "DROP TABLE docs" >/dev/null
  rc_is "pg-large-objects (a second restore, tables dropped)" 4 "2512 large object(s) with a number that the dump also has: 20001, 20002" "${back[@]}" -d="$d/a.zip"
  expect_eq "pg-large-objects (nothing was changed)" "0" "$(pg_q $IT_NAME-pg-dst it_lo "SELECT count(*) FROM pg_class WHERE relname = 'docs'")"
  n=0; while [ -n "$(pg_q $IT_NAME-pg-dst it_lo "SELECT lo_unlink(oid) FROM (SELECT oid FROM pg_largeobject_metadata LIMIT 1000) AS o")" ]; do n=$((n + 1)); done
  expect_eq "pg-large-objects (lo_unlink in steps)" 3 "$n"
  pg_q $IT_NAME-pg-dst it_lo "SELECT lo_from_bytea(1234567, 'somebody else''s')" >/dev/null
  rc_is "pg-large-objects (dry run of a restore)" 0 "no number of a large object" "${back[@]}" -d="$d/a.zip" --dry-run
  "${back[@]}" -d="$d/a.zip"
  expect_eq "pg-large-objects (beside others)" 2513 "$(pg_q $IT_NAME-pg-dst it_lo "SELECT count(*) FROM pg_largeobject_metadata")"
  rc_is "pg-large-objects (dry run, numbers taken)" 4 "2512 large object(s)" restore_pg_dst -d="$d/a.zip" --append --dry-run
  lo_drop_dst it_lo

  # Who may read. The two ways to read give the same.
  pg_q $IT_NAME-pg-src it_lo "GRANT SELECT ON docs TO PUBLIC" >/dev/null
  rc_is "pg-large-objects (a member that does not inherit)" 4 "may not read 2511 of the 2512" lo_as it_lo_apart "$PG_SRC" -db=it_lo --only=data -fmt=native -o="$d/no.zip"
  rc_is "pg-large-objects (a member that inherits)" 4 "may not read 2508 of the 2512" lo_as it_lo_heir "$PG_SRC" -db=it_lo --only=data -fmt=native -o="$d/no.zip"
  rc_is "pg-large-objects (dry run)" 4 "may not read 2508 of the 2512" lo_as it_lo_heir "$PG_SRC" -db=it_lo --only=data -fmt=native -o="$d/no.zip" --dry-run
  [ -z "$(ls "$d"/no.zip* 2>/dev/null)" ] || { echo "FAIL pg-large-objects: a refused dump wrote a file" >&2; return 1; }
  lo_as it_lo_all "$PG_SRC" -db=it_lo --only=data -fmt=native --manifest-checksums -o="$d/all.zip"
  pg_q $IT_NAME-pg-src it_lo "DO \$\$ DECLARE o oid; BEGIN FOR o IN SELECT oid FROM pg_largeobject_metadata LOOP EXECUTE 'GRANT SELECT ON LARGE OBJECT ' || o || ' TO it_lo_heir'; END LOOP; END \$\$" >/dev/null
  lo_as it_lo_heir "$PG_SRC" -db=it_lo --only=data -fmt=native --manifest-checksums -o="$d/heir.zip"
  for n in all heir; do expect_eq "pg-large-objects (checksum, read as $n)" "$(lo_manifest "$d/a.zip.manifest.json" "l['checksum'], l['bytes']")" "$(lo_manifest "$d/$n.zip.manifest.json" "l['checksum'], l['bytes']")"; done
  pg_q $IT_NAME-pg-src it_lo "DO \$\$ DECLARE o oid; BEGIN FOR o IN SELECT oid FROM pg_largeobject_metadata LOOP EXECUTE 'REVOKE SELECT ON LARGE OBJECT ' || o || ' FROM it_lo_heir'; END LOOP; END \$\$" >/dev/null
  pg_q $IT_NAME-pg-src postgres "ALTER DATABASE it_lo SET lo_compat_privileges = on" >/dev/null
  lo_as it_lo_reader "$PG_SRC" -db=it_lo --only=data -fmt=native --manifest-checksums -o="$d/compat.zip"
  expect_eq "pg-large-objects (lo_compat_privileges)" "$(lo_manifest "$d/a.zip.manifest.json" "l['checksum']")" "$(lo_manifest "$d/compat.zip.manifest.json" "l['checksum']")"
  pg_q $IT_NAME-pg-src postgres "ALTER DATABASE it_lo RESET lo_compat_privileges" >/dev/null
  echo "ok   pg-large-objects (every way to read gives the same)"

  # Who may create: a member without the SET option may not, whatever it
  # inherits, and a role that made another is such a member.
  pg_load $IT_NAME-pg-src it_lo <<'SQL'
CREATE TABLE one (id int); INSERT INTO one VALUES (1);
SQL
  pg_fresh it_lo2; pg_q $IT_NAME-pg-src it_lo2 "SELECT lo_from_bytea(30001, 'app''s'); ALTER LARGE OBJECT 30001 OWNER TO it_lo_app; REVOKE ALL ON LARGE OBJECT 30001 FROM it_lo_app; GRANT SELECT ON LARGE OBJECT 30001 TO it_lo_reader; COMMENT ON LARGE OBJECT 30001 IS 'c'" >/dev/null
  dbdr_pg_src -db=it_lo2 --only=data -fmt=native -o="$d/two.zip"
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_lo2" >/dev/null
  rc_is "pg-large-objects (restore by a member without SET)" 4 "it_lo_app" lo_restore_as it_lo_heir -d="$d/two.zip"
  lo_restore_as it_lo_apart -d="$d/two.zip"
  expect_eq "pg-large-objects (restore by a member that does not inherit)" "$(lo_meta $IT_NAME-pg-src it_lo2)" "$(lo_meta $IT_NAME-pg-dst it_lo2)"
  lo_drop_dst it_lo2; pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_lo2" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "DROP ROLE it_lo_app" >/dev/null
  rc_is "pg-large-objects (the owner is no role of the server)" 4 "it_lo_app" restore_pg_dst -d="$d/two.zip"
  docker exec $IT_NAME-pg-dst psql -X -v ON_ERROR_STOP=1 -U it_lo_maker -d it_lo2 -Atc "CREATE ROLE it_lo_app LOGIN" >/dev/null
  rc_is "pg-large-objects (restore by a CREATEROLE login that made the owner)" 4 "it_lo_app" lo_restore_as it_lo_maker -d="$d/two.zip"
  expect_eq "pg-large-objects (none is there)" 0 "$(pg_q $IT_NAME-pg-dst it_lo2 "SELECT count(*) FROM pg_largeobject_metadata")"
  lo_restore_as it_lo_maker -d="$d/two.zip" --no-owner
  expect_eq "pg-large-objects (--no-owner)" "30001 it_lo_maker [it_lo_maker SELECT false, it_lo_maker UPDATE false, it_lo_reader SELECT false] c" "$(lo_meta $IT_NAME-pg-dst it_lo2)"
  pg_q $IT_NAME-pg-dst it_lo2 "SELECT lo_unlink(30001)" >/dev/null
  lo_restore_as it_lo_maker -d="$d/two.zip" --no-owner --no-privileges
  expect_eq "pg-large-objects (--no-owner --no-privileges)" "30001 it_lo_maker [it_lo_maker SELECT false, it_lo_maker UPDATE false] c" "$(lo_meta $IT_NAME-pg-dst it_lo2)"
  lo_drop_dst it_lo2
  echo "ok   pg-large-objects (restores by logins that are no superuser)"

  # Default privileges for large objects (PostgreSQL 18), those of the
  # owner itself among them, do not show in what is restored.
  if [ $dst18 = t ]; then
    pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_lo" >/dev/null
    pg_q $IT_NAME-pg-dst it_lo "ALTER DEFAULT PRIVILEGES FOR ROLE it_lo_app GRANT ALL ON LARGE OBJECTS TO it_lo_reader, PUBLIC; ALTER DEFAULT PRIVILEGES FOR ROLE it_lo_app REVOKE ALL ON LARGE OBJECTS FROM it_lo_app; ALTER DEFAULT PRIVILEGES FOR ROLE postgres GRANT SELECT ON LARGE OBJECTS TO it_lo_reader" >/dev/null
    restore_pg_dst -s="$d/s.sql" -d="$d/a.zip" 2>"$d/err" || { cat "$d/err" >&2; return 1; }
    compare "pg-large-objects (default privileges, content)" "$want" "$(lo_sum $IT_NAME-pg-dst it_lo)"
    compare "pg-large-objects (default privileges, privileges)" "$meta" "$(lo_meta $IT_NAME-pg-dst it_lo)"
    lo_drop_dst it_lo
  else echo "skip pg-large-objects (default privileges for large objects): PostgreSQL 18 has them"; fi

  # What is left out is named, everywhere.
  rc_is "pg-large-objects (--include-table)" 0 "large object (2512): not with --include-table, unless --large-objects=all" "${dump[@]}" --include-table=docs -o="$d/t.zip"
  expect_eq "pg-large-objects (left out, manifest)" "None True" "$(lo_manifest "$d/t.zip.manifest.json" "str(l) + ' ' + str('large object (2512)' in str(m['databases'][0]['left_out']))")"
  rc_is "pg-large-objects (restore names what the dump left out)" 0 "large object (2512)" restore_pg_dst -s="$d/s.sql" -d="$d/t.zip"; lo_drop_dst it_lo
  rc_is "pg-large-objects (--large-objects=none)" 0 "large object (2512) (--large-objects=none)" "${dump[@]}" --large-objects=none -o="$d/t.zip"
  rc_is "pg-large-objects (portable)" 0 "large object (2512): --format=native" dbdr_pg_src -db=it_lo --only=data -fmt=portable -o="$d/p.dbdata"
  rc_is "pg-large-objects (schema alone, --strict-schema)" 0 "large object (2512): rows" dbdr_pg_src -db=it_lo --only=schema --strict-schema -o="$d/only.sql"
  grep -q "they are rows: large object (2512)" "$d/only.sql"
  rc_is "pg-large-objects (dry run)" 0 "may read all 2512" "${dump[@]}" -o="$d/t2.zip" --dry-run
  rc_is "pg-large-objects (dry run, portable)" 0 "large object (2512)" dbdr_pg_src -db=it_lo --only=data -fmt=portable -o="$d/p2.dbdata" --dry-run
  rc_is "pg-large-objects (restore without them)" 0 "2512 large object(s) of database" "${back[@]}" -d="$d/a.zip" --large-objects=none
  expect_eq "pg-large-objects (none loaded)" 0 "$(pg_q $IT_NAME-pg-dst it_lo "SELECT count(*) FROM pg_largeobject_metadata")"
  lo_drop_dst it_lo

  # A database without a table; and several, one of them with objects.
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_lo2" >/dev/null
  restore_pg_dst -d="$d/two.zip"
  compare "pg-large-objects (no tables)" "$(lo_sum $IT_NAME-pg-src it_lo2)" "$(lo_sum $IT_NAME-pg-dst it_lo2)"
  lo_drop_dst it_lo2; pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_lo2" >/dev/null
  rc_is "pg-large-objects (no tables, portable)" 0 "large object (1)" dbdr_pg_src -db=it_lo2 --only=data -fmt=portable -o="$d/p3.dbdata"
  rc_is "pg-large-objects (no tables, left out)" 0 "large object (1)" dbdr_pg_src -db=it_lo2 --only=data -fmt=native --large-objects=none -o="$d/n3.zip"
  pg_fresh it_lo3; pg_q $IT_NAME-pg-src it_lo3 "CREATE TABLE t (id int); INSERT INTO t VALUES (1)" >/dev/null
  dbdr_pg_src -db=it_lo2,it_lo3 --only=data -fmt=native --schema-output="$d/m.sql" -o="$d/m.zip"
  lo_drop_dst it_lo2; for n in it_lo2 it_lo3; do restore_pg_dst -s="$d/m_$n.sql" -d="$d/m_$n.zip"; done
  compare "pg-large-objects (two databases)" "$(lo_sum $IT_NAME-pg-src it_lo2)" "$(lo_sum $IT_NAME-pg-dst it_lo2)"
  expect_eq "pg-large-objects (two databases, the other)" "0 1 1" "$(pg_q $IT_NAME-pg-dst it_lo3 "SELECT (SELECT count(*) FROM pg_largeobject_metadata) || ' ' || (SELECT count(*) FROM t)") $(python3 -c 'import json, sys, zipfile; print(json.loads(zipfile.ZipFile(sys.argv[1]).comment)["format_version"])' "$d/m_it_lo3.zip")"
  lo_drop_dst it_lo2 it_lo3

  # Encrypted: no checksum of the content is to be read in the manifest.
  "${dump[@]}" --manifest-checksums --compress=zip --encrypt-to="$k/pub/backup.pub" -o="$d/e.zip" --schema-output="$d/e.sql"
  expect_eq "pg-large-objects (encrypted: what the manifest says)" "bytes count" "$(lo_manifest "$d/e.zip.manifest.json" "' '.join(sorted(l))")"
  restore_pg_dst -s="$d/e.sql.enc" -d="$d/e.zip.enc" --decrypt-key="$k/backup.key"
  compare "pg-large-objects (encrypted, compressed)" "$want" "$(lo_sum $IT_NAME-pg-dst it_lo)"
  rc_is "pg-large-objects (encrypted, verify)" 0 "2512 with" verify_ "$d/e.zip.manifest.json" --decrypt-key="$k/backup.key" -un=postgres -pn="$PG_DST" --tls=disable
  lo_drop_dst it_lo

  # A byte that changed on disk, in the last object. All that was loaded
  # before its transaction is there, and going on finds it again.
  local st="$WORK/res.state"; rm -f "$st"*
  cp "$d/a.zip" "$d/bad.zip"; lo_flip "$d/bad.zip" it_lo/largeobjects.data -5
  rc_is "pg-large-objects (a flipped byte)" 6 "checksum" "${back[@]}" -d="$d/bad.zip" --resume="$st"
  expect_eq "pg-large-objects (a flipped byte: the last one is not there)" 0 "$(pg_q $IT_NAME-pg-dst it_lo "SELECT count(*) FROM pg_largeobject_metadata WHERE oid = 4294967295")"
  rc_is "pg-large-objects (a flipped byte, on resume)" 6 "checksum" "${back[@]}" -d="$d/bad.zip" --resume="$st"
  lo_drop_dst it_lo; rm -f "$st"*

  # A short statement_timeout of the database, with reads that take longer.
  pg_q $IT_NAME-pg-src postgres "ALTER DATABASE it_lo SET statement_timeout = '700ms'" >/dev/null
  "${dump[@]}" --max-rate=15MB -o="$d/slow.zip"
  pg_q $IT_NAME-pg-src postgres "ALTER DATABASE it_lo RESET statement_timeout" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_lo" >/dev/null; pg_q $IT_NAME-pg-dst postgres "ALTER DATABASE it_lo SET statement_timeout = '700ms'" >/dev/null
  restore_pg_dst -d="$d/slow.zip" --exclude-table=docs,one
  compare "pg-large-objects (a short statement_timeout)" "$want" "$(lo_sum $IT_NAME-pg-dst it_lo)"
  lo_drop_dst it_lo

  # The reply to a COMMIT is lost: the server is asked, and nothing is loaded
  # twice or left out.
  start_proxy "$PG_DST" drop-commit
  "$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PROXY" --tls=disable -s="$d/s.sql" -d="$d/a.zip" 2>"$d/err" || { cat "$d/err" >&2; return 1; }
  stop_proxy; grep -q "the connection was lost" "$d/err" || { echo "FAIL pg-large-objects: no COMMIT was cut" >&2; cat "$d/err" "$WORK/faultproxy.log" >&2; return 1; }
  compare "pg-large-objects (the reply to a COMMIT is lost)" "$want" "$(lo_sum $IT_NAME-pg-dst it_lo)"
  lo_drop_dst it_lo

  # Increments.
  local inc=(dbdr_pg_src --only=data -fmt=native) base="$d/f.zip.manifest.json"
  "${dump[@]}" --manifest-checksums -o="$d/f.zip"
  rc_is "pg-large-objects (an increment without them)" 4 "add --large-objects=all, or take a full dump" "${inc[@]}" -db=it_lo --base="$base" --large-objects=none -o="$d/no.zip"
  "${inc[@]}" -db=it_lo --base="$base" -o="$d/i1.zip" --schema-output="$d/i1.sql"
  expect_eq "pg-large-objects (increment, unchanged)" "none 2512" "$(lo_manifest "$d/i1.zip.manifest.json" "l['held'] + ' ' + str(l['count'])")"
  inc_size "$d/i1.zip" "$d/f.zip" "pg-large-objects (increment, unchanged)"
  restore_pg_dst -s="$d/i1.sql" -d="$d/f.zip" --increment="$d/i1.zip"
  compare "pg-large-objects (increment, unchanged)" "$want" "$(lo_sum $IT_NAME-pg-dst it_lo)"; lo_drop_dst it_lo
  pg_q $IT_NAME-pg-src it_lo "SELECT lo_unlink(20008); COMMENT ON LARGE OBJECT 20006 IS 'other'" >/dev/null
  "${inc[@]}" -db=it_lo --base="$d/i1.zip.manifest.json" -o="$d/i2.zip"
  restore_pg_dst -s="$d/i1.sql" -d="$d/f.zip" --increment="$d/i1.zip" --increment="$d/i2.zip"
  compare "pg-large-objects (increment, changed)" "$(lo_sum $IT_NAME-pg-src it_lo; lo_meta $IT_NAME-pg-src it_lo)" "$(lo_sum $IT_NAME-pg-dst it_lo; lo_meta $IT_NAME-pg-dst it_lo)"
  rc_is "pg-large-objects (increment, verify)" 0 "2511 with" verify_ "$d/i2.zip.manifest.json" -un=postgres -pn="$PG_DST" --tls=disable; lo_drop_dst it_lo
  pg_q $IT_NAME-pg-src it_lo "COMMENT ON LARGE OBJECT 20006 IS 'only this'" >/dev/null
  "${inc[@]}" -db=it_lo --base="$d/i2.zip.manifest.json" -o="$d/i3.zip"
  expect_eq "pg-large-objects (increment, a comment changed)" "True" "$(lo_manifest "$d/i3.zip.manifest.json" "l.get('held') != 'none'")"
  # Only objects in the base, and then none.
  "${inc[@]}" -db=it_lo2 --manifest-checksums -o="$d/b.zip"
  pg_q $IT_NAME-pg-src it_lo2 "SELECT lo_unlink(30001); CREATE TABLE late (id int)" >/dev/null
  "${inc[@]}" -db=it_lo2 --base="$d/b.zip.manifest.json" -o="$d/b1.zip" --schema-output="$d/b1.sql"
  expect_eq "pg-large-objects (increment, all gone)" 0 "$(lo_manifest "$d/b1.zip.manifest.json" "l['count']")"
  restore_pg_dst -s="$d/b1.sql" -d="$d/b.zip" --increment="$d/b1.zip"
  expect_eq "pg-large-objects (increment, all gone, restored)" 0 "$(pg_q $IT_NAME-pg-dst it_lo2 "SELECT count(*) FROM pg_largeobject_metadata")"; lo_drop_dst it_lo2
  echo "ok   pg-large-objects (increments)"

  # Interrupted. The dump: while large objects are read, and after they are
  # written. The restore: before, in and after a transaction.
  pg_load $IT_NAME-pg-src it_lo <<'SQL'
DROP TABLE one; CREATE TABLE wide (id int, v text); INSERT INTO wide SELECT g, repeat(md5(g::text), 30) FROM generate_series(1, 20000) g;
SELECT count(lo_from_bytea(200000 + g, (SELECT string_agg(sha512((g * 100000 + i)::text::bytea), '') FROM generate_series(1, 16000) i))) FROM generate_series(1, 40) g;
SQL
  want="$(lo_sum $IT_NAME-pg-src it_lo)"; meta="$(lo_meta $IT_NAME-pg-src it_lo)"
  local cmd=("$WORK/dbdr" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable -db=it_lo --only=data -fmt=native --resume="$st" -o="$d/k.zip" --schema-output="$d/k.sql")
  res_kill "pg-large-objects (dump killed in the large objects)" KILL "$st" "len(s['finished_tables']) == 2" "${cmd[@]}" --max-rate=15MB
  rc_is "pg-large-objects (going on with another --large-objects)" 4 "started differently" "${cmd[@]}" --large-objects=none
  "${cmd[@]}" 2>"$d/err" || { cat "$d/err" >&2; return 1; }
  # A table that is new, though the large objects are written already.
  pg_q $IT_NAME-pg-src it_lo3 "SELECT lo_from_bytea(5, 'five')" >/dev/null
  local late=("$WORK/dbdr" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable -db=it_lo3 --only=data -fmt=native --resume="$st" -o="$d/l.zip")
  lo_stop "$st" "${late[@]}"
  pg_q $IT_NAME-pg-src it_lo3 "CREATE TABLE since (id int, body oid)" >/dev/null
  rc_is "pg-large-objects (a table created before the resume)" 4 "since was created since" "${late[@]}"
  pg_q $IT_NAME-pg-src it_lo3 "DROP TABLE since" >/dev/null
  "${late[@]}"; pg_q $IT_NAME-pg-dst it_lo3 "DROP TABLE t" >/dev/null 2>&1 || pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_lo3" >/dev/null
  pg_q $IT_NAME-pg-dst it_lo3 "CREATE TABLE t (id int)" >/dev/null; restore_pg_dst -d="$d/l.zip"
  compare "pg-large-objects (a dump killed after the large objects)" "$(lo_sum $IT_NAME-pg-src it_lo3)" "$(lo_sum $IT_NAME-pg-dst it_lo3)"
  local load=("$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable -s="$d/k.sql" -d="$d/k.zip" --resume="$st")
  "${load[@]}"
  compare "pg-large-objects (a dump killed in the large objects)" "$want" "$(lo_sum $IT_NAME-pg-dst it_lo)"
  lo_drop_dst it_lo

  res_kill "pg-large-objects (restore killed in the tables)" KILL "$st" "'current' in s or len(s['finished_tables']) > 0" "${load[@]}" --max-rate=15MB
  res_kill "pg-large-objects (restore killed in the large objects)" KILL "$st" "len(s.get('large_objects', {})) > 0" "${load[@]}" --max-rate=15MB
  rc_is "pg-large-objects (restore going on with another --large-objects)" 4 "started differently" "${load[@]}" --large-objects=none
  "${load[@]}"
  compare "pg-large-objects (a restore killed twice)" "$want" "$(lo_sum $IT_NAME-pg-dst it_lo)"
  compare "pg-large-objects (a restore killed twice, owners, privileges, comments)" "$meta" "$(lo_meta $IT_NAME-pg-dst it_lo)"
  lo_drop_dst it_lo

  # A number that something else takes between the check and the load, with
  # an object of the same size: it is not ours, now or when going on.
  "${load[@]}" --max-rate=15MB >"$WORK/res.log" 2>&1 & local pid=$! rc=0
  while [ "$(res_state "$st" "'current' in s or len(s['finished_tables']) > 0")" != True ]; do kill -0 $pid || { cat "$WORK/res.log" >&2; return 1; }; sleep 0.05; done
  pg_q $IT_NAME-pg-dst it_lo "SELECT lo_from_bytea(20003, decode(repeat('77', 5011), 'hex'))" >/dev/null
  wait $pid || rc=$?
  expect_eq "pg-large-objects (taken after the check: exit status)" 4 $rc
  grep -q "was created here while the restore ran" "$WORK/res.log"
  rc_is "pg-large-objects (taken after the check, on resume)" 4 "1 large object(s) with a number that the dump also has: 20003" "${load[@]}"
  expect_eq "pg-large-objects (taken after the check: it is as it was)" t "$(pg_q $IT_NAME-pg-dst it_lo "SELECT lo_get(20003) = decode(repeat('77', 5011), 'hex')")"
  pg_q $IT_NAME-pg-dst it_lo "SELECT lo_unlink(20003)" >/dev/null
  "${load[@]}"
  compare "pg-large-objects (after it was removed)" "$want" "$(lo_sum $IT_NAME-pg-dst it_lo)"
  lo_drop_dst it_lo
  # Something else removes one that was loaded.
  res_kill "pg-large-objects (restore killed)" KILL "$st" "any(l['last_oid'] > 0 for l in s.get('large_objects', {}).values())" "${load[@]}" --max-rate=15MB
  pg_q $IT_NAME-pg-dst it_lo "SELECT lo_unlink(20002)" >/dev/null
  rc_is "pg-large-objects (a loaded one was removed)" 4 "are no longer there" "${load[@]}"
  rm -f "$st"*; lo_drop_dst it_lo

  # Others change and remove objects while the dump runs: it is of one moment.
  dbdr_pg_src -db=it_lo --only=data -fmt=native --max-rate=15MB -o="$d/one.zip" 2>"$d/err" & pid=$!
  while ! grep -q "(native)" "$d/err" 2>/dev/null; do kill -0 $pid; sleep 0.05; done; sleep 1
  pg_q $IT_NAME-pg-src it_lo "SELECT lo_put(200040, 5, 'changed'), lo_unlink(4294967295), lo_unlink(200039); COMMENT ON LARGE OBJECT 200038 IS 'new'; SELECT lo_from_bytea(6, 'new')" >/dev/null
  kill -0 $pid || { echo "FAIL pg-large-objects: the dump ended before the changes" >&2; return 1; }
  wait $pid
  restore_pg_dst -s="$d/k.sql" -d="$d/one.zip"
  compare "pg-large-objects (changed while the dump ran)" "$want" "$(lo_sum $IT_NAME-pg-dst it_lo)"
  compare "pg-large-objects (changed while the dump ran, owners, privileges, comments)" "$meta" "$(lo_meta $IT_NAME-pg-dst it_lo)"
  lo_drop_dst it_lo; pg_done it_lo2

  # Many with an owner, privileges and a comment, which take locks; and one
  # that is much larger than the memory of dbdr may be.
  pg_fresh it_lo2
  pg_q $IT_NAME-pg-src it_lo2 "SELECT count(lo_from_bytea(50000 + g, g::text::bytea)) FROM generate_series(1, 20000) g" >/dev/null
  for n in 0 1 2 3 4 5 6 7 8 9; do pg_q $IT_NAME-pg-src it_lo2 "DO \$\$ DECLARE o int; BEGIN FOR o IN SELECT 50001 + $n * 2000 + g FROM generate_series(0, 1999) g LOOP EXECUTE format('COMMENT ON LARGE OBJECT %s IS ''c %s''; GRANT SELECT ON LARGE OBJECT %s TO it_lo_reader; ALTER LARGE OBJECT %s OWNER TO it_lo_app', o, o, o, o); END LOOP; END \$\$" >/dev/null; done
  pg_q $IT_NAME-pg-src it_lo2 "SELECT lo_create(8); INSERT INTO pg_largeobject SELECT 8, g, decode(repeat(lpad(to_hex(g % 65536), 4, '0'), 1024), 'hex') FROM generate_series(0, 204799) g" >/dev/null
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_lo2" >/dev/null
  local up down
  up="$(peak_mib "$WORK/dbdr" -e=postgres -un=postgres -pn="$PG_SRC" --tls=disable -db=it_lo2 --only=data -fmt=native --manifest-checksums -o="$d/big.zip")"
  down="$(peak_mib "$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable -d="$d/big.zip")"
  [ "$up" -lt 120 ] && [ "$down" -lt 120 ] || { echo "FAIL pg-large-objects: 400 MiB took $up MiB of memory to dump and $down MiB to load" >&2; return 1; }
  expect_eq "pg-large-objects (many, and a large one)" "$(lo_sum $IT_NAME-pg-src it_lo2)" "$(lo_sum $IT_NAME-pg-dst it_lo2)"
  expect_eq "pg-large-objects (many: owners, privileges, comments)" "$(lo_meta $IT_NAME-pg-src it_lo2 | md5sum)" "$(lo_meta $IT_NAME-pg-dst it_lo2 | md5sum)"
  echo "ok   pg-large-objects (20,000 with owner, privileges and comment, and one of 400 MiB, in $up and $down MiB of memory)"
  pg_done it_lo; pg_done it_lo2; pg_done it_lo3 $roles '"it lo ""x"'
}

# Bug 0033, what the reviews of its fix found. Each part is by itself.
lof_src() { # objects in three transactions or more, the middle one slow
  pg_fresh it_lo
  pg_load $IT_NAME-pg-src it_lo <<'SQL'
CREATE TABLE t (id int); INSERT INTO t VALUES (1);
SELECT count(lo_from_bytea(20000 + g, sha256(g::text::bytea))) FROM generate_series(1, 100) g;
SELECT lo_from_bytea(30000, (SELECT string_agg(sha512(g::text::bytea), '' ORDER BY g) FROM generate_series(1, 320000) g));
SELECT count(lo_from_bytea(40000 + g, sha256(g::text::bytea))) FROM generate_series(1, 1500) g;
SQL
  dbdr_pg_src -db=it_lo --only=data -fmt=native --schema-output="$LOF/s.sql" -o="$LOF/a.zip"
}
lof_load() { "$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable -s="$LOF/s.sql" --resume="$LOF/state" "$@"; }
# lof_state <transaction ID> -- as if 30000 were in that one, not known to be
# committed, and what comes before it were
lof_state() { python3 -c 'import json, sys
s = json.load(open(sys.argv[1])); l = s["large_objects"]["it_lo"]; l.update(last_oid=20100, digest=l.get("txid_digest"), txid=int(sys.argv[2]), txid_last_oid=30000); json.dump(s, open(sys.argv[1], "w"))' "$LOF/state" "$1"; }
# lof_kill -- a restore killed in the transaction of object 30000
lof_kill() {
  lo_drop_dst it_lo; rm -f "$LOF/state"*
  res_kill "$1" KILL "$LOF/state" "s.get('large_objects', {}).get('it_lo', {}).get('txid_last_oid', 0) == 20100" "$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable -s="$LOF/s.sql" --resume="$LOF/state" -d="$LOF/a.zip" --max-rate=5MB
}
# lof_mem <label> <exit status> <most MiB> <archive>
lof_mem() {
  local out rc=0; pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_lof" >/dev/null
  out="$(python3 - "$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable -d="$4" 2>&1 <<'PY'
import resource, subprocess, sys
p = subprocess.run(sys.argv[1:], stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
m = resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss
print(p.returncode, m // (1 << 20 if sys.platform == "darwin" else 1 << 10), p.stdout.decode()[-300:])
PY
)" || rc=$?
  lo_drop_dst it_lof
  read -r rc mib _ <<<"$out"
  [ "$rc" = "$2" ] && [ "$mib" -lt "$3" ] || { echo "FAIL $1: exit status $rc, want $2; $mib MiB, at most $3: $(tail -2 <<<"$out")" >&2; return 1; }
  echo "ok   $1 (exit $rc, $mib MiB)"
}

lof_1() { # the archive was damaged when it was loaded, and is good now
  lof_src
  cp "$LOF/a.zip" "$LOF/b.zip"; lo_flip "$LOF/b.zip" it_lo/largeobjects.data 3000000
  lo_drop_dst it_lo; rm -f "$LOF/state"*
  rc_is "pg-large-objects-faults (1: a flipped byte in the middle)" 6 "checksum" lof_load -d="$LOF/b.zip"
  cp "$LOF/a.zip" "$LOF/b.zip"
  rc_is "pg-large-objects-faults (1: the good archive in its place)" 4 "is not what was loaded" lof_load -d="$LOF/b.zip"
}
lof_2() { # what became of the last transaction
  lof_src; local want tx; want="$(lo_sum $IT_NAME-pg-src it_lo)"
  lof_kill "pg-large-objects-faults (2)"
  tx="$(pg_q $IT_NAME-pg-dst it_lo "SELECT txid_current()")"; lof_state $tx
  lof_load -d="$LOF/a.zip"
  compare "pg-large-objects-faults (2: the ID of somebody else's transaction)" "$want" "$(lo_sum $IT_NAME-pg-dst it_lo)"
  lof_kill "pg-large-objects-faults (2)"
  lof_state $((tx + 1000000))
  lof_load -d="$LOF/a.zip"
  compare "pg-large-objects-faults (2: an ID the server does not know yet)" "$want" "$(lo_sum $IT_NAME-pg-dst it_lo)"
  lof_kill "pg-large-objects-faults (2)"
  pg_q $IT_NAME-pg-dst it_lo "SELECT lo_from_bytea(30000, 'mine')" >/dev/null
  tx="$(pg_q $IT_NAME-pg-dst it_lo "SELECT txid_current()")"; lof_state $tx
  rc_is "pg-large-objects-faults (2: somebody else's object)" 4 "30000" lof_load -d="$LOF/a.zip"
  expect_eq "pg-large-objects-faults (2: it is as it was)" mine "$(pg_q $IT_NAME-pg-dst it_lo "SELECT convert_from(lo_get(30000), 'UTF8')")"
}
lof_2b() { # the server crashes: every connection is gone, also those that wait
  lof_src; local pid
  lo_drop_dst it_lo; rm -f "$LOF/state"*
  lof_load -d="$LOF/a.zip" --max-rate=5MB >"$WORK/res.log" 2>&1 & pid=$!
  while [ "$(res_state "$LOF/state" "s.get('large_objects', {}).get('it_lo', {}).get('txid_last_oid', 0) == 20100")" != True ]; do kill -0 $pid; sleep 0.05; done
  docker kill $IT_NAME-pg-dst >/dev/null; docker start $IT_NAME-pg-dst >/dev/null
  wait $pid || { echo "FAIL pg-large-objects-faults (2b: a crash of the server)" >&2; tail -4 "$WORK/res.log" >&2; return 1; }
  compare "pg-large-objects-faults (2b: a crash of the server)" "$(lo_sum $IT_NAME-pg-src it_lo)" "$(lo_sum $IT_NAME-pg-dst it_lo)"
}
lof_3() { # small archives that ask for much memory
  python3 - "$LOF" <<'PY'
import json, struct, sys, zipfile
def write(name, objects, data):
    z = zipfile.ZipFile(f"{sys.argv[1]}/{name}.zip", "w", zipfile.ZIP_DEFLATED)
    with z.open("it_lof/largeobjects.list", "w") as f:
        n = [0, 0]
        def lines():
            for o in objects(): n[0] += 1; n[1] += o["size"]; yield json.dumps(o)
        for _ in lines(): pass
        f.write(json.dumps({"version": 1, "held": "all", "count": n[0], "bytes": n[1]}).encode() + b"\n")
        for l in lines(): f.write(l.encode() + b"\n")
    with z.open("it_lof/largeobjects.data", "w") as f:
        f.write(b"PGCOPY\n\xff\r\n\0" + b"\0" * 8)
        for d in data(): f.write(d)
        f.write(b"\xff\xff")
    z.comment = json.dumps({"format": "dbdr-native", "format_version": 7, "dbdr_version": "v0", "dump_id": "x"}).encode(); z.close()
def row(oid, off, b): return struct.pack(">HIIIQI", 3, 4, oid, 8, off, len(b)) + b
none = lambda: ()
obj = lambda i, **k: {"oid": i + 1, "size": 0, "owner": "postgres", "privileges": None, **k}
write("comments", lambda: (obj(i, comment="x" * 1000000) for i in range(400)), none)
write("names", lambda: (obj(i, owner="%d" % i + "x" * 15000000) for i in range(100)), none)
write("roles", lambda: (obj(i, privileges=[{"role": "r%d-%d" % (i, j), "privilege": "SELECT"} for j in range(9000)]) for i in range(200)), none)
write("grants", lambda: (obj(i, privileges=[{"public": True, "privilege": "SELECT"}] * 200000) for i in range(3)), none)
write("empty", lambda: [obj(0)], lambda: (row(1, 0, b"") * 10000 for _ in range(300)))
write("bytes", lambda: [obj(0, size=3000000)], lambda: (b"".join(row(1, i * 1000 + j, b"x") for j in range(1000)) for i in range(3000)))
PY
  ls -l "$LOF"/{comments,names,roles,grants,empty,bytes}.zip | awk '{print $5, $NF}'
  local f=0
  lof_mem "pg-large-objects-faults (3: long comments)" 0 200 "$LOF/comments.zip" || f=1
  lof_mem "pg-large-objects-faults (4: long names)" 6 200 "$LOF/names.zip" || f=1
  lof_mem "pg-large-objects-faults (4: many names)" 6 250 "$LOF/roles.zip" || f=1
  lof_mem "pg-large-objects-faults (4: many privileges)" 6 250 "$LOF/grants.zip" || f=1
  lof_mem "pg-large-objects-faults (4: many pieces without a byte)" 6 200 "$LOF/empty.zip" || f=1
  lof_mem "pg-large-objects-faults (4: many pieces of one byte)" 6 200 "$LOF/bytes.zip" || f=1
  return $f
}
lof_5() { # the client is cut off, and the server's session does not notice
  lof_src; lo_drop_dst it_lo; pg_roles_fresh it_lof_plain
  pg_q $IT_NAME-pg-dst postgres "ALTER ROLE it_lof_plain CREATEDB" >/dev/null # and it may end its own sessions
  start_proxy "$PG_DST" cut-client 5000000
  "$WORK/dbdr" restore -e=postgres -un=it_lof_plain -pn="$PROXY" --tls=disable --no-owner --no-privileges -s="$LOF/s.sql" -d="$LOF/a.zip" 2>"$LOF/err" & local pid=$! rc=0
  for _ in $(seq 60); do kill -0 $pid 2>/dev/null || break; sleep 1; done
  ! kill -KILL $pid 2>/dev/null || { echo "FAIL pg-large-objects-faults (5): the restore hangs" >&2; return 1; }
  wait $pid || rc=$?; stop_proxy
  [ $rc = 0 ] && grep -q "the connection was lost" "$LOF/err" || { echo "FAIL pg-large-objects-faults (5): exit status $rc" >&2; tail -3 "$LOF/err" "$WORK/faultproxy.log" >&2; return 1; }
  compare "pg-large-objects-faults (5: a line that was cut)" "$(lo_sum $IT_NAME-pg-src it_lo)" "$(lo_sum $IT_NAME-pg-dst it_lo)"
  pg_done it_lo it_lof_plain
}
lof_6() { # a login that made a role, and may not become it
  local c m='it_lof_maker' a='it_lof "app"'
  pg_done it_lof; pg_done it_lof2 '"it_lof ""app"""' $m; pg_roles_fresh $m; pg_fresh it_lof it_lof2
  pg_q $IT_NAME-pg-src postgres 'CREATE ROLE "it_lof ""app"""' >/dev/null
  pg_q $IT_NAME-pg-src it_lof "CREATE SCHEMA s AUTHORIZATION \"it_lof \"\"app\"\"\"; CREATE TABLE t (id int); ALTER TABLE t OWNER TO $m" >/dev/null
  pg_q $IT_NAME-pg-src it_lof2 "SELECT lo_from_bytea(5, 'x'); ALTER LARGE OBJECT 5 OWNER TO \"it_lof \"\"app\"\"\"" >/dev/null
  dbdr_pg_src -db=it_lof --only=schema -o="$LOF/6.sql"; dbdr_pg_src -db=it_lof2 --only=data -fmt=native -o="$LOF/6.zip"
  pg_q $IT_NAME-pg-dst postgres "ALTER ROLE $m CREATEROLE CREATEDB" >/dev/null
  mk() { docker exec $IT_NAME-pg-dst psql -X -v ON_ERROR_STOP=1 -U $m -d "$1" -Atc "$2" >/dev/null; }
  mk postgres 'CREATE ROLE "it_lof ""app"""'; mk postgres "CREATE DATABASE it_lof"; mk postgres "CREATE DATABASE it_lof2"
  pg_q $IT_NAME-pg-dst it_lof 'CREATE SCHEMA s AUTHORIZATION "it_lof ""app"""' >/dev/null
  local f=0 cmd='GRANT "it_lof ""app""" TO "it_lof_maker" WITH SET TRUE'
  rc_is "pg-large-objects-faults (6: a schema that already has the owner)" 0 "" lo_restore_as $m -s="$LOF/6.sql" || f=1
  rc_is "pg-large-objects-faults (7: dry run)" 4 "$cmd" lo_restore_as $m -d="$LOF/6.zip" --dry-run || f=1
  rc_is "pg-large-objects-faults (7: the refusal has the command)" 4 "$cmd" lo_restore_as $m -d="$LOF/6.zip" || return 1
  mk postgres "$cmd"; rc_is "pg-large-objects-faults (7: and it helps)" 0 "" lo_restore_as $m -d="$LOF/6.zip" || f=1
  pg_done it_lof; pg_done it_lof2 '"it_lof ""app"""' $m
  return $f
}
lof_8() { # the first of two databases is written when the second is refused
  pg_done it_lof; pg_done it_lof2 it_lof_reader; pg_roles_fresh it_lof_reader; pg_fresh it_lof it_lof2
  pg_q $IT_NAME-pg-src it_lof "CREATE TABLE t (id int); GRANT SELECT ON t TO PUBLIC" >/dev/null; pg_q $IT_NAME-pg-src it_lof2 "SELECT lo_create(5)" >/dev/null
  rc_is "pg-large-objects-faults (8)" 4 'Nothing was written of database "it_lof2"' lo_as it_lof_reader "$PG_SRC" -db=it_lof,it_lof2 --only=data -fmt=native -o="$LOF/8.zip"
  ls -la "$LOF" | grep "8" || true
  pg_done it_lof; pg_done it_lof2 it_lof_reader
}
case_pg-large-objects-faults() {
  LOF="$WORK/lof"; mkdir -p "$LOF"
  local f failed="" rc
  for f in ${LOF_PARTS:-1 2 2b 3 5 6 8}; do
    set +e; ( trap stop_proxy EXIT; set -e; "lof_$f" ); rc=$?; set -e
    [ $rc = 0 ] || failed="$failed $f"
  done
  pg_done it_lo
  [ -z "$failed" ] || { echo "FAIL pg-large-objects-faults: parts$failed" >&2; return 1; }
}

# Bug 0034: a load of tables whose line is cut, or that is run again.
#
# The proxy leaves the server's side of a line that was cut open, so the
# server's session goes on waiting for rows, with its locks.
lc_pg() { "$WORK/dbdr" restore -e=postgres -un="${LC_LOGIN:-it_lc_plain}" -pn="${LC_PORT:-$PROXY}" --tls=disable --no-owner --no-privileges "$@"; }
lc_pg_data() { "$WORK/dbdr" restore -e=postgres -un="${LC_LOGIN:-it_lc_plain}" -pn="${LC_PORT:-$PROXY}" --tls=disable "$@"; }
lc_new() { lo_drop_dst it_lc; rm -f "$LC/state"*; }
lc_rows() { pg_q $IT_NAME-pg-dst it_lc "SET statement_timeout = 5000; SELECT count(*) || ' ' || count(DISTINCT id) FROM $1" | tail -1; }
lc_schema() { lc_new; LC_PORT=$PG_DST lc_pg -s="$LC/s.sql"; }
lc_cut() { start_proxy "$PG_DST" cut-client "${1:-10000000}" -on="${2:-from stdin}" "${@:3}"; }
lc_ended() { docker logs $IT_NAME-pg-dst 2>&1 | grep -c "terminating connection due to administrator command" || true; }
lc_left() { # clients that stay: not autovacuum, nor one that is just going
  local n i; for i in $(seq 50); do
    n="$(pg_q $IT_NAME-pg-dst postgres "SELECT count(*) FROM pg_stat_activity WHERE datname = 'it_lc' AND backend_type = 'client backend' AND pid <> pg_backend_pid()")"
    [ "$n" = 0 ] && break; sleep 0.2
  done; echo "$n"
}
# lc_run <label> <exit status> <text> <most seconds> <command...>
lc_run() {
  local label="$1" want="$2" needle="$3" most="$4" t0=$SECONDS pid rc=0; shift 4
  "$@" >"$LC/out" 2>&1 & pid=$!
  while kill -0 $pid 2>/dev/null; do
    [ $((SECONDS - t0)) -lt "$most" ] || { pkill -KILL -P $pid 2>/dev/null || true; kill -KILL $pid 2>/dev/null || true; wait $pid 2>/dev/null || true; echo "FAIL $label: it hangs" >&2; tail -3 "$LC/out" >&2; return 1; }
    sleep 0.2
  done
  wait $pid || rc=$?
  [ $rc = "$want" ] && grep -qF -- "$needle" "$LC/out" || { echo "FAIL $label: exit status $rc, want $want and [$needle]:" >&2; tail -5 "$LC/out" >&2; return 1; }
  echo "ok   $label (exit $rc: $needle)"
}
# lc_pending on|off -- a commit waits for a standby that is not there
lc_pending() {
  if [ "$1" = on ]; then pg_q $IT_NAME-pg-dst postgres "ALTER SYSTEM SET synchronous_standby_names = 'nobody'" >/dev/null
  else pg_q $IT_NAME-pg-dst postgres "ALTER SYSTEM RESET synchronous_standby_names" >/dev/null; fi
  pg_q $IT_NAME-pg-dst postgres "SELECT pg_reload_conf()" >/dev/null; sleep 0.5
}

lc_1() { # the retry of the same run
  local t n
  for t in k n; do
    for r in "" "--resume=$LC/state"; do
      lc_new; lc_cut; n="$(lc_ended)"
      lc_run "pg-load-cut (1: $t, cut in the middle $r)" 0 "table emptied" 40 lc_pg -s="$LC/$t.sql" -d="$LC/$t.zip" $r || return 1
      expect_eq "pg-load-cut (1: rows of $t)" "200000 200000" "$(lc_rows $t)"
      expect_eq "pg-load-cut (1: one session was ended, and no other)" $((n + 1)) "$(lc_ended)"
    done
  done
}
lc_2() { # killed twice, then finished; the server keeps both sessions
  local t cmd
  for t in k n; do
    lc_new; lc_cut 1000000000
    cmd=("$WORK/dbdr" restore -e=postgres -un=it_lc_plain -pn="$PROXY" --tls=disable --no-owner --no-privileges -s="$LC/$t.sql" -d="$LC/$t.zip" --resume="$LC/state" --max-rate=5MB)
    res_kill "pg-load-cut (2, first)" KILL "$LC/state" "bool(s.get('current'))" "${cmd[@]}"
    lc_run_kill "${cmd[@]}"
    lc_run "pg-load-cut (2: $t, killed twice, then --resume)" 0 "emptied, to be loaded again" 40 "${cmd[@]}" --max-rate=1000MB || return 1
    expect_eq "pg-load-cut (2: rows of $t)" "200000 200000" "$(lc_rows $t)"
    expect_eq "pg-load-cut (2: no session is left)" 0 "$(lc_left)"
  done
}
lc_run_kill() { # the second of them, once its COPY runs
  "$@" >"$LC/out" 2>&1 & local pid=$! i
  for i in $(seq 100); do
    grep -q "loading it_lc" "$LC/out" && break
    kill -0 $pid 2>/dev/null || { echo "FAIL pg-load-cut (2, second): it ended" >&2; tail -3 "$LC/out" >&2; return 1; }
    sleep 0.2
  done
  sleep 1; kill -KILL $pid 2>/dev/null; wait $pid 2>/dev/null || true
  grep -q "loading it_lc" "$LC/out" || { echo "FAIL pg-load-cut (2, second): it hangs" >&2; tail -3 "$LC/out" >&2; return 1; }
}
lc_3() { # a pooler has changed the name, so the session is not found
  lc_schema; lc_cut 10000000 "from stdin" -rename
  lc_run "pg-load-cut (3: the name is not found)" 5 "pg_terminate_backend(" 90 lc_pg_data -d="$LC/n.zip" || return 1
  grep -q "it_lc_plain" "$LC/out" || { echo "FAIL pg-load-cut (3): the login is not named" >&2; tail -3 "$LC/out"; return 1; }
  # What it says helps.
  local pid; pid="$(grep -o 'pg_terminate_backend([0-9]*)' "$LC/out" | head -1)"
  pg_q $IT_NAME-pg-dst postgres "SELECT $pid" >/dev/null; sleep 0.5
  LC_PORT=$PG_DST lc_pg_data -d="$LC/n.zip"
  expect_eq "pg-load-cut (3: rows)" "200000 200000" "$(lc_rows n)"
}
lc_4() { # an extension's rows: the commit is going on when the line is cut
  local r
  for r in "" -rename; do
    lc_new; LC_LOGIN=postgres LC_PORT=$PG_DST lc_pg -s="$LC/x.sql"
    lc_pending on; lc_cut 1 copy-done $r
    ( sleep 8; lc_pending off ) & local w=$!
    LC_LOGIN=postgres lc_run "pg-load-cut (4: a commit that is going on, extension $r)" 0 "table emptied" 60 lc_pg_data -d="$LC/x.zip" || { wait $w; return 1; }
    wait $w
    expect_eq "pg-load-cut (4: rows of an extension's table)" "200000 200000" "$(lc_rows x)"
  done
  # With a key, cut in the middle.
  lc_new; LC_LOGIN=postgres LC_PORT=$PG_DST lc_pg -s="$LC/x.sql"; lc_cut
  LC_LOGIN=postgres lc_run "pg-load-cut (4: extension, cut in the middle)" 0 "table emptied" 60 lc_pg_data -d="$LC/x.zip" || return 1
  expect_eq "pg-load-cut (4: rows)" "200000 200000" "$(lc_rows x)"
}
lc_5() { # --resume as another login, which may not end the session
  lc_schema; lc_cut 1000000000
  pg_q $IT_NAME-pg-dst it_lc "GRANT ALL ON n TO it_lc_other" >/dev/null
  res_kill "pg-load-cut (5)" KILL "$LC/state" "bool(s.get('current'))" "$WORK/dbdr" restore -e=postgres -un=it_lc_plain -pn="$PROXY" --tls=disable -d="$LC/n.zip" --resume="$LC/state" --max-rate=5MB
  LC_LOGIN=it_lc_other lc_run "pg-load-cut (5: --resume as another login)" 4 "it_lc_plain" 90 lc_pg_data -d="$LC/n.zip" --resume="$LC/state" || return 1
  grep -q "pg_terminate_backend(" "$LC/out" || { echo "FAIL pg-load-cut (5): the way out is not named" >&2; return 1; }
  lc_run "pg-load-cut (5: as the first login)" 0 "emptied, to be loaded again" 40 lc_pg_data -d="$LC/n.zip" --resume="$LC/state" || return 1
  expect_eq "pg-load-cut (5: rows)" "200000 200000" "$(lc_rows n)"
}
lc_6() { # run again by hand, without --resume, while the first load is there
  local t f
  for t in k n; do for f in zip dbdata; do
    lc_schema; lc_cut
    lc_run "pg-load-cut (6: $t.$f, cut)" 5 "may or may not hold this load" 40 lc_pg_data -d="$LC/$t.$f" -db=it_lc --fetch-retries=0 || return 1
    lc_run "pg-load-cut (6: $t.$f, again)" 4 "pg_terminate_backend(" 20 lc_pg_data -d="$LC/$t.$f" -db=it_lc --fetch-retries=0 || return 1
    LC_PORT=$PG_DST lc_run "pg-load-cut (6: $t.$f, dry run)" 4 "pg_terminate_backend(" 20 lc_pg_data -d="$LC/$t.$f" -db=it_lc --dry-run || return 1
  done; done
  # A TRUNCATE that a killed dbdr has left waiting. Nobody can read the table.
  lc_schema
  docker exec $IT_NAME-pg-dst psql -U postgres -d it_lc -c "BEGIN; SELECT count(*) FROM n; SELECT pg_sleep(25)" >/dev/null 2>&1 & local a=$!; sleep 1
  docker exec $IT_NAME-pg-dst psql -U postgres -d it_lc -c "TRUNCATE n" >/dev/null 2>&1 & local b=$!; sleep 1
  LC_PORT=$PG_DST lc_run "pg-load-cut (6: a TRUNCATE is waiting)" 4 "pg_terminate_backend(" 10 lc_pg_data -d="$LC/n.zip" || return 1
  pg_q $IT_NAME-pg-dst postgres "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'it_lc' AND pid <> pg_backend_pid()" >/dev/null; wait $a $b 2>/dev/null || true
  # A commit that is going on.
  for f in zip dbdata; do
    lc_schema; lc_pending on; lc_cut 1 copy-done
    lc_run "pg-load-cut (6: the reply is lost, $f)" 5 "may or may not hold this load" 40 lc_pg_data -d="$LC/n.$f" -db=it_lc --fetch-retries=0 || { lc_pending off; return 1; }
    lc_run "pg-load-cut (6: the commit is going on, $f again)" 4 "pg_terminate_backend(" 20 lc_pg_data -d="$LC/n.$f" -db=it_lc --fetch-retries=0 || { lc_pending off; return 1; }
    lc_pending off
    lc_run "pg-load-cut (6: it is done, $f again)" 4 "TRUNCATE" 20 lc_pg_data -d="$LC/n.$f" -db=it_lc || return 1
    expect_eq "pg-load-cut (6: rows)" "200000 200000" "$(lc_rows n)"
  done
}
lc_7() { # what is in the way, and what is not
  export LC_PORT=$PG_DST; local f pid
  hold() { docker exec $IT_NAME-pg-dst psql -U postgres -d it_lc -c "$1" >/dev/null 2>&1 & pid=$!; sleep 1; }
  drop_hold() { pg_q $IT_NAME-pg-dst postgres "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'it_lc' AND pid <> pg_backend_pid()" >/dev/null; wait $pid 2>/dev/null || true; }
  for f in zip dbdata; do
    lc_schema; hold "BEGIN; LOCK TABLE n IN SHARE UPDATE EXCLUSIVE MODE; SELECT pg_sleep(60)"
    lc_run "pg-load-cut (7: a lock such as of autovacuum, $f)" 0 "done in" 20 lc_pg_data -d="$LC/n.$f" -db=it_lc || return 1; drop_hold
    lc_schema; hold "BEGIN; INSERT INTO k VALUES (0, 'x'); SELECT pg_sleep(60)"
    lc_run "pg-load-cut (7: another table is written to, $f)" 0 "done in" 20 lc_pg_data -d="$LC/n.$f" -db=it_lc || return 1; drop_hold
    lc_schema; hold "BEGIN; INSERT INTO n VALUES (0, 'x'); SELECT pg_sleep(60)"
    lc_run "pg-load-cut (7: a live writer, $f)" 4 "it_lc" 20 lc_pg_data -d="$LC/n.$f" -db=it_lc || return 1
    lc_run "pg-load-cut (7: a live writer, $f, --append)" 0 "done in" 20 lc_pg_data -d="$LC/n.$f" -db=it_lc --append || return 1; drop_hold
    lc_schema; pg_q $IT_NAME-pg-dst it_lc "BEGIN; INSERT INTO n VALUES (0, 'x'); PREPARE TRANSACTION 'it''lc'" >/dev/null
    lc_run "pg-load-cut (7: a prepared transaction, $f)" 4 "ROLLBACK PREPARED 'it''lc'" 20 lc_pg_data -d="$LC/n.$f" -db=it_lc || { pg_q $IT_NAME-pg-dst it_lc "ROLLBACK PREPARED 'it''lc'"; return 1; }
    pg_q $IT_NAME-pg-dst it_lc "ROLLBACK PREPARED 'it''lc'" >/dev/null
  done
  unset LC_PORT
}
lc_8() { # a portable load into tables that hold rows
  export LC_PORT=$PG_DST; local p="-db=it_lc"
  lc_new; lc_run "pg-load-cut (8: --schema and --data, new database)" 0 "done in" 20 "$WORK/dbdr" restore -e=postgres -un=it_lc_plain -pn=$PG_DST --tls=disable -s="$LC/all.dbschema" -d="$LC/all.dbdata" || return 1
  lc_run "pg-load-cut (8: again)" 4 "it_lc.public.k, it_lc.public.n" 20 lc_pg_data -d="$LC/all.dbdata" $p || return 1
  grep -q "TRUNCATE" "$LC/out" && grep -q -- "--append" "$LC/out" || { echo "FAIL pg-load-cut (8): the ways out are not named" >&2; return 1; }
  expect_eq "pg-load-cut (8: rows)" "200000 200000" "$(lc_rows n)"
  pg_q $IT_NAME-pg-dst it_lc "TRUNCATE n" >/dev/null
  lc_run "pg-load-cut (8: one table beside a full one, all)" 4 "it_lc.public.k." 20 lc_pg_data -d="$LC/all.dbdata" $p || return 1
  lc_run "pg-load-cut (8: --include-table beside a full one)" 0 "n: 200000 row(s)" 20 lc_pg_data -d="$LC/all.dbdata" $p --include-table=n || return 1
  pg_q $IT_NAME-pg-dst it_lc "TRUNCATE n" >/dev/null
  lc_run "pg-load-cut (8: --exclude-table)" 0 "n: 200000 row(s)" 20 lc_pg_data -d="$LC/all.dbdata" $p --exclude-table=public.k || return 1
  lc_run "pg-load-cut (8: a second dump into one table)" 4 "--append" 20 lc_pg_data -d="$LC/n.dbdata" $p || return 1
  lc_run "pg-load-cut (8: with --append)" 0 "n: 200000 row(s)" 20 lc_pg_data -d="$LC/n.dbdata" $p --append || return 1
  expect_eq "pg-load-cut (8: rows, --append)" "400000 200000" "$(lc_rows n)"
  # A login that may only write.
  pg_q $IT_NAME-pg-dst it_lc "TRUNCATE n; GRANT INSERT ON n TO it_lc_other" >/dev/null
  local f; for f in dbdata zip; do
    LC_LOGIN=it_lc_other lc_run "pg-load-cut (8: a login without SELECT, $f)" 4 'GRANT SELECT ON "public"."n" TO "it_lc_other"' 20 lc_pg_data -d="$LC/n.$f" $p || return 1
    LC_LOGIN=it_lc_other lc_run "pg-load-cut (8: a login without SELECT, $f, --append)" 0 "done in" 20 lc_pg_data -d="$LC/n.$f" $p --append || return 1
  done
  expect_eq "pg-load-cut (8: rows, two times --append)" "400000 200000" "$(lc_rows n)"
  unset LC_PORT
}
lc_9() { # tables and large objects, and the line is cut in either
  local on n
  for on in "from stdin" lo_put; do
    lo_drop_dst it_lc2; lc_cut 5000000 "$on"; n="$(lc_ended)"
    lc_run "pg-load-cut (9: cut at $on)" 0 "done in" 60 lc_pg -s="$LC/2.sql" -d="$LC/2.zip" || return 1
    compare "pg-load-cut (9: large objects)" "$(lo_sum $IT_NAME-pg-src it_lc2)" "$(lo_sum $IT_NAME-pg-dst it_lc2)"
    expect_eq "pg-load-cut (9: rows)" 100000 "$(pg_q $IT_NAME-pg-dst it_lc2 "SELECT count(*) FROM t")"
    expect_eq "pg-load-cut (9: one session was ended, and no other)" $((n + 1)) "$(lc_ended)"
  done
  # The name is not found: large objects do not wait for ever either.
  lo_drop_dst it_lc2; lc_cut 5000000 lo_put -rename
  lc_run "pg-load-cut (9: large objects, the name is not found)" 1 "pg_terminate_backend(" 90 lc_pg -s="$LC/2.sql" -d="$LC/2.zip" || return 1
}
lc_10() { # a new extension's table, by a login that may only read and insert
  local t; for t in src dst; do docker exec -i -u 0 $IT_NAME-pg-$t sh -c 'cd "$(pg_config --sharedir)/extension" && printf "default_version = 1\ntrusted = true\n" | sed "s/= 1/= '"'1'"'/" >it_lcy.control && cat >it_lcy--1.sql' <<'SQL'
CREATE TABLE y (id int, v text);
GRANT SELECT, INSERT ON y TO PUBLIC;
SELECT pg_extension_config_dump('y', '');
SQL
  done
  pg_fresh it_lcy; pg_q $IT_NAME-pg-src it_lcy "CREATE EXTENSION it_lcy; INSERT INTO y SELECT g, 'x' FROM generate_series(1, 5) g" >/dev/null
  dbdr_pg_src -db=it_lcy --only=data -fmt=native --schema-output="$LC/y.sql" -o="$LC/y.zip"
  lc_run "pg-load-cut (a fresh restore by a limited login)" 0 "done in" 20 "$WORK/dbdr" restore -e=postgres -un=it_lc_plain -pn="$PG_DST" --tls=disable --no-owner -s="$LC/y.sql" -d="$LC/y.zip" || return 1
  expect_eq "pg-load-cut (its rows)" 5 "$(pg_q $IT_NAME-pg-dst it_lcy "SELECT count(*) FROM y")"; pg_done it_lcy
}
lc_11() { # the rows of a table that inherits are not those of its parent
  pg_fresh it_lch; pg_q $IT_NAME-pg-src it_lch "CREATE TABLE base (id int); CREATE TABLE achild (x int) INHERITS (base); INSERT INTO base VALUES (1), (2); INSERT INTO achild VALUES (3, 3)" >/dev/null
  dbdr_pg_src -db=it_lch --only=schema -o="$LC/h.sql"; local f t
  dbdr_pg_src -db=it_lch --only=data -fmt=portable -o="$LC/h.dbdata"; dbdr_pg_src -db=it_lch --only=data -fmt=native -o="$LC/h.zip"
  for f in dbdata zip; do
    pg_q $IT_NAME-pg-dst postgres "DROP DATABASE IF EXISTS it_lch WITH (FORCE)" >/dev/null; restore_pg_dst -s="$LC/h.sql"
    for t in achild base; do lc_run "pg-load-cut (INHERITS, $f, $t)" 0 "done in" 20 "$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable -db=it_lch -d="$LC/h.$f" --include-table=$t || return 1; done
    expect_eq "pg-load-cut (INHERITS, $f, rows)" "2 1" "$(pg_q $IT_NAME-pg-dst it_lch "SELECT (SELECT count(*) FROM ONLY base) || ' ' || (SELECT count(*) FROM achild)")"
    lc_run "pg-load-cut (INHERITS, $f, once more)" 4 "TRUNCATE ONLY" 20 "$WORK/dbdr" restore -e=postgres -un=postgres -pn="$PG_DST" --tls=disable -db=it_lch -d="$LC/h.$f" --include-table=base || return 1
  done; pg_done it_lch
}
case_pg-load-cut() {
  LC="$WORK/lc"; mkdir -p "$LC"; local t f failed="" rc
  pg_done it_lc; pg_done it_lc2 it_lc_plain it_lc_other; pg_fresh it_lc it_lc2; pg_roles_fresh it_lc_plain it_lc_other
  pg_q $IT_NAME-pg-dst postgres "ALTER ROLE it_lc_plain CREATEDB" >/dev/null
  # PREPARE TRANSACTION is off by default.
  pg_q $IT_NAME-pg-dst postgres "ALTER SYSTEM SET max_prepared_transactions = 5" >/dev/null
  docker restart $IT_NAME-pg-dst >/dev/null; sleep 1; wait_for $IT_NAME-pg-dst pg_q $IT_NAME-pg-dst postgres "SELECT 1"
  local make="INSERT INTO %s SELECT g, repeat(md5(g::text), 6) FROM generate_series(1, 200000) g"
  pg_q $IT_NAME-pg-src it_lc "CREATE TABLE k (id int PRIMARY KEY, v text); CREATE TABLE n (id int, v text); $(printf "$make" k); $(printf "$make" n)" >/dev/null
  pg_q $IT_NAME-pg-src it_lc2 "CREATE TABLE t (id int, v text); INSERT INTO t SELECT g, repeat(md5(g::text), 6) FROM generate_series(1, 100000) g; SELECT lo_from_bytea(5, (SELECT string_agg(sha512(g::text::bytea), '' ORDER BY g) FROM generate_series(1, 200000) g))" >/dev/null
  dbdr_pg_src -db=it_lc --only=schema -o="$LC/s.sql"
  dbdr_pg_src -db=it_lc --only=schema -fmt=portable -o="$LC/all.dbschema"; dbdr_pg_src -db=it_lc --only=data -fmt=portable -o="$LC/all.dbdata"
  for t in k n; do
    dbdr_pg_src -db=it_lc --only=schema --include-table=$t -o="$LC/$t.sql"
    dbdr_pg_src -db=it_lc --only=data -fmt=native --include-table=$t -o="$LC/$t.zip"; dbdr_pg_src -db=it_lc --only=data -fmt=portable --include-table=$t -o="$LC/$t.dbdata"
  done
  dbdr_pg_src -db=it_lc2 --only=schema -o="$LC/2.sql"; dbdr_pg_src -db=it_lc2 --only=data -fmt=native -o="$LC/2.zip"
  # An extension that registers a table for dumps.
  for t in src dst; do docker exec -u 0 $IT_NAME-pg-$t sh -c 'cd "$(pg_config --sharedir)/extension" && echo "default_version = '"'1'"'" >it_lcx.control && echo "CREATE TABLE x (id int, v text); SELECT pg_extension_config_dump('"'x', ''"');" >it_lcx--1.sql'; done
  pg_fresh it_lc; pg_q $IT_NAME-pg-src it_lc "CREATE EXTENSION it_lcx; $(printf "$make" x)" >/dev/null
  dbdr_pg_src -db=it_lc --only=schema -o="$LC/x.sql"; dbdr_pg_src -db=it_lc --only=data -fmt=native -o="$LC/x.zip"
  for f in ${LC_PARTS:-1 2 3 4 5 6 7 8 9 10 11}; do
    set +e; ( trap stop_proxy EXIT; set -e; "lc_$f" ); rc=$?; set -e
    [ $rc = 0 ] || failed="$failed $f"
  done
  lc_pending off; pg_q $IT_NAME-pg-dst postgres "ALTER SYSTEM RESET max_prepared_transactions" >/dev/null
  pg_done it_lc; pg_done it_lc2 it_lc_plain it_lc_other
  [ -z "$failed" ] || { echo "FAIL pg-load-cut: parts$failed" >&2; return 1; }
}

lcc_run() { local a="$1" b="$2" c="$3" d="$4"; shift 4; lc_run "ch-load-cut ($a)" "$b" "$c" "$d" "$WORK/dbdr" restore -un=default --tls=disable "$@"; }
lcc_rows() { ch_q $IT_NAME-ch-dst "SELECT concat(toString(count()), ' ', toString(uniqExact(id))) FROM it_lc.\`$1\`"; }
lcc_1() { # portable: the native protocol
  local t s="$LC/c.dbschema" d i
  for t in t a-b; do
    d="$LC/$t.dbdata"; ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_lc SYNC"
    start_proxy "$CH_DST_TCP" cut-client 15000000 -on="insert into"
    lcc_run "portable $t: cut" 5 "may hold part" 40 -pn="$PROXY" -s="$s" -d="$d" --include-table="$t" --resume="$LC/state-$t" || return 1
    lcc_run "portable $t: again without --resume" 4 "still running" 20 -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" -d="$d" -db=it_lc || return 1
    lcc_run "portable $t: dry run" 4 "still running" 20 -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" -d="$d" -db=it_lc --dry-run || return 1
    lcc_run "portable $t: --resume while it runs" 1 "still running" 60 -pn="$PROXY" -s="$s" -d="$d" --include-table="$t" --resume="$LC/state-$t" || return 1
    # Not KILL QUERY: it ends no INSERT that waits for rows.
    for i in $(seq 90); do [ "$(ch_q $IT_NAME-ch-dst "SELECT count() FROM system.processes WHERE query LIKE 'INSERT INTO%it_lc%'")" = 0 ] && break; sleep 1; done
    stop_proxy
    lcc_run "portable $t: once it is over, without --resume" 4 "it_lc.$t" 20 -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" -d="$d" -db=it_lc || return 1
    start_proxy "$CH_DST_TCP" cut-client 1500000000 -on="insert into"
    lcc_run "portable $t: once it is over, with --resume" 0 "emptied" 40 -pn="$PROXY" -s="$s" -d="$d" --include-table="$t" --resume="$LC/state-$t" || return 1
    expect_eq "ch-load-cut (portable $t: rows)" "300000 300000" "$(lcc_rows $t)"; stop_proxy
  done
}
lcc_2() { # native: HTTP
  ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_lc SYNC"; "$WORK/dbdr" restore -un=default --tls=disable -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" -s="$LC/c.sql"
  start_proxy "$CH_DST_HTTP" cut-client 15000000 -on="insert+into"
  local a=(-pn="$CH_DST_TCP" --http-port="$PROXY" -d="$LC/t.zip" --fetch-retries=0)
  lcc_run "native: cut" 5 "may now hold part" 40 "${a[@]}" || return 1
  lcc_run "native: again" 4 "still running" 20 "${a[@]}" || return 1
  sleep 35 # the server gives it up
  lcc_run "native: again, once it is over" 0 "done in" 20 "${a[@]}" || return 1
  expect_eq "ch-load-cut (native: rows)" "300000 300000" "$(lcc_rows t)"
}
lcc_3() { # a login that may not read
  ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_lc SYNC"; "$WORK/dbdr" restore -un=default --tls=disable -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" -s="$LC/c.sql"
  ch_q $IT_NAME-ch-dst "DROP USER IF EXISTS it_lc_w"; ch_q $IT_NAME-ch-dst "CREATE USER it_lc_w IDENTIFIED BY '$PASSWORD'"
  ch_q $IT_NAME-ch-dst "GRANT INSERT ON it_lc.* TO it_lc_w"
  local f a; for f in dbdata zip; do
    a=(restore -un=it_lc_w --tls=disable -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" -d="$LC/t.$f" -db=it_lc)
    lc_run "ch-load-cut (a login without SELECT, $f)" 4 'GRANT SELECT ON `it_lc`.`t` TO `it_lc_w`' 20 "$WORK/dbdr" "${a[@]}" || return 1
  done
  a=(restore -un=it_lc_w --tls=disable -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" -d="$LC/t.dbdata" -db=it_lc --dry-run)
  lc_run "ch-load-cut (a login without SELECT, dry run)" 4 "may not read" 20 "$WORK/dbdr" "${a[@]}" || return 1
  lc_run "ch-load-cut (a login without SELECT, dry run, --append)" 0 "" 20 "$WORK/dbdr" "${a[@]}" --append || return 1
  lc_run "ch-load-cut (a login without SELECT, --append)" 0 "done in" 20 "$WORK/dbdr" restore -un=it_lc_w --tls=disable -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" -d="$LC/t.dbdata" -db=it_lc --append || return 1
  expect_eq "ch-load-cut (rows)" "300000 300000" "$(lcc_rows t)"; ch_q $IT_NAME-ch-dst "DROP USER it_lc_w"
}
lcc_4() { # a queue has no rows to look for
  ch_q $IT_NAME-ch-dst "DROP DATABASE IF EXISTS it_lc SYNC"; ch_q $IT_NAME-ch-dst "CREATE DATABASE it_lc"
  ch_q $IT_NAME-ch-dst "CREATE TABLE it_lc.t (id UInt32, v String) ENGINE = Kafka('127.0.0.1:1', 'a', 'b', 'JSONEachRow')"
  lcc_run "a Kafka table, dry run" 0 "none of the 1 table(s) to load holds rows" 20 -pn="$CH_DST_TCP" --http-port="$CH_DST_HTTP" -d="$LC/t.dbdata" -db=it_lc --dry-run
}
case_ch-load-cut() {
  LC="$WORK/lcc"; mkdir -p "$LC"; local t f failed="" rc
  ch_fresh it_lc
  for t in t a-b; do ch_q $IT_NAME-ch-src "CREATE TABLE it_lc.\`$t\` (id UInt32, v String) ENGINE = MergeTree ORDER BY id"
    ch_q $IT_NAME-ch-src "INSERT INTO it_lc.\`$t\` SELECT number, concat(hex(SHA256(toString(number))), hex(SHA256(toString(number + 1)))) FROM numbers(300000)"
    dbdr_ch_src -db=it_lc --only=data -fmt=portable --include-table="$t" -o="$LC/$t.dbdata"; done
  dbdr_ch_src -db=it_lc --only=schema -o="$LC/c.sql"; dbdr_ch_src -db=it_lc --only=schema -fmt=portable -o="$LC/c.dbschema"
  dbdr_ch_src -db=it_lc --only=data -fmt=native --include-table=t -o="$LC/t.zip"
  # How long the server keeps an INSERT whose client is gone; 300 by default.
  docker exec -u 0 $IT_NAME-ch-dst sh -c 'echo "<clickhouse><profiles><default><receive_timeout>70</receive_timeout></default></profiles></clickhouse>" >/etc/clickhouse-server/users.d/it_lc.xml'
  ch_q $IT_NAME-ch-dst "SYSTEM RELOAD CONFIG"
  for f in ${LC_PARTS:-1 2 3 4}; do
    set +e; ( trap stop_proxy EXIT; set -e; "lcc_$f" ); rc=$?; set -e
    [ $rc = 0 ] || failed="$failed $f"
  done
  docker exec -u 0 $IT_NAME-ch-dst rm /etc/clickhouse-server/users.d/it_lc.xml; ch_q $IT_NAME-ch-dst "SYSTEM RELOAD CONFIG"
  ch_fresh it_lc; ch_q $IT_NAME-ch-src "DROP DATABASE it_lc SYNC"
  [ -z "$failed" ] || { echo "FAIL ch-load-cut: parts$failed" >&2; return 1; }
}

# Servers that accept only a client that shows a certificate of their CA.
# Each is a server of its own, made for this case.
tls_cert() { # <name> <CA>
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$1" -keyout "$1.key" -out "$1.csr" 2>/dev/null
  openssl x509 -req -in "$1.csr" -CA "$2.pem" -CAkey "$2.key" -CAcreateserial -days 2 -extfile ext -out "$1.crt" 2>/dev/null
}
# tls_round <engine> <name of its dump of shop> <totals function> <what a refusal says> <connection flags...>
tls_round() {
  local e="$1" d="$2" totals="$3" no="$4" src=$IT_NAME-ch-src; shift 4
  local c=("$@" --tls-ca=ca.pem) id=(--tls-cert=client.crt --tls-key=client.key) http=(--http-port="$TLS_HTTPS")
  [ "$e" != postgres ] || src=$IT_NAME-pg-src
  rc_is "tls-client-cert ($e: no certificate)" 3 "$no" "$WORK/dbdr" restore "${c[@]}" "${http[@]}" -s="$d.sql"
  rc_is "tls-client-cert ($e: one of another CA)" 3 "" "$WORK/dbdr" restore "${c[@]}" "${http[@]}" -s="$d.sql" --tls-cert=stranger.crt --tls-key=stranger.key
  "$WORK/dbdr" restore "${c[@]}" "${http[@]}" "${id[@]}" -s="$d.sql" -d="$d.zip"
  compare "tls-client-cert ($e: restore)" "$($totals "$src")" "$($totals $IT_NAME-tls)"
  rc_is "tls-client-cert ($e: list-databases)" 0 "shop" "$WORK/dbdr" list-databases "${c[@]}" "${id[@]}"
  "$WORK/dbdr" "${c[@]}" "${http[@]}" "${id[@]}" -db=shop --only=data -fmt=native --manifest-checksums -o="$d-2.zip"
  rc_is "tls-client-cert ($e: dump and verify)" 0 "checksum as recorded" verify_ "$d-2.zip.manifest.json" "${c[@]}" "${id[@]}"
}
case_tls-client-cert() {
  local w="$WORK/tls" n=$IT_NAME-tls ca f; rm -rf "$w"; mkdir -p "$w/certs"
  dbdr_ch_src -db=shop --only=schema -o="$w/ch.sql"; dbdr_ch_src -db=shop --only=data -fmt=native -o="$w/ch.zip"
  dbdr_pg_src -db=shop --only=schema -o="$w/pg.sql"; dbdr_pg_src -db=shop --only=data -fmt=native -o="$w/pg.zip"
  cd "$w"
  for ca in ca other; do
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj "/CN=dbdr-it $ca" -keyout $ca.key -out $ca.pem 2>/dev/null
  done
  printf 'subjectAltName=DNS:localhost\nbasicConstraints=CA:FALSE\n' >ext
  tls_cert localhost ca; tls_cert client ca; tls_cert stranger other; chmod 600 ./*.key
  cp localhost.crt localhost.key ca.pem certs; chmod 755 certs; chmod 644 certs/*

  cat >tls.xml <<'XML'
<clickhouse><https_port>8443</https_port><tcp_port_secure>9440</tcp_port_secure><openSSL><server>
<certificateFile>/certs/localhost.crt</certificateFile><privateKeyFile>/certs/localhost.key</privateKeyFile>
<caConfig>/certs/ca.pem</caConfig><loadDefaultCAFile>false</loadDefaultCAFile><verificationMode>strict</verificationMode>
</server></openSSL></clickhouse>
XML
  chmod 644 tls.xml
  docker create --name $n -p "127.0.0.1:$TLS_PORT:9440" -p "127.0.0.1:$TLS_HTTPS:8443" -e CLICKHOUSE_USER=default \
    -e CLICKHOUSE_PASSWORD="$PASSWORD" --ulimit nofile=262144:262144 "$CH_IMAGE" >/dev/null
  docker cp certs $n:/certs >/dev/null; docker cp tls.xml $n:/etc/clickhouse-server/config.d/tls.xml >/dev/null
  docker start $n >/dev/null; wait_for $n ch_q $n "SELECT 1"
  # Both ports of this server ask for it: the rows go through the second.
  local ping=(curl -sS --cacert ca.pem "https://localhost:$TLS_HTTPS/ping")
  expect_fail "tls-client-cert (the HTTPS port: no certificate)" "" "${ping[@]}"
  rc_is "tls-client-cert (the HTTPS port: a certificate)" 0 "Ok." "${ping[@]}" --cert client.crt --key client.key
  tls_round clickhouse ch ch_totals_full "certificate required" -un=default -hn=localhost -pn="$TLS_PORT"
  docker rm -fv $n >/dev/null

  printf "ssl = on\nssl_cert_file = '/certs/localhost.crt'\nssl_key_file = '/certs/localhost.key'\nssl_ca_file = '/certs/ca.pem'\n" >pg.conf
  printf 'local all all trust\nhostssl all all all scram-sha-256 clientcert=verify-ca\n' >hba.conf; chmod 644 pg.conf hba.conf
  docker run -d --name $n -p "127.0.0.1:$TLS_PORT:5432" -e POSTGRES_PASSWORD="$PASSWORD" "$PG_IMAGE" >/dev/null
  # Over TCP: the server that initdb runs first has only its socket.
  wait_for $n docker exec $n pg_isready -q -h 127.0.0.1
  docker cp certs $n:/certs >/dev/null; for f in pg.conf hba.conf; do docker cp $f $n:/tmp/$f >/dev/null; done
  docker exec -u 0 $n sh -c 'chown -R postgres /certs && chmod 600 /certs/localhost.key
    cat /tmp/pg.conf >>"$PGDATA/postgresql.conf" && cat /tmp/hba.conf >"$PGDATA/pg_hba.conf"'
  docker restart $n >/dev/null; wait_for $n pg_q $n postgres "SELECT 1"
  tls_round postgres pg pg_totals_full "valid client certificate" -e=postgres -un=postgres -hn=localhost -pn="$TLS_PORT"
  docker rm -fv $n >/dev/null
}

# Bug 0037: files whose lengths cannot be right end with exit status 6 and
# their name, and not with a crash or all the memory.
case_damaged-files() {
  local w="$WORK/dmg" e; rm -rf "$w"; mkdir -p "$w/own" "$w/main"
  python3 - "$w" <<'PY'
import sys
w = sys.argv[1]
def num(n):
    out = b""
    while n > 127:
        out, n = out + bytes([n & 127 | 128]), n >> 7
    return out + bytes([n])
def text(s): return num(len(s)) + s.encode()
def table(name, rows, end):
    column = num(1) + text("c") + text("string") + num(0) * 3 + b"\0\0"
    return b"\1" + text(name) + column + b"".join(b"\1\1" + text("r%d" % i) for i in range(rows)) + end
def write(path, content): open(f"{w}/{path}", "wb").write(content)
head, endless = b"DBDR" + num(1) + text("v0.25.3"), b"\1\1" + num(1 << 62)
write("header.dbdata", b"DBDR" + num(1) + num(1 << 62))
write("main/all.dbdata", head + table("a", 1000, b"\0") + table("b", 1000, endless))
write("own/all.dbdata", head + table("a", 1000, b"\0") + b"\0")
write("own/all_b.dbdata", head + table("b", 250000, endless))
PY
  pg_done it_dmg; pg_fresh it_dmg; ch_fresh it_dmg
  pg_q $IT_NAME-pg-dst postgres "CREATE DATABASE it_dmg" >/dev/null
  pg_q $IT_NAME-pg-dst it_dmg "CREATE TABLE a (c text); CREATE TABLE b (c text)" >/dev/null
  ch_q $IT_NAME-ch-dst "CREATE DATABASE it_dmg"
  for e in a b; do ch_q $IT_NAME-ch-dst "CREATE TABLE it_dmg.$e (c String) ENGINE = MergeTree ORDER BY c"; done
  dmg_rows() { # <engine>
    if [ "$1" = pg ]; then pg_q $IT_NAME-pg-dst it_dmg "SELECT (SELECT count(*) FROM a) || ' ' || (SELECT count(*) FROM b)"
    else ch_q $IT_NAME-ch-dst "SELECT concat(toString((SELECT count() FROM it_dmg.a)), ' ', toString((SELECT count() FROM it_dmg.b)))"; fi
  }
  for e in pg ch; do
    rc_is "damaged-files ($e: the header)" 6 "header.dbdata" "restore_${e}_dst" -db=it_dmg -d="$w/header.dbdata"
    rc_is "damaged-files ($e: the main file)" 6 "main/all.dbdata: the file ends too early" "restore_${e}_dst" -db=it_dmg -d="$w/main/all.dbdata"
    expect_eq "damaged-files ($e: nothing was loaded)" "0 0" "$(dmg_rows $e)"
    rc_is "damaged-files ($e: a large table's own file)" 6 "own/all_b.dbdata" "restore_${e}_dst" -db=it_dmg -d="$w/own/all.dbdata"
  done
  # PostgreSQL loads a table in one statement; ClickHouse has the batches before.
  expect_eq "damaged-files (pg: the table is as before)" "1000 0" "$(dmg_rows pg)"
  expect_eq "damaged-files (ch: whole batches)" "1000 200000" "$(dmg_rows ch)"

  # An increment, and a full dump, with an entry that unpacks to 400 MiB.
  ch_q $IT_NAME-ch-src "CREATE TABLE it_dmg.p (id UInt32, m UInt32 MATERIALIZED id * 2) ENGINE = MergeTree PARTITION BY id % 4 ORDER BY id"
  ch_q $IT_NAME-ch-src "INSERT INTO it_dmg.p SELECT number FROM numbers(100)"
  dbdr_ch_src -db=it_dmg --only=data -fmt=native -o="$w/full.zip"
  ch_q $IT_NAME-ch-src "INSERT INTO it_dmg.p VALUES (400)"
  dbdr_ch_src -db=it_dmg --only=data -fmt=native --base="$w/full.zip.manifest.json" -o="$w/inc.zip"
  python3 - "$w" <<'PY'
import sys, zipfile
w = sys.argv[1]
for name, entry in (("inc", "increment.json"), ("full", "columns.json")):
    old, n = zipfile.ZipFile(f"{w}/{name}.zip"), 0
    with zipfile.ZipFile(f"{w}/{name}-long.zip", "w", zipfile.ZIP_DEFLATED) as new:
        for i in old.infolist():
            if not i.filename.endswith("/" + entry):
                new.writestr(i.filename, old.read(i))
                continue
            n += 1
            with new.open(i.filename, "w") as f:
                f.write(b'{"version":1,"tables":[{"name":"')
                for _ in range(400):
                    f.write(b"a" * (1 << 20))
        new.comment = old.comment
    assert n == 1, (name, n)
PY
  ch_q $IT_NAME-ch-dst "DROP DATABASE it_dmg SYNC"
  rc_is "damaged-files (increment.json)" 6 "inc-long.zip" restore_ch_dst -d="$w/full.zip" --increment="$w/inc-long.zip"
  rc_is "damaged-files (increment.json says why)" 6 "increment.json is longer than 64 MiB" restore_ch_dst -d="$w/full.zip" --increment="$w/inc-long.zip"
  rc_is "damaged-files (columns.json)" 6 "columns.json is longer than 64 MiB" restore_ch_dst -d="$w/full-long.zip"
  rm -rf "$w"; pg_done it_dmg; ch_fresh it_dmg; ch_q $IT_NAME-ch-src "DROP DATABASE it_dmg SYNC"
}

# ---------------------------------------------------------------- main

build_dbdr
[[ " ${CASES[*]} " != *" s3-"* && " ${CASES[*]} " != *" resume-dump "* && " ${CASES[*]} " != *"-incremental "* ]] || build_minio
log "starting servers ($CH_IMAGE, $PG_IMAGE) on 127.0.0.1:$BASE-$((BASE + 5)), fault proxy on $PROXY"
start_servers
load_fixture
check_fixture_totals

for c in "${CASES[@]}"; do
  log "case $c"
  reset_destinations
  # Each case runs in a subshell with errexit on, so a dump or restore
  # that errors fails that case and the run carries on with the next.
  # (Not inside an `if`: bash ignores errexit in a condition.)
  set +e
  ( trap stop_proxy EXIT; set -e; "case_$c" )
  rc=$?
  set -e
  stop_proxy
  if [ $rc -eq 0 ]; then PASSED+=("$c"); else FAILED+=("$c")
    # A case can stop on a command whose output went to a file.
    l="$(ls -t "$WORK"/v?/*.log 2>/dev/null | head -1 || true)"; [ -z "$l" ] || { echo "the last output in ${l##*/}:"; tail -5 "$l"; } >&2; fi
done

echo
echo "passed: ${#PASSED[@]}  failed: ${#FAILED[@]}"
if [ ${#FAILED[@]} -gt 0 ]; then
  echo "failed cases: ${FAILED[*]}" >&2
  exit 1
fi
