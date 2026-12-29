#!/usr/bin/env bash
#
# Writes a CycloneDX SBOM beside each release archive (issue #34), read
# from the binary inside it, and checks that it lists every module that
# binary was built from and the Go version that built it.
#
#   scripts/sbom.sh [dir]    # dir holds the archives of build.sh --archive (default dist)

set -euo pipefail

DIR="$(cd "${1:-dist}" && pwd)"
cd "$(dirname "${BASH_SOURCE[0]}")/.."
TOOL=github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@v1.12.0

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
GOBIN="$WORK" go install "$TOOL"

count=0
for archive in "$DIR"/dbdr_*.tar.gz "$DIR"/dbdr_*.zip; do
  [ -f "$archive" ] || continue
  base="$(basename "$archive")"; base="${base%.tar.gz}"; base="${base%.zip}"
  version="${base#dbdr_}"; version="${version%_*_*}"
  arch="${base##*_}"; os="${base%_*}"; os="${os##*_}"
  mkdir "$WORK/$base"
  case "$archive" in
    *.zip) unzip -q "$archive" -d "$WORK/$base" ;;
    *) tar -xzf "$archive" -C "$WORK/$base" ;;
  esac
  binary="$(find "$WORK/$base" -type f -name 'dbdr_*')"
  out="$DIR/$base.cdx.json"
  # The tool takes the platform from its environment, not from the binary.
  GOOS="$os" GOARCH="$arch" "$WORK/cyclonedx-gomod" bin -json -std -version "$version" -output "$out" "$binary" 2>"$WORK/log" || { cat "$WORK/log" >&2; exit 1; }
  go version -m "$binary" | python3 -c '
import json, sys
lines = sys.stdin.read().splitlines()
want = {tuple(l.split()[1:3]) for l in lines if l.split()[:1] == ["dep"]}
want.add(("std", lines[0].split()[-1]))
bom = json.load(open(sys.argv[1]))
have = {(c["name"], c["version"]) for c in bom["components"]}
missing = sorted(want - have)
if missing:
    sys.exit(f"{sys.argv[1]}: missing from the SBOM: {missing}")
main = bom["metadata"]["component"]
if main["version"] != sys.argv[2]:
    sys.exit(sys.argv[1] + ": names version " + main["version"] + ", want " + sys.argv[2])
for part in ("goos=" + sys.argv[3], "goarch=" + sys.argv[4]):
    if part not in main["purl"]:
        sys.exit(sys.argv[1] + ": " + part + " is not in " + main["purl"])
' "$out" "$version" "$os" "$arch"
  echo "ok   $(basename "$out")"
  count=$((count + 1))
done
[ $count -gt 0 ] || { echo "no archives in $DIR" >&2; exit 1; }
