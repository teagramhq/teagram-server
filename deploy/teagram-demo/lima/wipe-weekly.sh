#!/usr/bin/env bash

demo_lima_wipe_render_config() {
  local destination="$1"
  TEAGRAM_DEMO_LIMA_ENV_FILE="$DEMO_ENV_FILE" \
    TEAGRAM_DEMO_SECRETS_DIR="$DEMO_SEED_SECRET_DIR" \
    "$DEMO_SCRIPT_DIR/lima/check.sh" >/dev/null || {
      demo_fail 'Lima weekly-wipe preflight rejected the current stack'
      return 1
    }
  demo_compose --profile tunnel config --format json > "$destination" || {
    demo_fail 'resolved Lima Compose configuration could not be rendered'
    return 1
  }
  chmod 0600 "$destination"
  jq -e '
    ([.services | keys[]] | sort) == ["cloudflared", "edge", "migrate", "postgres", "teagramd"]
    and (.services["teagramd-next"] == null)
    and (.services.haproxy == null)
    and (.services.edge.ports | any(.host_ip == "127.0.0.1" and (.target | tostring) == "8080"))
  ' "$destination" >/dev/null || demo_fail 'resolved Lima Compose configuration is not the single-server stack'
}

demo_lima_wipe_blob_source() {
  local rendered_json="$1" blob_path
  blob_path=$(jq -er '
    [ .services.teagramd.volumes[]?
      | select(.target == "/var/lib/teagramd-blobs") ] as $mounts
    | select(($mounts | length) == 1)
    | $mounts[0]
    | select(.type == "bind"
        and .source == "/srv/teagram-demo-blobs/data"
        and .bind.create_host_path == false
        and (.read_only // false) == false)
    | .source
  ' "$rendered_json") || {
    demo_fail 'resolved Lima Compose config must contain its single writable capped blob bind'
    return 1
  }
  printf '%s\n' "$blob_path"
}

demo_lima_compose_from_file() {
  local compose_file="$1"
  shift
  env -i PATH="$PATH" HOME=/root \
    TEAGRAM_DEMO_SECRETS_DIR="$DEMO_SEED_SECRET_DIR" \
    docker compose --env-file "$DEMO_ENV_FILE" --project-directory "$DEMO_REPO_ROOT" \
      --project-name teagram-demo --file "$compose_file" "$@" </dev/null
}

demo_lima_wipe_compose_with_override() {
  local override="$1"
  shift
  local image_ref
  image_ref=$(demo_compose_image_ref) || return 1
  env -i PATH="$PATH" HOME=/root \
    TEAGRAM_DEMO_SECRETS_DIR="$DEMO_SEED_SECRET_DIR" \
    TEAGRAM_DEMO_IMAGE_REF="$image_ref" \
    docker compose --env-file "$DEMO_ENV_FILE" --project-directory "$DEMO_REPO_ROOT" \
      --project-name teagram-demo --file "$DEMO_COMPOSE_FILE" \
      --file "$override" "$@" </dev/null
}

demo_lima_require_postgres_configuration_current() {
  local target_render="$1" target_hash="$2" live_hash="$3" fallback_sha="${4:-}"
  local baseline_sha previous_compose previous_render previous_hash previous_postgresql_config baseline_missing=0

  [[ "$target_hash" =~ ^[0-9a-f]{64}$ && "$live_hash" =~ ^[0-9a-f]{64}$ ]] || {
    demo_fail 'Lima PostgreSQL Compose hash is invalid'
    return 1
  }
  if [[ -e "$DEMO_POSTGRES_CONFIG_BASELINE_FILE" || -L "$DEMO_POSTGRES_CONFIG_BASELINE_FILE" ]]; then
    baseline_sha=$(demo_read_postgres_config_baseline) || return 1
  else
    baseline_sha="$fallback_sha"
    [[ "$baseline_sha" =~ ^[0-9a-f]{40}$ ]] || {
      demo_fail 'last applied Lima PostgreSQL configuration baseline is unavailable'
      return 1
    }
    baseline_missing=1
  fi

  previous_compose="$TMP_DIR/applied-lima-compose.yaml"
  previous_render="$TMP_DIR/applied-lima-compose.json"
  previous_postgresql_config="$TMP_DIR/applied-lima-postgresql.conf"
  git -C "$DEMO_REPO_ROOT" show \
    "$baseline_sha:deploy/teagram-demo/lima/compose.yaml" > "$previous_compose" || {
      demo_fail 'applied Lima Compose configuration is unavailable'
      return 1
    }
  git -C "$DEMO_REPO_ROOT" show \
    "$baseline_sha:deploy/teagram-demo/lima/postgresql.conf" > "$previous_postgresql_config" || {
      demo_fail 'applied Lima PostgreSQL configuration is unavailable'
      return 1
    }
  demo_lima_compose_from_file "$previous_compose" config --format json > "$previous_render" || {
    demo_fail 'applied Lima Compose configuration could not be rendered'
    return 1
  }
  previous_hash=$(demo_lima_compose_from_file "$previous_compose" config --hash postgres |
    awk '$1 == "postgres" {print $2}') || {
    demo_fail 'applied Lima PostgreSQL Compose hash could not be read'
    return 1
  }
  [[ "$previous_hash" =~ ^[0-9a-f]{64}$ && "$live_hash" == "$previous_hash" ]] || {
    demo_fail 'running Lima PostgreSQL settings differ from the last applied configuration'
    return 1
  }
  [[ "$target_hash" == "$previous_hash" ]] || {
    demo_fail 'Lima PostgreSQL configuration changed; handle database configuration changes separately'
    return 1
  }
  cmp -s "$previous_postgresql_config" "$DEMO_REPO_ROOT/deploy/teagram-demo/lima/postgresql.conf" || {
    demo_fail 'Lima PostgreSQL configuration file changed; handle database configuration changes separately'
    return 1
  }
  jq -e --slurpfile previous "$previous_render" '
    ((.volumes // {}).pgdata == ($previous[0].volumes // {}).pgdata)
    and ((.networks // {}).backend == ($previous[0].networks // {}).backend)
  ' "$target_render" >/dev/null || {
    demo_fail 'Lima PostgreSQL volume or backend network changed; handle database resource migrations separately'
    return 1
  }
  if (( baseline_missing == 1 )); then
    demo_write_postgres_config_baseline "$baseline_sha" || return 1
  fi
}

demo_lima_wipe_prepare_seed_override() {
  local override="$TMP_DIR/lima-seed-compose.yaml" image_ref
  [[ ! -e "$override" && ! -L "$override" ]] || {
    demo_fail 'Lima seed Compose override path already exists'
    return 1
  }
  image_ref=$(demo_compose_image_ref) || return 1
  cat > "$override" <<YAML
services:
  teagramd:
    environment:
      TG_UPLOADS_DISABLED: "false"
      TG_TURNSTILE_SITE_KEY: ""
      TG_TURNSTILE_SECRET_KEY_FILE: ""
      TG_TURNSTILE_QA_BYPASS_TOKEN_FILE: ""
      TG_TURNSTILE_SIGNIN_ENABLED: "false"
      TG_RATE_LIMIT_SIGN_UP_IP: "32"
      TG_RATE_LIMIT_SIGN_UP_IP_WINDOW: 1h
      TG_RATE_LIMIT_SEND_CODE_IP: "256"
      TG_RATE_LIMIT_SEND_CODE_IP_WINDOW: 1h
      TG_RATE_LIMIT_SEND_CODE_IP_PHONES: "32"
      TG_RATE_LIMIT_GET_PASSWORD_IP: "256"
      TG_RATE_LIMIT_KEY_EXCHANGE_IP: "256"
      TG_RATE_LIMIT_KEY_EXCHANGE_IP_TAILNET: "256"
      TG_RATE_LIMIT_KEY_EXCHANGE_IP_WINDOW: 1h
      TG_RATE_LIMIT_SEND: "0"
  demo-seed:
    image: $image_ref
    profiles: [seed]
    entrypoint: ["/usr/local/bin/demo-seed"]
    user: "0:0"
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    mem_limit: 256m
    memswap_limit: 256m
    cpus: "0.5"
    pids_limit: 128
    ulimits:
      nofile:
        soft: 1048576
        hard: 1048576
    environment:
      GOMAXPROCS: "1"
      GOMEMLIMIT: 192MiB
      TG_DEMO_GENERAL_CHAT_ENABLED: "true"
      TEAGRAM_DEMO_ALLOW_DIRECT_MODERATION: "true"
    volumes:
      - type: bind
        source: $DEMO_CLIENT_CONFIG
        target: /run/teagram-demo/client.json
        read_only: true
      - type: bind
        source: $DEMO_SEED_PASSWORD_FILE
        target: /run/secrets/seed-owner-password
        read_only: true
      - type: bind
        source: $DEMO_SEED_OWNER_SESSION_FILE
        target: /run/secrets/seed-owner.session
      - type: bind
        source: $DEMO_SEED_ACCOUNT_DIR
        target: /run/secrets/demo-accounts
    networks: [backend]
    restart: "no"
YAML
  chmod 0600 "$override"
  DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE="$override"
  export DEMO_LIMA_WIPE_SEED_OVERRIDE_FILE
  demo_lima_wipe_compose_with_override "$override" config --quiet || {
    demo_fail 'Lima weekly-wipe seed Compose override is invalid'
    return 1
  }
}

demo_lima_wipe_restore_server() {
  demo_compose up -d --no-deps --wait --wait-timeout 120 teagramd || {
    demo_fail 'Lima production server could not be restored after weekly seeding'
    return 1
  }
}

demo_lima_wipe_wait_edge_health() {
  local probe_timeout=$1 deadline remaining
  (( probe_timeout > 0 )) || return 1
  deadline=$((SECONDS + probe_timeout))
  while (( (remaining = deadline - SECONDS) > 0 )); do
    if timeout "$remaining" wget -q -O /dev/null -T "$remaining" \
      --header='CF-Connecting-IP: 127.0.0.1' http://127.0.0.1:8080/healthz; then
      return 0
    fi
    remaining=$((deadline - SECONDS))
    if (( remaining > 0 )); then
      sleep 1
    fi
  done
  return 1
}
