#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

SCRIPT_DIR=$(cd -P "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=deploy/teagram-demo/demo-common.sh
source "$SCRIPT_DIR/demo-common.sh"

demo_require_root
demo_require_env
EXPECTED_PREVIOUS_GENERATION=${1:-}
if [[ "$#" -gt 1 || ( -n "$EXPECTED_PREVIOUS_GENERATION" && ! "$EXPECTED_PREVIOUS_GENERATION" =~ ^[0-9a-f]{64}$ ) ]]; then
  demo_fail 'expected at most one previous wipe generation with 64 lowercase hexadecimal characters'
fi

if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
  [[ -z "$(demo_compose ps --status running -q edge)" ]] ||
    demo_fail 'Lima seed convergence test requires the public edge to be stopped'
elif [[ -n "$(demo_compose ps --status running -q edge haproxy)" ]]; then
  demo_fail 'seed convergence test requires edge and HAProxy to be stopped'
fi

ACTIVE_SERVER=$(demo_active_server)
ACTIVE_ENDPOINT="$ACTIVE_SERVER:2443"
mapfile -t SERVER_IDS < <(demo_seed_compose ps --status running -q "$ACTIVE_SERVER")
((${#SERVER_IDS[@]} == 1)) || demo_fail 'seed convergence test requires one running teagramd service'
if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
  docker inspect "${SERVER_IDS[0]}" | jq -e '
  .[0].Config.Env as $env
  | ($env | any(. == "TG_CLIENT_ADDR_TRUST=cf-connecting-ip"))
    and ($env | any(. == "TG_CLIENT_ADDR_CF_PROXY_CIDRS=198.18.130.2/32"))
    and ($env | any(. == "TG_UPLOADS_DISABLED=false"))
    and ($env | any(. == "TG_TURNSTILE_SITE_KEY="))
    and ($env | any(. == "TG_TURNSTILE_SECRET_KEY_FILE="))
    and ($env | any(. == "TG_WELCOME_CHANNEL=teagramdemowelcome"))
    and ($env | any(. == "TG_DEMO_GENERAL_CHAT_ENABLED=true"))
' >/dev/null || demo_fail 'Lima seed convergence test requires the private seed-only server and Cloudflare trust configuration'
else
  docker inspect "${SERVER_IDS[0]}" | jq -e '
  .[0].Config.Env as $env
  | ($env | any(. == "TG_CLIENT_ADDR_TRUST=socket"))
    and ($env | any(. == "TG_UPLOADS_DISABLED=false"))
    and ($env | any(. == "TG_TURNSTILE_SITE_KEY="))
    and ($env | any(. == "TG_TURNSTILE_SECRET_KEY_FILE="))
    and ($env | any(. == "TG_WELCOME_CHANNEL=teagramdemowelcome"))
    and ($env | any(. == "TG_DEMO_GENERAL_CHAT_ENABLED=true"))
' >/dev/null || demo_fail 'seed convergence test requires the private seed-only server configuration'
fi

SEED_SCRIPT="$SCRIPT_DIR/seed-demo.sh"
OWNER_USERNAME="$DEMO_SEED_OWNER_USERNAME"
OWNER_PASSWORD_FILE="$DEMO_SEED_PASSWORD_FILE"
EXPECTED_REPORT='demo seed verified accounts=10 welcome_posts=1 broadcast_channels=3 posts_per_channel=32 public_groups=3 posts_per_group=12 general_chat=1 searchable_spaces=7 markers=133 search_account=demo_searcher reaction_examples=1'

capture_seed_report() {
  local output report line
  output=$("$SEED_SCRIPT" --verify-seed --endpoint "$ACTIVE_ENDPOINT" \
    --owner-username "$OWNER_USERNAME" --owner-password-file "$OWNER_PASSWORD_FILE")
  report=
  while IFS= read -r line; do
    if [[ "$line" == "demo seed verified "* ]]; then
      report="$line"
    fi
  done <<< "$output"
  [[ -n "$report" ]] || demo_fail 'API verification did not report seeded content counts'
  printf '%s\n' "$report"
}

capture_wipe_generation() {
  local output
  output=$(demo_server_client_config "$ACTIVE_SERVER" seed)
  jq -er '.demo.wipe_generation | select(type == "string" and test("^[0-9a-f]{64}$"))' <<< "$output"
}

assert_general_chat_owner() {
  local expected_groups="$1" expected_owner_groups="$2" actual
  actual=$(demo_compose exec -T postgres psql -Atq -v ON_ERROR_STOP=1 -U postgres -d teagram \
    -c "SELECT count(*)::text || '|' || count(*) FILTER (WHERE c.deleted_at IS NULL AND creator.username = 'demo_seed_owner')::text FROM channels c JOIN users creator ON creator.id = c.creator_id WHERE c.title = 'General' AND c.about = 'An open chat for demo guests to meet and talk.' AND c.megagroup AND c.deleted_at IS NULL AND creator.username = 'demo_seed_owner'")
  [[ "$actual" == "$expected_groups|$expected_owner_groups" ]] ||
    demo_fail "expected $expected_groups persisted General megagroups, all owned by demo_seed_owner; got $actual"
}

before_generation=$(capture_wipe_generation)
if [[ -n "$EXPECTED_PREVIOUS_GENERATION" && "$before_generation" == "$EXPECTED_PREVIOUS_GENERATION" ]]; then
  demo_fail 'fresh database reused the previous wipe generation'
fi
before=$(capture_seed_report)
[[ "$before" == "$EXPECTED_REPORT" ]] || demo_fail 'first API verification did not match the expected content counts and search account'
assert_general_chat_owner 1 1

"$SEED_SCRIPT" --seed --endpoint "$ACTIVE_ENDPOINT" \
  --owner-username "$OWNER_USERNAME" --owner-password-file "$OWNER_PASSWORD_FILE"

after=$(capture_seed_report)
[[ "$after" == "$EXPECTED_REPORT" ]] || demo_fail 'second API verification did not match the expected content counts and search account'
[[ "$before" == "$after" ]] || demo_fail 're-seeding changed the verified content counts or search result'
assert_general_chat_owner 1 1
after_generation=$(capture_wipe_generation)
[[ "$after_generation" == "$before_generation" ]] || demo_fail 're-seeding changed the stored wipe generation'

demo_seed_compose up -d --force-recreate --wait --wait-timeout 120 "$ACTIVE_SERVER"
mapfile -t RECREATED_SERVER_IDS < <(demo_seed_compose ps --status running -q "$ACTIVE_SERVER")
((${#RECREATED_SERVER_IDS[@]} == 1)) || demo_fail 'seed convergence restart requires one running teagramd service'
if [[ "$DEMO_DEPLOY_TARGET" == lima ]]; then
  docker inspect "${RECREATED_SERVER_IDS[0]}" | jq -e '
  .[0].Config.Env as $env
  | ($env | any(. == "TG_CLIENT_ADDR_TRUST=cf-connecting-ip"))
    and ($env | any(. == "TG_CLIENT_ADDR_CF_PROXY_CIDRS=198.18.130.2/32"))
    and ($env | any(. == "TG_WELCOME_CHANNEL=teagramdemowelcome"))
' >/dev/null || demo_fail 'seed restart lost the Lima Cloudflare client trust configuration'
else
  docker inspect "${RECREATED_SERVER_IDS[0]}" | jq -e '
  .[0].Config.Env | any(. == "TG_WELCOME_CHANNEL=teagramdemowelcome")
' >/dev/null || demo_fail 'server restart lost the seeded Welcome channel configuration'
fi
after_restart_generation=$(capture_wipe_generation)
[[ "$after_restart_generation" == "$before_generation" ]] || demo_fail 'server restart changed the stored wipe generation'
after_restart=$(capture_seed_report)
[[ "$after_restart" == "$EXPECTED_REPORT" ]] || demo_fail 'server restart changed the verified content counts or search account'
assert_general_chat_owner 1 1

printf 'seed Compose API convergence=verified %s wipe_generation=%s\n' "$after" "$after_restart_generation"
