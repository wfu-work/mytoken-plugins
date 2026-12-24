#!/usr/bin/env bash
set -euo pipefail
export CGO_ENABLED=0
repo="${MARKET_REPO:-wfu-work/mytoken-plugins}"
tag="${1:?supply a new tag}"
dir="${2:?supply an archive directory}"
key="${3:?supply an external signing key path}"
[[ "$tag" =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]+$ && "$repo" =~ ^[a-zA-Z0-9_-]+/[a-zA-Z0-9_.-]+$ ]] || exit 2
[[ -z "$(git status --porcelain)" ]] || { echo "Commit reviewed changes first." >&2; exit 1; }
[[ "$(git remote get-url origin)" == "git@github.com:$repo.git" || "$(git remote get-url origin)" == "https://github.com/$repo.git" || "$(git remote get-url origin)" == "https://github.com/$repo" ]] || exit 2
git fetch origin main
[[ "$(git rev-parse HEAD)" == "$(git rev-parse origin/main)" ]] || { echo "Review and pin the current main commit." >&2; exit 1; }
go vet ./...
go test ./...
go run . review
go run . review -registry submissions
go run . build -key "$key" -dir "$dir" -base "/$repo/releases/download/$tag/"
cp "$dir/index.json" "$dir/index.json.sig" .
git add index.json index.json.sig
git commit -m "Release $tag" -- index.json index.json.sig
git push origin HEAD:main
gh release create "$tag" --repo "$repo" --target "$(git rev-parse HEAD)" --draft --title "词渡插件市场 · $tag" --notes 'Signed market index and platform-specific packages for myToken.'
# Only upload files covered by the signed index.
work="$(mktemp -d)"
trap 'rm -f "$work/files" "$work/local" "$work/remote"; rmdir "$work"' EXIT
go run . files -dir "$dir" > "$work/files"
printf '%s\n' index.json index.json.sig >> "$work/files"
(
  cd "$dir"
  xargs -n 20 gh release upload "$tag" --repo "$repo" < "$work/files"
  if command -v sha256sum >/dev/null; then
    xargs sha256sum < "$work/files"
  else
    xargs shasum -a 256 < "$work/files"
  fi | LC_ALL=C sort > "$work/local"
)
gh release view "$tag" --repo "$repo" --json assets --jq '.assets[] | ((.digest | sub("^sha256:";"")) + "  " + .name)' | LC_ALL=C sort > "$work/remote"
diff -u "$work/local" "$work/remote"
gh release edit "$tag" --repo "$repo" --draft=false --latest
