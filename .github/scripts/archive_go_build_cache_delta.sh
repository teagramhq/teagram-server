#!/usr/bin/env bash
set -Eeuo pipefail

if [[ $# != 5 ]]; then
  echo "usage: $0 <cache-dir> <baseline-manifest> <archive> <mtime-manifest> <trim-state>" >&2
  exit 2
fi

cache_dir=$1
baseline=$2
archive=$3
mtime_manifest=$4
trim_state=$5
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
script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
temporary_dir=$(mktemp -d)
trap 'rm -rf -- "$temporary_dir"' EXIT

LC_ALL=C find "$cache_dir" -mindepth 1 \( -type f -o -type d \) \
  -printf '%P\t%T@\t%y\n' \
  | LC_ALL=C sort -t $'\t' -k1,1 > "$temporary_dir/current-entries.tsv"
python3 "$script_dir/go_build_cache_index_hashes.py" \
  "$cache_dir" "$temporary_dir/current-entries.tsv" "$temporary_dir/current.tsv"
awk -F '\t' '$3 == "f" { print $1 }' "$baseline" > "$temporary_dir/baseline.list"
awk -F '\t' '$3 == "f" { print $1 }' "$temporary_dir/current.tsv" > "$temporary_dir/current.list"
# Cache payloads are immutable, but Go rewrites action indexes when an action
# starts producing a different output. Record refreshed mtimes separately.
: > "$temporary_dir/updated-indexes.list"
LC_ALL=C comm -13 "$temporary_dir/baseline.list" "$temporary_dir/current.list" \
  > "$temporary_dir/delta.list"
LC_ALL=C join -t $'\t' "$baseline" "$temporary_dir/current.tsv" \
  | awk -F '\t' -v updated_indexes="$temporary_dir/updated-indexes.list" \
      '$2 != $5 || $3 != $6 {
        print $1 "\t" $5
      }
      $1 ~ /-a$/ && $6 == "f" && $4 != $7 {
        print $1 > updated_indexes
      }' > "$temporary_dir/touched.tsv"
cat "$temporary_dir/delta.list" "$temporary_dir/updated-indexes.list" \
  | LC_ALL=C sort -u > "$temporary_dir/archive-files.list"
while IFS= read -r path; do
  printf '%s/%s\n' "$cache_name" "$path"
done < "$temporary_dir/archive-files.list" > "$temporary_dir/archive.list"

mkdir -p -- "$(dirname "$archive")" "$(dirname "$mtime_manifest")" \
  "$(dirname "$trim_state")"
if [[ -s "$temporary_dir/touched.tsv" ]]; then
  cp -- "$temporary_dir/touched.tsv" "$mtime_manifest"
else
  printf 'unchanged\n' > "$mtime_manifest"
fi
trim_changed=0
if grep -Fqx 'trim.txt' "$temporary_dir/delta.list"; then
  trim_changed=1
fi
if awk -F '\t' '$1 == "trim.txt" { found = 1 } END { exit !found }' \
  "$temporary_dir/touched.tsv"; then
  trim_changed=1
fi
if (( trim_changed )) && [[ -f "$cache_dir/trim.txt" ]]; then
  cp -- "$cache_dir/trim.txt" "$trim_state"
else
  printf 'unchanged\n' > "$trim_state"
fi
if [[ -s "$temporary_dir/archive.list" ]]; then
  tar -cf "$archive" -C "$cache_parent" -T "$temporary_dir/archive.list"
else
  tar -cf "$archive" --no-recursion -C "$cache_parent" "$cache_name"
fi

file_count=$(wc -l < "$temporary_dir/archive-files.list")
touched_count=$(wc -l < "$temporary_dir/touched.tsv")
archive_size=$(stat -c '%s' "$archive")
printf 'Archived %s new or updated Go build cache files (%s bytes); recorded %s refreshed entries\n' \
  "$file_count" "$archive_size" "$touched_count"
