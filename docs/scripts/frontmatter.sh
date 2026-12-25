#!/usr/bin/env bash
set -euo pipefail

base=${1?expected a base revision}
since=$(git merge-base HEAD "$base")
paths=$(mktemp)
trap 'rm -f "$paths"' EXIT

# Without explicit paths, -changed still validates every tracked header.
git diff --name-only -z --diff-filter=AMR "$since" -- '*.md' > "$paths"
[[ -s $paths ]] || exit 0

if ! xargs -0 go run go.kenn.io/kit/cmd/kennlint@v0.71.0 frontmatter -changed "$base" -- < "$paths"; then
  echo 'Follow https://github.com/kenn-io/kit/blob/main/docs/adopting-docs.md and rerun make docs-frontmatter.' >&2
  exit 1
fi
