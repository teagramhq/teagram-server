#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
PULLER=$SCRIPT_DIR/pull-support-images.sh
FALLBACK=$SCRIPT_DIR/compose.hub-fallback.yml
TEST_ROOT=$(mktemp -d)
trap 'rm -rf -- "$TEST_ROOT"' EXIT
mkdir -p "$TEST_ROOT/bin"

cat > "$TEST_ROOT/bin/docker" <<'DOCKER'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$FAKE_DOCKER_CALLS"
[[ "$1" == compose ]] || exit 64
[[ "${TG_PUBLIC_LINK_PREFIX:-}" == "https://invalid.example/" ]] || {
  printf 'Compose pull did not receive the config-only public link prefix\n' >&2
  exit 64
}
if [[ " $* " == *" $FAKE_DOCKER_FALLBACK "* ]]; then
  exit "${FAKE_DOCKER_FALLBACK_STATUS:-0}"
fi
mirror_status=${FAKE_DOCKER_MIRROR_STATUS:-0}
if [[ "$mirror_status" -ne 0 ]]; then
  printf '429 Too Many Requests from mirror.gcr.io\n' >&2
fi
exit "$mirror_status"
DOCKER
chmod +x "$TEST_ROOT/bin/docker"

export PATH="$TEST_ROOT/bin:$PATH"
export FAKE_DOCKER_CALLS="$TEST_ROOT/docker-calls"
export FAKE_DOCKER_FALLBACK="$FALLBACK"

if ! TG_PUBLIC_LINK_PREFIX=https://invalid.example/ PATH="$PATH" \
  FAKE_DOCKER_MIRROR_STATUS=17 FAKE_DOCKER_FALLBACK_STATUS=0 \
  bash "$PULLER" "$TEST_ROOT/registry-source" "$FALLBACK" \
  --file "$SCRIPT_DIR/../../docker-compose.yml" --profile qa-invite -- \
  qa-invite-postgres qa-invite-migrate qa-invite-tls-edge qa-invite-haproxy \
  >"$TEST_ROOT/digest-429-retry.log" 2>&1; then
  printf 'QA support image pull did not recover through the pinned Docker Hub fallback\n' >&2
  exit 1
fi
grep -Fq '429 Too Many Requests from mirror.gcr.io' "$TEST_ROOT/digest-429-retry.log" || {
  printf 'QA image fallback fixture did not simulate a digest-pull 429\n' >&2
  exit 1
}
[[ "$(<"$TEST_ROOT/registry-source")" == docker-hub ]] || {
  printf 'QA support image pull did not select Docker Hub after a mirror failure\n' >&2
  exit 1
}
[[ "$(wc -l < "$FAKE_DOCKER_CALLS")" -eq 2 ]] || {
  printf 'QA support image pull made an unexpected number of registry attempts\n' >&2
  exit 1
}
sed -n '1p' "$FAKE_DOCKER_CALLS" | grep -Fq ' pull qa-invite-postgres' || {
  printf 'QA support image pull did not try the mirror first\n' >&2
  exit 1
}
sed -n '2p' "$FAKE_DOCKER_CALLS" | grep -Fq -- "--file $FALLBACK pull qa-invite-postgres" || {
  printf 'QA support image pull did not retry with the Docker Hub override\n' >&2
  exit 1
}

: > "$FAKE_DOCKER_CALLS"
if ! TG_PUBLIC_LINK_PREFIX=https://invalid.example/ PATH="$PATH" \
  FAKE_DOCKER_MIRROR_STATUS=0 FAKE_DOCKER_FALLBACK_STATUS=0 \
  bash "$PULLER" "$TEST_ROOT/registry-source" "$FALLBACK" \
  --file "$SCRIPT_DIR/../../docker-compose.yml" --profile qa-invite -- \
  qa-invite-postgres qa-invite-migrate qa-invite-tls-edge qa-invite-haproxy; then
  printf 'QA support image pull failed despite a successful mirror pull\n' >&2
  exit 1
fi
[[ "$(<"$TEST_ROOT/registry-source")" == mirror ]] || {
  printf 'QA support image pull did not retain the mirror when available\n' >&2
  exit 1
}
[[ "$(wc -l < "$FAKE_DOCKER_CALLS")" -eq 1 ]] || {
  printf 'QA support image pull used the fallback despite a successful mirror pull\n' >&2
  exit 1
}
