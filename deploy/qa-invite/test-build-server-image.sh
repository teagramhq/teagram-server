#!/usr/bin/env bash
set -Eeuo pipefail

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
BUILDER=$SCRIPT_DIR/build-server-image.sh
TEST_ROOT=$(mktemp -d)
trap 'rm -rf -- "$TEST_ROOT"' EXIT
mkdir -p "$TEST_ROOT/bin" "$TEST_ROOT/context"
DOCKERFILE=$TEST_ROOT/context/Dockerfile
FALLBACK_DOCKERFILE=$TEST_ROOT/Dockerfile.dockerhub
LOG_FILE=$TEST_ROOT/build.log
CALLS=$TEST_ROOT/docker-calls

cat > "$DOCKERFILE" <<'DOCKERFILE'
FROM mirror.gcr.io/library/golang:1.27.4 AS build
FROM mirror.gcr.io/library/node:22-bookworm-slim AS sticker-bundle-generator
FROM gcr.io/distroless/static-debian12:nonroot
DOCKERFILE

cat > "$TEST_ROOT/bin/docker" <<'DOCKER'
#!/usr/bin/env bash
set -euo pipefail
dockerfile=''
while [[ "$#" -gt 0 ]]; do
  if [[ "$1" == --file ]]; then
    dockerfile=$2
    break
  fi
  shift
done
printf '%s\n' "$dockerfile" >> "$FAKE_DOCKER_CALLS"
if [[ "$dockerfile" == "$FAKE_DOCKER_ORIGINAL" ]]; then
  if [[ "$FAKE_DOCKER_MODE" == rate-limit ]]; then
    printf 'unexpected status from https://mirror.gcr.io/v2/library/golang/manifests/1.27.4: 429 Too Many Requests\n' >&2
  else
    printf 'non-rate-limited build failure\n' >&2
  fi
  exit 1
fi
if [[ "$dockerfile" == "$FAKE_DOCKER_FALLBACK" ]]; then
  grep -Fq 'FROM docker.io/library/golang:1.27.4 AS build' "$dockerfile"
  grep -Fq 'FROM docker.io/library/node:22-bookworm-slim AS sticker-bundle-generator' "$dockerfile"
  grep -Fq 'FROM gcr.io/distroless/static-debian12:nonroot' "$dockerfile"
  ! grep -Fq 'FROM mirror.gcr.io/' "$dockerfile"
  exit 0
fi
exit 64
DOCKER
chmod +x "$TEST_ROOT/bin/docker"

export PATH="$TEST_ROOT/bin:$PATH"
export FAKE_DOCKER_CALLS=$CALLS
export FAKE_DOCKER_ORIGINAL=$DOCKERFILE
export FAKE_DOCKER_FALLBACK=$FALLBACK_DOCKERFILE

if ! FAKE_DOCKER_MODE=rate-limit bash "$BUILDER" "$DOCKERFILE" "$FALLBACK_DOCKERFILE" "$LOG_FILE" -- \
  --progress=plain --tag qa-server:test --load "$TEST_ROOT/context"; then
  printf 'QA server image build did not recover from a mirror.gcr.io rate limit\n' >&2
  exit 1
fi
[[ "$(wc -l < "$CALLS")" -eq 2 ]] || {
  printf 'QA server image build made an unexpected number of build attempts\n' >&2
  exit 1
}
grep -Fq "$FALLBACK_DOCKERFILE" "$CALLS" || {
  printf 'QA server image build did not use the Docker Hub Dockerfile fallback\n' >&2
  exit 1
}

: > "$CALLS"
if FAKE_DOCKER_MODE=other bash "$BUILDER" "$DOCKERFILE" "$TEST_ROOT/no-retry.Dockerfile" "$TEST_ROOT/no-retry.log" -- \
  --progress=plain --tag qa-server:test --load "$TEST_ROOT/context" > "$TEST_ROOT/no-retry-output" 2>&1; then
  printf 'QA server image build hid a non-rate-limit failure\n' >&2
  exit 1
fi
[[ "$(wc -l < "$CALLS")" -eq 1 && ! -e "$TEST_ROOT/no-retry.Dockerfile" ]] || {
  printf 'QA server image build retried a failure unrelated to the mirror rate limit\n' >&2
  exit 1
}
grep -Fq 'non-rate-limited build failure' "$TEST_ROOT/no-retry-output" || {
  cat "$TEST_ROOT/no-retry-output" >&2
  printf 'QA server image build hid the original failure diagnostic\n' >&2
  exit 1
}
