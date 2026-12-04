#!/usr/bin/env bash
set -Eeuo pipefail

if [[ $# != 3 ]]; then
  echo "usage: $0 <cache-dir> <baseline-manifest> <archive>" >&2
  exit 2
fi

cache_dir=$1
baseline=$2
archive=$3
if [[ ! -d "$cache_dir" ]]; then
  echo "Go build cache directory does not exist: $cache_dir" >&2
  exit 1
fi
if [[ ! -f "$baseline" ]]; then
  echo "Go build cache baseline is missing: $baseline" >&2
  exit 1
fi

cache_parent=$(dirname "$cache_dir")
cache_name=$(basename "$cache_dir")
temporary_dir=$(mktemp -d)
trap 'rm -rf -- "$temporary_dir"' EXIT

find "$cache_dir" -type f -printf '%P\n' | LC_ALL=C sort -u > "$temporary_dir/current.list"
# Go build cache entries are immutable, so the baseline's paths need no new copy.
LC_ALL=C comm -13 "$baseline" "$temporary_dir/current.list" > "$temporary_dir/delta.list"
while IFS= read -r path; do
  printf '%s/%s\n' "$cache_name" "$path"
done < "$temporary_dir/delta.list" > "$temporary_dir/archive.list"

mkdir -p -- "$(dirname "$archive")"
if [[ -s "$temporary_dir/archive.list" ]]; then
  tar -cf "$archive" -C "$cache_parent" -T "$temporary_dir/archive.list"
else
  tar -cf "$archive" --no-recursion -C "$cache_parent" "$cache_name"
fi

file_count=$(wc -l < "$temporary_dir/delta.list")
archive_size=$(stat -c '%s' "$archive")
printf 'Archived %s new Go build cache files (%s bytes)\n' "$file_count" "$archive_size"
