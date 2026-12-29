#!/usr/bin/env bash
set -euo pipefail
export CGO_ENABLED=0
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
out="${MARKET_DIST:-$PWD/build/market}"
targets=darwin/arm64,darwin/amd64,windows/amd64,windows/arm64,linux/amd64,linux/arm64

build_packages() {
  bash scripts/release/package-plugins.sh --clean --targets "$targets" --out-dir "$out"
  go run . check-packages -dir "$out" -targets "$targets"
}

case "${1:-}" in
  build) build_packages ;;
  check) go run . check-key ;;
  sign)
    go run . build -dir "$out"
    go run . verify -dir "$out" -newer-than .
    ;;
  publish|release)
    tag="${2:-${MARKET_TAG:-market-$(date -u +%Y.%m.%d.%H%M%S)}}"
    [[ "$tag" =~ ^market-[0-9]+(\.[0-9]+)+$ ]] || { echo "Expected market-YYYY.MM.DD.N" >&2; exit 2; }
    if [[ "$1" == release ]]; then
      [[ -z "$(git status --porcelain)" ]] || { echo "Commit reviewed changes first." >&2; exit 1; }
      build_packages
    fi
    bash publish.sh "$tag" "$out"
    ;;
  *) echo "Usage: $0 check | build | sign | publish [tag] | release [tag]" >&2; exit 2 ;;
esac
