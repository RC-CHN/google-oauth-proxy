#!/usr/bin/env bash
# Create the per-version release commit and tag required by the release workflow.
set -euo pipefail

usage() {
  echo "usage: $0 <version>   (for example: $0 0.2.0)" >&2
  exit 1
}

version="${1:-}"
[ -n "$version" ] || usage
version="${version#v}"
if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+([-.][0-9A-Za-z.-]+)?$ ]]; then
  echo "error: version must look like 0.1.0 or 0.1.0-rc.1" >&2
  exit 1
fi
tag="v${version}"

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

branch="$(git branch --show-current)"
if [ "$branch" != "main" ]; then
  echo "error: releases must be created from the main branch (current: ${branch:-detached})" >&2
  exit 1
fi
if [ -n "$(git status --porcelain)" ]; then
  echo "error: working tree is not clean" >&2
  exit 1
fi
if git rev-parse -q --verify "refs/tags/${tag}" >/dev/null; then
  echo "error: tag ${tag} already exists" >&2
  exit 1
fi

printf '%s\n' "$version" > VERSION
node -e '
const fs = require("node:fs");
const path = "web/package.json";
const pkg = JSON.parse(fs.readFileSync(path, "utf8"));
pkg.version = process.argv[1];
fs.writeFileSync(path, JSON.stringify(pkg, null, 2) + "\n");
' "$version"

git add VERSION web/package.json
if git diff --cached --quiet; then
  git commit --allow-empty -m "chore: release ${tag}"
else
  git commit -m "chore: release ${tag}"
fi
git tag -a "${tag}" -m "chore: release ${tag}"

echo "Created release commit and tag ${tag}."
echo "Push with: git push origin main && git push origin ${tag}"
