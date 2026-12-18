#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp_root="$(mktemp -d)"
trap 'rm -rf -- "$tmp_root"' EXIT
fixture="$tmp_root/repo"
mkdir -p "$fixture/tools" "$fixture/internal/pgtest"
cp "$repo_root/tools/check-sqlite-opt-outs.sh" "$fixture/tools/check-sqlite-opt-outs.sh"
git -C "$fixture" init -q

printf 'fixture\n' > "$fixture/README.md"
git -C "$fixture" add README.md
git -C "$fixture" -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm 'base without manifest'
base_without_manifest="$(git -C "$fixture" rev-parse HEAD)"

printf 'TestOne\treason one\n' > "$fixture/internal/pgtest/sqlite-opt-outs.tsv"
git -C "$fixture" add internal/pgtest/sqlite-opt-outs.tsv
git -C "$fixture" -c user.name=Fixture -c user.email=fixture@example.invalid commit -qm 'add manifest'
base_with_manifest="$(git -C "$fixture" rev-parse HEAD)"

if (cd "$fixture" && ./tools/check-sqlite-opt-outs.sh missing-base-ref) >/dev/null 2>&1; then
	echo 'invalid SQLite opt-out base ref unexpectedly passed' >&2
	exit 1
fi
(
	cd "$fixture"
	./tools/check-sqlite-opt-outs.sh "$base_without_manifest"
	./tools/check-sqlite-opt-outs.sh "$base_with_manifest"
)

printf 'TestOne\tcorrected reason\n' > "$fixture/internal/pgtest/sqlite-opt-outs.tsv"
(cd "$fixture" && ./tools/check-sqlite-opt-outs.sh "$base_with_manifest")

printf 'TestOne/subtest\tstill pending\n' > "$fixture/internal/pgtest/sqlite-opt-outs.tsv"
(cd "$fixture" && ./tools/check-sqlite-opt-outs.sh "$base_with_manifest")

printf 'TestTwo/subtest\treason two\n' >> "$fixture/internal/pgtest/sqlite-opt-outs.tsv"
if (cd "$fixture" && ./tools/check-sqlite-opt-outs.sh "$base_with_manifest") >/dev/null 2>&1; then
	echo 'added SQLite test opt-out unexpectedly passed' >&2
	exit 1
fi
