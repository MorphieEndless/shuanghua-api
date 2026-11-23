#!/usr/bin/env bash
set -euo pipefail

if [ "$#" -eq 0 ]; then
  set -- HEAD
fi

commits=$(git rev-list "$@")
tags=$(git -c versionsort.suffix=- ls-remote --tags --sort=-version:refname \
  https://github.com/QuantumNous/new-api.git 'refs/tags/v[0-9]*')

# Match official tag targets against the source history, including merge parents.
version=$(printf '%s\n%s\n' "$commits" "$tags" | awk '
  NF == 1 { reachable[$1] = 1 }
  NF == 2 && ($1 in reachable) && version == "" {
    tag = $2
    sub(/^refs\/tags\//, "", tag)
    sub(/\^\{\}$/, "", tag) # Peel markers are present for annotated tags.
    if (tag ~ /^v[0-9]+\.[0-9]+\.[0-9]+([+-][0-9A-Za-z.+-]+)?$/) {
      version = tag
    }
  }
  END { if (version != "") print version }
')

if [ -z "$version" ]; then
  echo 'No official release tag was found in the source history.' >&2
  exit 1
fi

printf '%s\n' "$version"
