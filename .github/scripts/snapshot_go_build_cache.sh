#!/usr/bin/env bash
set -Eeuo pipefail

if [[ $# != 2 ]]; then
  echo "usage: $0 <cache-dir> <manifest>" >&2
  exit 2
fi

cache_dir=$1
manifest=$2
script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
mkdir -p -- "$cache_dir" "$(dirname "$manifest")"
temporary_dir=$(mktemp -d)
trap 'rm -rf -- "$temporary_dir"' EXIT
LC_ALL=C find "$cache_dir" -mindepth 1 \( -type f -o -type d \) -printf '%P\t%T@\t%y\n' \
  | LC_ALL=C sort -t $'\t' -k1,1 > "$temporary_dir/entries.tsv"
python3 "$script_dir/go_build_cache_index_hashes.py" \
  "$cache_dir" "$temporary_dir/entries.tsv" "$manifest"
