#!/usr/bin/env bash
set -euo pipefail
export CGO_ENABLED=0
repo="${MARKET_REPO:-wfu-work/mytoken-plugins}"
tag="${1:?supply a new tag}"
dir="${2:?supply an archive directory}"
key="${3:-}"
[[ "$tag" =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]+$ && "$repo" =~ ^[a-zA-Z0-9_-]+/[a-zA-Z0-9_.-]+$ ]] || exit 2
[[ -z "$(git status --porcelain)" ]] || { echo "Commit reviewed changes first." >&2; exit 1; }
[[ "$(git remote get-url origin)" == "git@github.com:$repo.git" || "$(git remote get-url origin)" == "https://github.com/$repo.git" || "$(git remote get-url origin)" == "https://github.com/$repo" ]] || exit 2
git fetch origin main
[[ "$(git rev-parse HEAD)" == "$(git rev-parse origin/main)" ]] || { echo "Review and pin the current main commit." >&2; exit 1; }
gh auth status --hostname github.com >/dev/null
if gh release view "$tag" --repo "$repo" --json tagName >/dev/null 2>&1; then
  echo "Release tag already exists, choose a new tag." >&2
  exit 1
fi
go run . check-key -key "$key"
go vet ./...
go test ./...
go run . review
go run . review -registry submissions
go run . build -key "$key" -dir "$dir" -base "/$repo/releases/download/$tag/"
go run . verify -dir "$dir" -index-only -newer-than .
cp "$dir/index.json" "$dir/index.json.sig" .
git add index.json index.json.sig
git commit -m "Release $tag" -- index.json index.json.sig
git push origin HEAD:main
gh release create "$tag" --repo "$repo" --target "$(git rev-parse HEAD)" --draft --title "词渡插件市场 · $tag" --notes 'Signed myToken plugin packages and a non-expiring index. Update the gateway to a version supporting indexes without expires_at.'
# Only upload files covered by the signed index.
work="$(mktemp -d)"
trap 'rm -f "$work/files" "$work/local" "$work/remote" "$work/todo"; rmdir "$work"' EXIT
go run . files -dir "$dir" > "$work/files"
printf '%s\n' index.json index.json.sig >> "$work/files"
(
  cd "$dir"
  if command -v sha256sum >/dev/null; then
    xargs sha256sum < "$work/files"
  else
    xargs shasum -a 256 < "$work/files"
  fi | LC_ALL=C sort > "$work/local"
)
# Only retry missing assets. Never overwrite an asset or publish a partial draft.
for attempt in 1 2 3 4; do
  if ! gh release view "$tag" --repo "$repo" --json assets,isDraft --jq 'if .isDraft then .assets[] | ((.digest | sub("^sha256:";"")) + "  " + .name) else error("not a draft") end' | LC_ALL=C sort > "$work/remote"; then
    sleep 3
    continue
  fi
  if [[ -n "$(LC_ALL=C comm -13 "$work/local" "$work/remote")" ]]; then
    echo "Draft contains an unexpected or corrupt asset." >&2
    exit 1
  fi
  LC_ALL=C comm -23 "$work/local" "$work/remote" | awk '{print $2}' > "$work/todo"
  [[ -s "$work/todo" ]] || break
  echo "Uploading $(wc -l < "$work/todo" | tr -d ' ') assets (attempt $attempt)"
  (cd "$dir" && xargs -P 4 -n 12 gh release upload "$tag" --repo "$repo" < "$work/todo") || echo "Rechecking incomplete uploads..." >&2
done
gh release view "$tag" --repo "$repo" --json assets,isDraft --jq 'if .isDraft then .assets[] | ((.digest | sub("^sha256:";"")) + "  " + .name) else error("not a draft") end' | LC_ALL=C sort > "$work/remote"
diff -u "$work/local" "$work/remote"
gh release edit "$tag" --repo "$repo" --draft=false --latest
