#!/usr/bin/env bash
set -Eeuo pipefail

if [[ $# != 2 ]]; then
  echo "usage: $0 <cache-dir> <manifest>" >&2
  exit 2
fi

cache_dir=$1
manifest=$2
mkdir -p -- "$cache_dir" "$(dirname "$manifest")"
find "$cache_dir" -type f -printf '%P\n' | LC_ALL=C sort -u > "$manifest"
