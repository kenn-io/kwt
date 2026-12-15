#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
sync_script="$repo_root/docs/scripts/sync-assets.sh"
scratch_root="$(mktemp -d "${TMPDIR:-/tmp}/kwt-docs-assets-test.XXXXXX")"
trap 'rm -rf "$scratch_root"' EXIT

# Keep fixture Git commands independent of the caller's repository and config.
while IFS= read -r name; do
  case "$name" in GIT_*) unset "$name" ;; esac
done < <(compgen -e)
export GIT_CONFIG_GLOBAL="$scratch_root/gitconfig"
export GIT_CONFIG_NOSYSTEM=1
: > "$GIT_CONFIG_GLOBAL"

asset_repo="$scratch_root/assets"
destination="$scratch_root/materialized"
caller_git_dir="$(git -C "$repo_root" rev-parse --absolute-git-dir)"
fetch_head_snapshot="$scratch_root/FETCH_HEAD.before"
shallow_snapshot="$scratch_root/shallow.before"

if [[ -f "$caller_git_dir/FETCH_HEAD" ]]; then
  cp "$caller_git_dir/FETCH_HEAD" "$fetch_head_snapshot"
fi
if [[ -f "$caller_git_dir/shallow" ]]; then
  cp "$caller_git_dir/shallow" "$shallow_snapshot"
fi

assert_caller_metadata_unchanged() {
  if [[ -f "$fetch_head_snapshot" ]]; then
    cmp "$fetch_head_snapshot" "$caller_git_dir/FETCH_HEAD"
  else
    test ! -e "$caller_git_dir/FETCH_HEAD"
  fi

  if [[ -f "$shallow_snapshot" ]]; then
    cmp "$shallow_snapshot" "$caller_git_dir/shallow"
  else
    test ! -e "$caller_git_dir/shallow"
  fi
}

export KWT_WEBSITE_ASSETS_BRANCH=website-assets
git init -q -b website-assets "$asset_repo"
git -C "$asset_repo" config user.name "kwt docs test"
git -C "$asset_repo" config user.email "docs-test@kwt.sh"
printf '\211PNG\r\n\032\nfixture' > "$asset_repo/og.png"
printf '\211PNG\r\n\032\nsquare' > "$asset_repo/og-square.png"
git -C "$asset_repo" add og.png og-square.png
git -C "$asset_repo" commit -q -m "Add fixture asset"

KWT_WEBSITE_ASSETS_REMOTE="$asset_repo" \
KWT_DOCS_ASSET_DIR="$destination" \
  "$sync_script"

cmp "$asset_repo/og.png" "$destination/og.png"
cmp "$asset_repo/og-square.png" "$destination/og-square.png"
(cd "$destination" && shasum -a 256 -c .website-assets.synced)
assert_caller_metadata_unchanged

printf 'preserve-me' > "$destination/og.png"
git -C "$asset_repo" rm -q og-square.png
git -C "$asset_repo" commit -q -m "Remove fixture asset"

if KWT_WEBSITE_ASSETS_REMOTE="$asset_repo" \
  KWT_DOCS_ASSET_DIR="$destination" \
  "$sync_script" 2>/dev/null; then
  echo "sync unexpectedly accepted an incomplete asset branch" >&2
  exit 1
fi

test "$(cat "$destination/og.png")" = "preserve-me"
assert_caller_metadata_unchanged
