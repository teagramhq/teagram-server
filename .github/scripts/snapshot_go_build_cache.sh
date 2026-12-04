#!/usr/bin/env bash
set -Eeuo pipefail

if [[ $# != 2 ]]; then
  echo "usage: $0 <cache-dir> <manifest>" >&2
  exit 2
fi

cache_dir=$1
manifest=$2
mkdir -p -- "$cache_dir" "$(dirname "$manifest")"
LC_ALL=C find "$cache_dir" -mindepth 1 \( -type f -o -type d \) -printf '%P\t%T@\t%y\n' \
  | LC_ALL=C sort -t $'\t' -k1,1 > "$manifest"
