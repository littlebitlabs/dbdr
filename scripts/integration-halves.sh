#!/usr/bin/env bash
# All cases of integration.sh, in two halves at the same time, each with
# servers and ports of its own. For a machine that has nothing else to do,
# as in CI: one after the other they take about 20 minutes. The environment
# is passed on (see integration.sh). Exits non-zero if a half fails.
set -uo pipefail
cd "$(dirname "$0")/.." || exit 1

cases="$(sed -n '/^ALL_CASES=(/,/)/p' scripts/integration.sh | tr -d '()' | sed 's/^ALL_CASES=//' | tr -s ' \n' '\n' | sed '/^$/d')"
total="$(echo "$cases" | wc -l)"
[ "$total" -gt 40 ] || { echo "FAIL: read only $total cases from integration.sh"; exit 1; }
half() { echo "$cases" | awk -v h="$1" 'NR % 2 == h' | tr '\n' ' '; }

logs="$(mktemp -d)"
base="${IT_PORT_BASE:-19000}"
# shellcheck disable=SC2046
IT_NAME=dbdr-it-a IT_PORT_BASE=$base scripts/integration.sh $(half 1) >"$logs/a" 2>&1 & a=$!
# shellcheck disable=SC2046
IT_NAME=dbdr-it-b IT_PORT_BASE=$((base + 10)) scripts/integration.sh $(half 0) >"$logs/b" 2>&1 & b=$!
failed=0
wait $a || failed=1
wait $b || failed=1
cat "$logs/a" "$logs/b"
rm -rf "$logs"
[ $failed = 0 ] || echo "FAIL: see the lines with FAIL above"
exit $failed
