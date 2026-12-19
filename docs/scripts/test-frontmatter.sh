#!/usr/bin/env bash
set -euo pipefail

root=$PWD
repo=$(mktemp -d)
trap 'rm -rf "$repo"' EXIT
cd -P "$repo"
git init -q
mkdir -p docs/development
guide=docs/development/contributing.md
cat > "$guide" << 'MARKDOWN'
---
type: Guide
title: Contributing
description: How to contribute.
generated: { by: human:editor, at: "2026-01-01T00:00:00Z" }
---

# Contributing

Run the tests.
MARKDOWN
echo legacy > legacy.md
git add legacy.md "$guide"
git -c user.name=Test -c user.email=test@example.org commit -qm baseline

check() {
  bash "$root/docs/scripts/frontmatter.sh" "${1-HEAD}"
}

reject() {
  local output
  if output=$(check "${2-HEAD}" 2>&1) || [[ $output != *"$1"* ]]; then
    printf 'Expected failure mentioning %s, got %s\n' "$1" "$output" >&2
    exit 1
  fi
}

check
reject invalid-base invalid-base
git mv legacy.md 'new guide.md'
reject 'new guide.md'
git rm -qf 'new guide.md'
check
echo welcome > README.md
git add README.md
printf '\n' >> "$guide"
check
echo 'Run the formatter.' >> "$guide"
reject "$guide: content changed"
