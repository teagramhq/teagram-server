#!/usr/bin/env bash
set -euo pipefail

base_ref=${1:-origin/main}
manifest=internal/pgtest/sqlite-opt-outs.tsv
current=$(mktemp)
base=$(mktemp)
added=$(mktemp)
trap 'rm -f "$current" "$base" "$added"' EXIT

if ! base_commit=$(git rev-parse --verify --quiet "${base_ref}^{commit}"); then
	echo "Cannot resolve SQLite opt-out base ref $base_ref to a commit." >&2
	exit 1
fi

# Compare full names. A descendant is allowed only when it replaces a parent
# opt-out that was removed from the current manifest.
awk -F '\t' 'NF >= 2 && $0 !~ /^#/ { print $1 }' "$manifest" | sort -u > "$current"

if ! base_manifest=$(git ls-tree -r --name-only "$base_commit" -- "$manifest"); then
	echo "Cannot inspect SQLite opt-out manifest at $base_ref ($base_commit)." >&2
	exit 1
fi
if [[ -z "$base_manifest" ]]; then
	echo "SQLite opt-out manifest is new at $base_commit; no prior entries can grow."
	exit 0
fi
git show "$base_commit:$manifest" | awk -F '\t' 'NF >= 2 && $0 !~ /^#/ { print $1 }' | sort -u > "$base"
awk -v base_file="$base" '
	FILENAME == base_file {
		base[$0] = 1
		next
	}
	{
		current[$0] = 1
	}
	END {
		for (name in current) {
			if (name in base) {
				continue
			}
			ancestor = name
			allowed = 0
			while (match(ancestor, /\/[^/]+$/)) {
				ancestor = substr(ancestor, 1, RSTART - 1)
				if ((ancestor in base) && !(ancestor in current)) {
					allowed = 1
					break
				}
			}
			if (!allowed) {
				print name
			}
		}
	}' "$base" "$current" | sort > "$added"
if [ -s "$added" ]; then
	echo "SQLite test opt-outs may only shrink from $base_commit; added test names:" >&2
	cat "$added" >&2
	exit 1
fi

echo "SQLite test opt-outs are unchanged or smaller than $base_ref."
