#!/usr/bin/env bash
set -Eeuo pipefail

if [[ "$#" -lt 4 ]]; then
  printf 'usage: %s <registry-source-file> <fallback-compose-file> <compose options...> -- <service...>\n' "$0" >&2
  exit 64
fi

registry_source_file=$1
fallback_compose_file=$2
shift 2
compose_args=()
while [[ "$#" -gt 0 ]]; do
  [[ "$1" == -- ]] && break
  compose_args+=("$1")
  shift
done
if [[ "$#" -eq 0 ]]; then
  printf 'missing -- before Compose service names\n' >&2
  exit 64
fi
shift
services=("$@")
if [[ "${#services[@]}" -eq 0 || ! -f "$fallback_compose_file" ]]; then
  printf 'Compose services and a fallback file are required\n' >&2
  exit 64
fi

if docker compose "${compose_args[@]}" pull "${services[@]}"; then
  printf 'mirror\n' > "$registry_source_file"
  exit 0
fi

printf '::warning::QA support image mirror pull failed; trying the same pinned images from Docker Hub\n' >&2
if docker compose "${compose_args[@]}" --file "$fallback_compose_file" pull "${services[@]}"; then
  printf 'docker-hub\n' > "$registry_source_file"
  exit 0
fi

printf '::error::QA support images could not be pulled from the mirror or Docker Hub\n' >&2
exit 1
