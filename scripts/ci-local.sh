#!/usr/bin/env bash
# Runs on this machine what .github/workflows/ci.yml runs on GitHub, so
# that a commit is known to pass before it is pushed.
#
#   scripts/ci-local.sh           # everything
#   scripts/ci-local.sh --quick   # without the integration jobs
#
# Needs: go, docker. The integration jobs run in a Linux container, as
# they do on GitHub: a check that only works with macOS's own tools (a
# "stat -f", say) fails here too, and not only after the push.
#
# The two integration jobs (PostgreSQL 17, and 18 with pgvector) are each
# cut into two halves that run every case between them; CI_JOBS of the
# four run at a time (default 2). Give Docker at least 6 GB of memory.
# The job on ClickHouse 24.8 runs after them.
#
# The images are the ones ci.yml and scripts/integration.sh name. The
# logs are kept in the directory printed at the start.

set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT" || exit 1

QUICK=0
[ "${1:-}" = "--quick" ] && QUICK=1
JOBS="${CI_JOBS:-2}"
LOGS="$(mktemp -d "${TMPDIR:-/tmp}/dbdr-ci.XXXXXX")"
RUNNER="dbdr-ci-local-$$"
echo "logs in $LOGS"

VULN="$(sed -n 's/.*go run \(golang.org\/x\/vuln\/cmd\/govulncheck@[^ ]*\).*/\1/p' .github/workflows/ci.yml | head -1)"
PG18="$(sed -n 's/^ *PG_IMAGE: *//p' .github/workflows/ci.yml | tr -d '"' | head -1)"
MINIO="$(sed -n 's/^MINIO_VERSION="\(.*\)"$/\1/p' scripts/integration.sh)"
GOVER="$(sed -n 's/^go //p' go.mod)"
if [ -z "$VULN" ] || [ -z "$PG18" ] || [ -z "$GOVER" ] || [ -z "$MINIO" ]; then
  echo "cannot read the govulncheck version, the PG_IMAGE, the Go version or the MinIO version from ci.yml, go.mod and integration.sh" >&2; exit 1
fi

FAILED=0
# step <name> <command...> -- in the background, output to a log.
PIDS=(); NAMES=()
step() {
  local name="$1"; shift
  "$@" >"$LOGS/$name.log" 2>&1 &
  PIDS+=($!); NAMES+=("$name")
}
finish_steps() {
  local i
  for i in "${!PIDS[@]}"; do
    if wait "${PIDS[$i]}"; then echo "ok   ${NAMES[$i]}"
    else echo "FAIL ${NAMES[$i]}:"; tail -25 "$LOGS/${NAMES[$i]}.log"; FAILED=1; fi
  done
  PIDS=(); NAMES=()
}

gofmt_check() { local out; out="$(gofmt -l cmd internal scripts)"; [ -z "$out" ] || { echo "not formatted: $out"; return 1; }; }
step gofmt gofmt_check
step vet go vet ./...
step test go test -race -count=1 ./...
step test-fips env GODEBUG=fips140=only go test -count=1 ./internal/envelope
step build go build ./...
step build-windows env GOOS=windows GOARCH=amd64 go build -o /dev/null ./cmd/dbdr
step build-linux env GOOS=linux GOARCH=arm64 go build -o /dev/null ./cmd/dbdr
step govulncheck go run "$VULN" ./...
finish_steps
if [ "$FAILED" = 1 ] || [ "$QUICK" = 1 ]; then exit "$FAILED"; fi

# The Linux machine the harness runs on. The working tree is copied in
# (git's list of files, so nothing ignored), not mounted: a Docker VM
# does not see every folder of the host.
mkdir "$LOGS/src"
git ls-files -co --exclude-standard -z | while IFS= read -r -d '' f; do
  [ -f "$f" ] || continue
  mkdir -p "$LOGS/src/$(dirname "$f")" && cp -p "$f" "$LOGS/src/$f"
done
cat > "$LOGS/Dockerfile" <<EOF
FROM golang:$GOVER-bookworm
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends docker.io python3 sudo time unzip >/dev/null
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
RUN GOBIN=/usr/local/bin go install github.com/minio/minio@$MINIO
COPY . .
RUN go build ./...
EOF
docker build -q -t "$RUNNER" -f "$LOGS/Dockerfile" "$LOGS/src" >"$LOGS/image.log" 2>&1 \
  || { echo "FAIL could not build the Linux runner:"; tail -20 "$LOGS/image.log"; exit 1; }
rm -rf "$LOGS/src"
trap 'docker rmi -f "$RUNNER" >/dev/null 2>&1' EXIT

ALL="$(sed -n '/^ALL_CASES=(/,/)/p' scripts/integration.sh | tr -d '()' | sed 's/^ALL_CASES=//' | tr -s ' \n' ' ')"
half() { echo "$ALL" | tr ' ' '\n' | sed '/^$/d' | awk -v h="$1" 'NR % 2 == h' | tr '\n' ' '; }

# The cases that ci.yml runs on ClickHouse 24.8 too.
CH24="$(sed -n 's/^ *CH_IMAGE: *//p' .github/workflows/ci.yml)"
CH24_CASES="$(sed -n '/CH_IMAGE:/,$p' .github/workflows/ci.yml | grep -oE '(ch|portable)-[a-z-]+' | tr '\n' ' ')"

# integration <name> <port base> <pg image or ""> <require vector> <cases> [<ch image>]
# docker.sock is the Docker the runner itself is started by, so the
# harness's servers are its neighbours; the network is the VM's own.
integration() {
  local name="$1" base="$2" image="$3" vector="$4" cases="$5" ch="${6:-}"
  # shellcheck disable=SC2086
  docker run --rm --privileged --network host -v /var/run/docker.sock:/var/run/docker.sock \
    -e IT_NAME="dbdr-it-$name" -e IT_PORT_BASE="$base" -e IT_REQUIRE_SMALL_DISK=1 \
    -e MINIO_BIN=/usr/local/bin/minio ${image:+-e PG_IMAGE="$image"} ${ch:+-e CH_IMAGE="$ch"} ${vector:+-e IT_REQUIRE_VECTOR=1} \
    "$RUNNER" scripts/integration.sh $cases
}

# Fetch the servers' images first: a registry that drops one request
# should not cost a shard.
for image in "$(sed -n 's/^CH_IMAGE=.*:-\(.*\)}"$/\1/p' scripts/integration.sh)" "$(sed -n 's/^PG_IMAGE=.*:-\(.*\)}"$/\1/p' scripts/integration.sh)" "$PG18" "$CH24"; do
  docker image inspect "$image" >/dev/null 2>&1 && continue
  for try in 1 2 3 4; do
    docker pull -q "$image" >/dev/null && break
    [ $try -lt 4 ] || { echo "FAIL could not pull $image"; exit 1; }
    sleep $((try * 5))
  done
done

RUNS=("pg17a|19000||" "pg17b|19010||" "pg18a|19020|$PG18|1" "pg18b|19030|$PG18|1")
for ((i = 0; i < ${#RUNS[@]}; i += JOBS)); do
  for run in "${RUNS[@]:i:JOBS}"; do
    IFS='|' read -r name base image vector <<<"$run"
    case "$name" in *a) h=1 ;; *) h=0 ;; esac
    step "integration-$name" integration "$name" "$base" "$image" "$vector" "$(half $h)"
  done
  finish_steps
done
step "integration-ch24" integration ch24 19040 "" "" "$CH24_CASES" "$CH24"
finish_steps
grep -h "^passed:\|^skip " "$LOGS"/integration-*.log
exit "$FAILED"
