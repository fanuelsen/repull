#!/bin/sh
# Usage: release-notes.sh <tag> <repo-url>
# Prints the commits since the previous version tag as Markdown, for the
# Forgejo and GitHub release pages. Needs full history and tags.
set -eu
tag=$1
repo=$2

prev=$(git describe --tags --abbrev=0 --match 'v*' "$tag^" 2>/dev/null || true)

echo "## Changes"
echo
if [ -n "$prev" ]; then
  git log --no-merges --format='- %s (%h)' "$prev..$tag"
  echo
  echo "**Full diff:** $repo/compare/$prev...$tag"
else
  git log --no-merges --format='- %s (%h)' "$tag"
fi
