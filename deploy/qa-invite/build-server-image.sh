#!/usr/bin/env bash
set -Eeuo pipefail

if [[ "$#" -lt 5 ]]; then
  printf 'usage: %s <Dockerfile> <fallback-Dockerfile> <log-file> -- <buildx arguments...>\n' "$0" >&2
  exit 64
fi

dockerfile=$1
fallback_dockerfile=$2
log_file=$3
shift 3
if [[ "$1" != -- ]]; then
  printf 'missing -- before buildx arguments\n' >&2
  exit 64
fi
shift
build_args=("$@")
if [[ "${#build_args[@]}" -eq 0 || ! -f "$dockerfile" || -L "$dockerfile" ]]; then
  printf 'a Dockerfile and buildx arguments are required\n' >&2
  exit 64
fi

run_build() {
  local build_dockerfile=$1
  shift
  docker buildx build --file "$build_dockerfile" "$@" > "$log_file" 2>&1
}

if run_build "$dockerfile" "${build_args[@]}"; then
  exit 0
fi

if ! grep -Eq 'mirror\.gcr\.io.*429 Too Many Requests|429 Too Many Requests.*mirror\.gcr\.io' "$log_file"; then
  cat "$log_file" >&2
  exit 1
fi
if ! grep -Eq '^[[:space:]]*FROM[[:space:]]+mirror\.gcr\.io/' "$dockerfile"; then
  cat "$log_file" >&2
  printf '::error::BuildKit reported a mirror rate limit, but the Dockerfile has no mirror.gcr.io base image to fall back\n' >&2
  exit 1
fi

printf '::warning::mirror.gcr.io returned HTTP 429 during BuildKit base image resolution; retrying the same FROM images through Docker Hub\n' >&2
cp -- "$log_file" "$log_file.mirror"
sed -E 's#^([[:space:]]*FROM[[:space:]]+)mirror\.gcr\.io/#\1docker.io/#' \
  "$dockerfile" > "$fallback_dockerfile"
if ! grep -Eq '^[[:space:]]*FROM[[:space:]]+docker\.io/' "$fallback_dockerfile"; then
  cat "$log_file.mirror" >&2
  printf '::error::could not rewrite mirror.gcr.io base images to Docker Hub\n' >&2
  exit 1
fi

if run_build "$fallback_dockerfile" "${build_args[@]}"; then
  exit 0
fi

printf '::error::Docker Hub fallback build also failed; mirror and fallback logs follow\n' >&2
cat "$log_file.mirror" "$log_file" >&2
exit 1
