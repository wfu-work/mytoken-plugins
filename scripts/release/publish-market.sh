#!/usr/bin/env bash
set -euo pipefail
export CGO_ENABLED=0
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
out="${MARKET_DIST:-$PWD/build/market}"
targets=darwin/arm64,darwin/amd64,windows/amd64,windows/arm64,linux/amd64,linux/arm64

case "${FULL:-0}" in
  0) mode=-full=false ;;
  1) mode=-full ;;
  *) echo "FULL must be 0 or 1" >&2; exit 2 ;;
esac

build_packages() {
  mkdir -p "$out"
  go run . plan "$mode" -modules "$out/modules.txt"
  bash scripts/release/package-plugins.sh --clean --targets "$targets" --out-dir "$out" --modules-file "$out/modules.txt"
  go run . check-packages -incremental "$mode" -dir "$out" -targets "$targets"
  # Keep a verifiable artifact even for an index-only release.
  (cd "$out" && if command -v sha256sum >/dev/null; then sha256sum modules.txt; else shasum -a 256 modules.txt; fi) >> "$out/SHA256SUMS"
}

case "${1:-}" in
  plan) go run . plan "$mode" ;;
  build) build_packages ;;
  check) go run . check-key ;;
  sign)
    go run . build -incremental "$mode" -dir "$out"
    go run . verify -incremental -dir "$out" -newer-than .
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
  *) echo "Usage: $0 plan | check | build | sign | publish [tag] | release [tag]" >&2; exit 2 ;;
esac
