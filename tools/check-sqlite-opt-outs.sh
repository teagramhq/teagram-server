#!/usr/bin/env bash
set -euo pipefail

base_ref=${1:-origin/main}
manifest=internal/pgtest/sqlite-opt-outs.tsv
current=$(mktemp)
base=$(mktemp)
added=$(mktemp)
trap 'rm -f "$current" "$base" "$added"' EXIT

awk 'NF && $0 !~ /^#/' "$manifest" | sort -u > "$current"
if ! git cat-file -e "$base_ref:$manifest" 2>/dev/null; then
	echo "SQLite opt-out manifest is new on $base_ref; no prior entries can grow."
	exit 0
fi
git show "$base_ref:$manifest" | awk 'NF && $0 !~ /^#/' | sort -u > "$base"
comm -13 "$base" "$current" > "$added"
if [ -s "$added" ]; then
	echo "SQLite test opt-outs may only shrink; added entries:" >&2
	cat "$added" >&2
	exit 1
fi

echo "SQLite test opt-outs are unchanged or smaller than $base_ref."
