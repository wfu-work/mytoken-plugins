#!/usr/bin/env bash
set -euo pipefail
export CGO_ENABLED=0
repo="${MARKET_REPO:-wfu-work/mytoken-plugins}"
tag="${1:?supply a new tag}"
dir="${2:?supply an archive directory}"
key="${3:?supply an external signing key path}"
[[ "$tag" =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]+$ && "$repo" =~ ^[a-zA-Z0-9_-]+/[a-zA-Z0-9_.-]+$ ]] || exit 2
go test ./...
go run . review
go run . build -key "$key" -dir "$dir" -base "/$repo/releases/download/$tag/"
cp "$dir/index.json" "$dir/index.json.sig" .
git add index.json index.json.sig
git commit -m "Release $tag" -- index.json index.json.sig
git push origin HEAD:main
gh release create "$tag" --repo "$repo" --target "$(git rev-parse HEAD)" --draft --title "词渡插件市场 · $tag" --notes 'Signed market index and platform-specific packages for myToken.'
# Only upload files covered by the signed index.
go run . files -dir "$dir" | while IFS= read -r file; do
  gh release upload "$tag" --repo "$repo" "$dir/$file"
done
gh release upload "$tag" --repo "$repo" "$dir/index.json" "$dir/index.json.sig"
gh release edit "$tag" --repo "$repo" --draft=false --latest
