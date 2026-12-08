#!/usr/bin/env bash
# Guards the production deploy workflow: it may run only after CI passes on a
# push to main (or by manual dispatch), one at a time, in the k3s-prod
# environment. It deploys the commit whose CI run passed; the canonical host
# script runs the MTProto smoke from that deployed image after readiness.
# shellcheck disable=SC2016 # single-quoted strings are literal workflow text
set -euo pipefail

workflow="${DEPLOY_WORKFLOW:-.github/workflows/deploy.yml}"
demo_workflow="${DEMO_DEPLOY_WORKFLOW:-.github/workflows/deploy-demo-target.yml}"
demo_entrypoint_workflow="${DEMO_ENTRYPOINT_WORKFLOW:-.github/workflows/deploy-demo.yml}"
dev_workflow="${DEV_DEPLOY_WORKFLOW:-.github/workflows/deploy-dev-target.yml}"
qa_workflow="${QA_INVITE_DEPLOY_WORKFLOW:-.github/workflows/deploy-qa-invite.yml}"
ci_workflow="${CI_WORKFLOW:-.github/workflows/ci.yml}"
demo_forced_command="deploy/teagram-demo/forced-command.sh"
query_cache_dir=$(mktemp -d)
trap 'rm -rf -- "$query_cache_dir"' EXIT
expected_if="\${{ vars.K3S_TAILNET_API_READY == 'true' && (github.event_name == 'workflow_dispatch' || (github.event.workflow_run.conclusion == 'success' && github.event.workflow_run.event == 'push')) }}"
expected_disabled_if="\${{ vars.K3S_TAILNET_API_READY != 'true' && (github.event_name == 'workflow_dispatch' || (github.event.workflow_run.conclusion == 'success' && github.event.workflow_run.event == 'push')) }}"
expected_demo_resolver_ref='${{ github.workflow_sha }}'
expected_demo_build_if="\${{ needs.check-demo-deploy-target.result == 'success' }}"
expected_demo_if="!cancelled() && needs.check-server-deploy-result.result == 'success' && needs.check-demo-deploy-target.result == 'success' && ((github.event_name == 'workflow_run' && github.event.workflow_run.conclusion == 'success' && needs.check-server-deploy-result.outputs.succeeded == 'true') || (github.event_name == 'workflow_dispatch' && needs.check-server-deploy-result.outputs.succeeded == 'true'))"
expected_dev_if="!cancelled() && needs.check-server-deploy-result.result == 'success' && needs.check-demo-deploy-target.result == 'success' && needs.check-dev-deploy-target.result == 'success' && needs.check-dev-deploy-target.outputs.configured == 'true' && ((github.event_name == 'workflow_run' && github.event.workflow_run.conclusion == 'success' && needs.check-server-deploy-result.outputs.succeeded == 'true') || (github.event_name == 'workflow_dispatch' && needs.check-server-deploy-result.outputs.succeeded == 'true'))"
expected_dev_target_if="needs.check-server-deploy-result.outputs.succeeded == 'true' && needs.check-dev-deploy-target.outputs.configured == 'true'"
expected_demo_caller_if="github.event_name == 'workflow_dispatch' || github.event.workflow_run.conclusion == 'success'"
expected_demo_step_if="\${{ steps.demo-gate.outputs.enabled == 'true' }}"
expected_demo_cleanup_if="\${{ always() && steps.demo-gate.outputs.enabled == 'true' }}"
expected_demo_web_step_if="\${{ steps.web-gate.outputs.enabled == 'true' }}"
expected_demo_web_failure_if="\${{ steps.demo-gate.outputs.enabled == 'true' && steps.web-gate.outputs.enabled != 'true' }}"
expected_ci_group="\${{ github.workflow }}-\${{ github.event_name == 'pull_request' && format('pr-{0}', github.event.pull_request.number) || (github.event_name == 'push' && github.ref == 'refs/heads/main' && 'main') || format('run-{0}-{1}', github.run_id, github.run_attempt) }}"
expected_ci_cancel="\${{ github.event_name == 'pull_request' }}"
expected_run_name="\${{ inputs.issue && format('{0} [{1}]', github.workflow, inputs.issue) || '' }}"
expected_demo_run_name="\${{ inputs.issue && format('{0} [{1}]{2}', github.workflow, inputs.issue, inputs.web_rollback_run_id && format(' [web-rollback={0}]', inputs.web_rollback_run_id) || '') || '' }}"
expected_issue_description='Issue key to report this run to (e.g. MAIN-123). Leave empty for no report.'

cached_query() {
  local source=$1 expression=$2 cache_file
  cache_file="$query_cache_dir/$(basename "$source").json"
  if [[ ! -f "$cache_file" ]]; then
    yq -o=json '.' "$source" > "$cache_file"
  fi
  expression=$(sed -E \
    -e 's/\.([A-Za-z_][A-Za-z0-9_]*-[A-Za-z0-9_-]*)/."\1"/g' \
    -e 's/to_json/tojson/g' <<< "$expression")
  jq -r "$expression" "$cache_file"
}

fail() {
  printf '%s: %s\n' "$workflow" "$1" >&2
  exit 1
}

query() {
  local source="$workflow"
  if [[ "$1" == *'.jobs.deploy-demo'* ]]; then
    source="$demo_workflow"
  fi
  cached_query "$source" "$1"
}

demo_query() {
  if [[ "$1" == *'deploy-dev'* || "$1" == *'check-dev-deploy-target'* ]]; then
    cached_query "$dev_workflow" "$1"
    return
  fi
  cached_query "$demo_workflow" "$1"
}

dev_query() {
  cached_query "$dev_workflow" "$1"
}

demo_entry_query() {
  cached_query "$demo_entrypoint_workflow" "$1"
}

qa_query() {
  cached_query "$qa_workflow" "$1"
}

ci_fail() {
  printf '%s: %s\n' "$ci_workflow" "$1" >&2
  exit 1
}

ci_query() {
  cached_query "$ci_workflow" "$1"
}

check_alpha_bootstrap_mount_failure() (
  local tmp
  tmp="$(mktemp -d)"
  trap 'rm -rf -- "$tmp"' EXIT

  mkdir -p "$tmp/bin"
  ci_query '.jobs."test-alpha-bootstrap".steps[] | select(.name == "Run alpha bootstrap apply fixture in a private root namespace") | .run' |
    sed "s#deploy/k8s/test-bootstrap-alpha.sh#$tmp/bootstrap-fixture#" > "$tmp/workflow-run.sh"
  [[ -s "$tmp/workflow-run.sh" ]] || ci_fail 'the alpha bootstrap workflow command must be available for mount-failure testing'

  cat > "$tmp/bin/sudo" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "${1:-}" == '-n' ]] || exit 2
shift
exec "$@"
SH
  cat > "$tmp/bin/unshare" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "${1:-}" == '--mount' && "${2:-}" == '--propagation' && "${3:-}" == 'private' ]] || exit 2
shift 3
exec "$@"
SH
  cat > "$tmp/bin/mount" <<'SH'
#!/usr/bin/env bash
: > "$ALPHA_BOOTSTRAP_MOUNT_RAN"
exit 23
SH
  cat > "$tmp/bootstrap-fixture" <<'SH'
#!/usr/bin/env bash
: > "$ALPHA_BOOTSTRAP_FIXTURE_RAN"
SH
  chmod +x "$tmp/bin/sudo" "$tmp/bin/unshare" "$tmp/bin/mount" "$tmp/bootstrap-fixture"

  if PATH="$tmp/bin:$PATH" \
    ALPHA_BOOTSTRAP_MOUNT_RAN="$tmp/mount-ran" \
    ALPHA_BOOTSTRAP_FIXTURE_RAN="$tmp/fixture-ran" \
    bash -euo pipefail "$tmp/workflow-run.sh" > "$tmp/output" 2>&1; then
    ci_fail 'the alpha bootstrap workflow succeeded after its private root mount failed'
  fi
  [[ -e "$tmp/mount-ran" ]] || ci_fail 'the alpha bootstrap workflow did not attempt the private root mount'
  [[ ! -e "$tmp/fixture-ran" ]] || ci_fail 'the alpha bootstrap fixture ran after its private root mount failed'
)

check_ci_contract() {
  [[ "$(ci_query '.on | keys | sort | join(",")')" == 'merge_group,pull_request,push' ]] ||
    ci_fail 'triggers must be exactly merge_group, pull_request, and push'
  [[ "$(ci_query '.jobs."build-server-image".steps[] | select(.name == "Measure the built Lima image with concurrent photo uploads and WebSocket") | (.env | has("LIMA_MEMORY_CAPTURE_MAPS"))')" == 'false' ]] ||
    ci_fail 'mapping diagnostics must not be enabled as a build-server-image gate'
  [[ "$(ci_query '.jobs."build-server-image".steps[] | select(.name == "Measure the built Lima image with concurrent photo uploads and WebSocket") | .run | contains("Lima uncapped mapping diagnostic attempt")')" == 'false' ]] ||
    ci_fail 'build-server-image must not run optional mapping diagnostics'
  [[ "$(ci_query '.jobs."check-deploy-workflow".name')" == 'check: deploy-workflow' ]] ||
    ci_fail 'the deploy workflow check name must stay unchanged'
  [[ "$(ci_query '.jobs."check-deploy-workflow".steps[] | select(.uses == "actions/checkout@v7.0.1") | .with."fetch-depth"')" == '2' ]] ||
    ci_fail 'the deploy workflow checkout must include the merge commit parents used by its wrapper fixture'
  [[ "$(ci_query '.jobs."check-deploy-workflow".steps[] | select(.name == "Run independent deploy workflow checks in a fixed 5-worker pool") | .run')" == 'bash .github/scripts/run-deploy-workflow-checks.sh' ]] ||
    ci_fail 'the deploy workflow contracts must use the bounded check runner'
  grep -Fq 'readonly WORKER_COUNT=5' .github/scripts/run-deploy-workflow-checks.sh ||
    ci_fail 'the deploy workflow contract worker count must remain fixed at five'
  [[ "$(.github/scripts/run-deploy-workflow-checks.sh --check-groups)" == '5 workers cover all 38 deploy workflow checks exactly once' ]] ||
    ci_fail 'every deploy workflow check must be assigned to exactly one fixed worker'
  [[ "$(ci_query '.jobs.ci.needs | to_entries[] | select(.value == "check-deploy-workflow") | .key')" == '19' ]] ||
    ci_fail 'the deploy workflow check must remain in its existing position in ci.needs'
  [[ "$(ci_query '.jobs."test-alpha-bootstrap".name')" == 'test: alpha-bootstrap' ]] ||
    ci_fail 'the alpha bootstrap fixture must keep its dedicated test job name'
  [[ "$(ci_query '.jobs."test-alpha-bootstrap".steps[] | select(.name == "Run alpha bootstrap apply fixture in a private root namespace") | .run | contains("sudo -n unshare --mount --propagation private")')" == 'true' ]] ||
    ci_fail 'the alpha bootstrap fixture must keep its private root filesystem'
  check_alpha_bootstrap_mount_failure
  [[ "$(ci_query '.jobs.ci.needs | contains(["test-alpha-bootstrap"])')" == 'true' ]] ||
    ci_fail 'the required CI gate must include the alpha bootstrap fixture'
  [[ "$(ci_query '.jobs."publish-k8s-images".needs | contains(["test-alpha-bootstrap"])')" == 'true' ]] ||
    ci_fail 'Kubernetes image publication must wait for the alpha bootstrap fixture'
  [[ "$(ci_query '.jobs.ci.steps[] | select(.name == "Require all CI lanes to pass") | .env.TEST_ALPHA_BOOTSTRAP_RESULT')" == '${{ needs.test-alpha-bootstrap.result }}' ]] ||
    ci_fail 'the required CI gate must receive the alpha bootstrap result'
  grep -Fq '"$TEST_ALPHA_BOOTSTRAP_RESULT" != "success"' .github/workflows/ci.yml ||
    ci_fail 'the required CI gate must fail when the alpha bootstrap fixture fails'
  grep -Fq "GOPROXY='https://proxy.golang.org|direct' .github/scripts/test-perf-workflow-contract.sh" .github/scripts/run-deploy-workflow-checks.sh ||
    ci_fail 'the RPC performance contract must fall back to direct downloads when the module proxy fails'
  if ! grep -Fq "'Check Lima demo egress isolation'" .github/scripts/run-deploy-workflow-checks.sh ||
    ! grep -Fq 'python3 -B deploy/teagram-demo/lima/test-egress-isolation-rules.py' .github/scripts/run-deploy-workflow-checks.sh; then
    ci_fail 'the Lima demo egress isolation contract must stay in the deploy workflow worker pool'
  fi
  if ! grep -Fq 'deploy/teagram-demo/test-tailnet-source-address.sh' .github/scripts/run-deploy-workflow-checks.sh ||
    ! grep -Fq 'deploy/teagram-demo/lima/install-egress-isolation.sh' .github/scripts/run-deploy-workflow-checks.sh ||
    ! grep -Fq '.github/scripts/lima-memory-process-snapshot.sh' .github/scripts/run-deploy-workflow-checks.sh ||
    ! grep -Fq '.github/scripts/test-lima-memory-process-snapshot.sh' .github/scripts/run-deploy-workflow-checks.sh; then
    ci_fail 'the deploy workflow validation must retain the Lima process snapshot fixture'
  fi
  snapshot_fixture_line=$(grep -nF 'if bash .github/scripts/test-lima-memory-process-snapshot.sh; then' \
    .github/scripts/run-deploy-workflow-checks.sh | cut -d: -f1)
  pool_summary_line=$(grep -nF 'Deployment workflow checks used %d fixed workers; pool wall time %s.' \
    .github/scripts/run-deploy-workflow-checks.sh | cut -d: -f1)
  if [[ ! $snapshot_fixture_line =~ ^[0-9]+$ || ! $pool_summary_line =~ ^[0-9]+$ ]] ||
    (( snapshot_fixture_line <= pool_summary_line )); then
    ci_fail 'the 10 ms Lima process snapshot fixture must run alone after the deploy workflow worker pool'
  fi
  [[ "$(ci_query '.on.merge_group.types | join(",")')" == 'checks_requested' ]] ||
    ci_fail 'merge-group CI must run when checks are requested'
  [[ "$(ci_query '.on.push.branches | join(",")')" == 'main' ]] ||
    ci_fail 'push CI must be limited to main'
  [[ "$(ci_query '.concurrency.group')" == "$expected_ci_group" ]] ||
    ci_fail 'main pushes must share a group, PR updates must keep per-PR groups, and other runs must stay isolated'
  [[ "$(ci_query '.concurrency."cancel-in-progress"')" == "$expected_ci_cancel" ]] ||
    ci_fail 'only pull request updates may cancel in-progress CI runs'
  [[ "$(ci_query '.jobs."publish-demo-image".if')" == "\${{ always() && success() && needs.check-demo-web-pin.outputs.result == 'success' && github.event_name == 'push' && github.ref == 'refs/heads/main' }}" ]] ||
    ci_fail 'the demo image may publish only from main pushes'
  [[ "$(ci_query '.jobs."publish-demo-image".needs | sort | join(",")')" == 'build-browser-acceptance-image,build-server-image,check-demo-web-pin,check-deploy-workflow,check-sqlc-drift,check-sticker-license,ci,lint-css,lint-go,lint-sql,test-browser-acceptance,test-compose,test-e2e-admin,test-git-hooks,test-go,test-go-e2e,test-go-fleet-cap,test-go-sqlite,test-migrations,test-photo-worker,test-real-server-fixtures,test-smoke,test-websocket-d1,test-websocket-permanent-exchange' ]] ||
    ci_fail 'the demo image publish must wait for every CI lane'
  [[ "$(ci_query '.jobs."publish-demo-image".environment')" == 'demo' ]] ||
    ci_fail 'the demo image publisher must use the environment that scopes its Tailscale OAuth credentials'
  for removed_job in restore-readiness rustfs-transition-qualification mirror-rustfs-qualification-images; do
    [[ "$(ci_query ".jobs | has(\"$removed_job\")")" == 'false' ]] ||
      ci_fail "$removed_job must stay out of CI"
  done
  ci_needs="$(ci_query '.jobs.ci.needs | join(",")')"
  [[ "$ci_needs" != *'restore-readiness'* && "$ci_needs" != *'rustfs-transition-qualification'* && "$ci_needs" != *'mirror-rustfs-qualification-images'* ]] ||
    ci_fail 'removed rollout qualification jobs must stay out of the required gate'
  [[ "$(ci_query '.jobs.ci.needs | join(",")')" != *'check-demo-web-pin'* ]] ||
    ci_fail 'the required CI gate must not wait for the demo web publication build'
  [[ "$(ci_query '.jobs."check-demo-web-pin".continue-on-error')" == "\${{ github.event_name == 'push' }}" ]] ||
    ci_fail 'a demo web publication failure must not fail main push CI'
  [[ "$(ci_query '.jobs."check-demo-web-pin".outputs.result')" == '${{ steps.publication_result.outputs.result }}' ]] ||
    ci_fail 'the demo publication job must expose its raw status to the publisher'
  [[ "$(ci_query '.jobs."check-demo-web-pin".steps[] | select(.id == "publication_result").if')" == '${{ always() }}' ]] ||
    ci_fail 'the demo publication job must record its result after failures'
  [[ "$(ci_query '.jobs."check-demo-web-pin".steps[] | select(.id == "publication_result").env.PUBLICATION_JOB_STATUS')" == '${{ job.status }}' ]] ||
    ci_fail 'the publisher result must preserve the raw publication job status'
  grep -Fq '.github/workflows/deploy-demo-target.yml' .github/scripts/run-deploy-workflow-checks.sh ||
    ci_fail 'CI must actionlint the reusable demo target workflow'
  grep -Fq '.github/workflows/deploy-dev-target.yml' .github/scripts/run-deploy-workflow-checks.sh ||
    ci_fail 'CI must actionlint the reusable dev target workflow'
  grep -Fq '.github/workflows/deploy-demo.yml' .github/scripts/run-deploy-workflow-checks.sh ||
    ci_fail 'CI must actionlint the demo queue caller with the queue schema exception'
  grep -Fq "'Lint deployment, performance, and real-client workflows'" .github/scripts/run-deploy-workflow-checks.sh ||
    ci_fail 'the workflow lint step must remain in the fixed worker pool'
  [[ "$(ci_query '.jobs."check-deploy-workflow".steps | map(select(.name == "Lint deployment, performance, and real-client workflows")) | length')" == '0' ]] ||
    ci_fail 'the workflow lint must run only through the fixed worker pool'
  [[ "$(ci_query '.jobs.ci.needs | join(",")')" == *'test-migrations'* ]] ||
    ci_fail 'the required CI gate must include the migrations lane'
  [[ "$(ci_query '.jobs.ci.needs | join(",")')" == *'test-git-hooks'* ]] ||
    ci_fail 'the required CI gate must include the git-hooks lane'
  [[ "$(ci_query '.jobs."schema-gate-postgres" // ""')" == '' ]] ||
    ci_fail 'the obsolete PostgreSQL schema gate must be removed'
  [[ "$(ci_query '.jobs.ci.needs | join(",")')" != *'schema-gate-postgres'* ]] ||
    ci_fail 'the required CI gate must not include the obsolete PostgreSQL schema gate'
  local expected_postgres_image='mirror.gcr.io/library/postgres:18-alpine@sha256:10a5c69a83035ab5239f5620d708520e8b28f5aa1f2b20143e6024532edadfb5'
  local expected_production_postgres_image='mirror.gcr.io/library/postgres:18-alpine@sha256:d8703cd7fba306b9fec9268ecedfa8a966846c053036a60e3635791957eb2f66'
  [[ "$(ci_query '.jobs."test-migrations".env.POSTGRES_IMAGE')" == "$expected_postgres_image" ]] ||
    ci_fail 'the migrations lane must use the digest-pinned multi-arch PostgreSQL image'
  grep -Fq "POSTGRES_IMAGE=\"\${POSTGRES_IMAGE:-$expected_postgres_image}\"" .githooks/pre-push ||
    ci_fail 'the pre-push migration check must use the migrations lane PostgreSQL image pin'
  [[ "$(yq -r '.services.postgres.image' docker-compose.yml)" == "$expected_production_postgres_image" ]] ||
    ci_fail 'the production PostgreSQL image pin changed outside the migration-check fix'
  [[ "$(ci_query '.jobs.ci.steps[] | select(.name == "Require all CI lanes to pass") | .env.CHECK_DEMO_WEB_PIN_RESULT // ""')" == '' ]] ||
    ci_fail 'the required CI gate must not receive the demo web pin result'
  [[ "$(ci_query '.jobs.ci.steps[] | select(.name == "Require all CI lanes to pass") | .env.TEST_MIGRATIONS_RESULT')" == '${{ needs.test-migrations.result }}' ]] ||
    ci_fail 'the required CI gate must receive the migrations result'
  [[ "$(ci_query '.jobs.ci.steps[] | select(.name == "Require all CI lanes to pass") | .env.TEST_GIT_HOOKS_RESULT')" == '${{ needs.test-git-hooks.result }}' ]] ||
    ci_fail 'the required CI gate must receive the git-hooks result'
  if grep -Fq 'CHECK_DEMO_WEB_PIN_RESULT' <<< "$(ci_query '.jobs.ci.steps[] | select(.name == "Require all CI lanes to pass") | .run')"; then
    ci_fail 'the required CI gate must not inspect the demo web pin result'
  fi
  grep -Fq '"$TEST_MIGRATIONS_RESULT" != "success"' <<< "$(ci_query '.jobs.ci.steps[] | select(.name == "Require all CI lanes to pass") | .run')" ||
    ci_fail 'the required CI gate must reject a failed migrations lane'
  grep -Fq '"$TEST_GIT_HOOKS_RESULT" != "success"' <<< "$(ci_query '.jobs.ci.steps[] | select(.name == "Require all CI lanes to pass") | .run')" ||
    ci_fail 'the required CI gate must reject a failed git-hooks lane'
  [[ "$(ci_query '.jobs."test-git-hooks".name')" == 'test: git-hooks' ]] ||
    ci_fail 'the git-hooks lane must follow the CI job naming convention'
  [[ "$(ci_query '.jobs."test-git-hooks".steps[] | select(.name == "Test commit message validation and merge exemptions") | .run')" == 'bash test/githooks/commit-msg-merge.sh' ]] ||
    ci_fail 'the git-hooks lane must run the commit-message regression fixture'
  [[ "$(ci_query '.jobs."test-git-hooks".steps[] | select(.name == "Test selective pre-push checks") | .run')" == 'python3 -B .github/scripts/test_git_hooks.py' ]] ||
    ci_fail 'the git-hooks lane must run the pre-push regression fixture'
  if grep -q . <<< "$(ci_query '.jobs."check-deploy-workflow".steps[] | select((.run // "") | contains("pull-base-images.sh")) | .name')"; then
    ci_fail 'PostgreSQL images must be pulled by their worker fixtures, not as standalone job steps'
  fi
  local qa_password_task qa_password_pull_line qa_password_fixture_line
  local media_dump_task media_dump_pull_line media_dump_image_line media_dump_fixture_image_line media_dump_fixture_line
  qa_password_task="$(sed -n \
    "/^    'Check QA password timestamp operation')$/,/^      ;;$/p" \
    .github/scripts/run-deploy-workflow-checks.sh)"
  qa_password_pull_line="$(grep -n -E '^[[:space:]]+bash[[:space:]]+\.github/scripts/pull-base-images\.sh[[:space:]]+--image[[:space:]]+mirror\.gcr\.io/library/postgres:18-alpine$' \
    <<< "$qa_password_task" | cut -d: -f1 || true)"
  qa_password_fixture_line="$(grep -n -E '^[[:space:]]+deploy/teagram/test-qa-password-timestamps\.sh$' \
    <<< "$qa_password_task" | cut -d: -f1 || true)"
  [[ "$qa_password_pull_line" =~ ^[0-9]+$ &&
     "$qa_password_fixture_line" =~ ^[0-9]+$ &&
     "$qa_password_pull_line" -lt "$qa_password_fixture_line" ]] ||
    ci_fail 'the QA password timestamp worker task must pull PostgreSQL before running its fixture'
  media_dump_task="$(sed -n \
    "/^    'Check media dump validation against PostgreSQL 18')$/,/^      ;;$/p" \
    .github/scripts/run-deploy-workflow-checks.sh)"
  media_dump_pull_line="$(grep -n -E '^[[:space:]]+bash[[:space:]]+[.]github/scripts/pull-base-images[.]sh' \
    <<< "$media_dump_task" | cut -d: -f1 || true)"
  media_dump_image_line="$(grep -n -E '^[[:space:]]+--image[[:space:]]+mirror[.]gcr[.]io/library/postgres:18-alpine@sha256:10a5c69a83035ab5239f5620d708520e8b28f5aa1f2b20143e6024532edadfb5$' \
    <<< "$media_dump_task" | cut -d: -f1 || true)"
  media_dump_fixture_image_line="$(grep -n -E '^[[:space:]]+PG18_IMAGE=mirror[.]gcr[.]io/library/postgres:18-alpine@sha256:10a5c69a83035ab5239f5620d708520e8b28f5aa1f2b20143e6024532edadfb5' \
    <<< "$media_dump_task" | cut -d: -f1 || true)"
  media_dump_fixture_line="$(grep -n -E '^[[:space:]]+bash[[:space:]]+deploy/teagram/test-media-encryption-pg18[.]sh$' \
    <<< "$media_dump_task" | cut -d: -f1 || true)"
  [[ "$media_dump_pull_line" =~ ^[0-9]+$ &&
     "$media_dump_image_line" =~ ^[0-9]+$ &&
     "$media_dump_fixture_image_line" =~ ^[0-9]+$ &&
     "$media_dump_fixture_line" =~ ^[0-9]+$ &&
     "$media_dump_pull_line" -lt "$media_dump_image_line" &&
     "$media_dump_image_line" -lt "$media_dump_fixture_image_line" &&
     "$media_dump_fixture_image_line" -lt "$media_dump_fixture_line" ]] ||
    ci_fail 'the media dump worker task must pull its pinned PostgreSQL image before running its fixture'
  [[ "$(ci_query '.jobs."check-demo-web-pin".permissions.contents')" == 'read' ]] ||
    ci_fail 'the demo web artifact build must use read-only repository access'
  [[ "$(ci_query '.jobs."check-demo-web-pin".permissions | to_entries | map(.key + "=" + .value) | join(",")')" == 'contents=read' ]] ||
    ci_fail 'the demo web artifact build must not have action or package write access'
  [[ "$(ci_query '.jobs."check-demo-web-pin".environment // ""')" == '' ]] ||
    ci_fail 'the demo web artifact build must not use an environment with secrets'
  if grep -Fq 'secrets.' <<< "$(ci_query '.jobs."check-demo-web-pin" | to_json')"; then
    ci_fail 'the demo web artifact build must not reference secrets'
  fi
  [[ "$(ci_query '.jobs."check-demo-web-pin".steps[] | select(.name == "Rebuild and verify the current live web artifact") | .env.WEB_SOURCE_SHA')" == '${{ steps.publication.outputs.source_commit }}' ]] ||
    ci_fail 'the demo web build must use the commit resolved from the live manifest'
  [[ "$(ci_query '.jobs."check-demo-web-pin".steps[] | select(.id == "publication").run')" == *'resolve_web_artifact_pin.py'* ]] ||
    ci_fail 'the secret-free CI job must resolve its source from the live publication'
  [[ "$(ci_query '.jobs."check-demo-web-pin".steps[] | select(.id == "publication").env.GITHUB_TOKEN')" == '${{ github.token }}' ]] ||
    ci_fail 'the demo web publication lookup must use the read-only workflow token'
  if [[ -e deploy/teagram-demo/web-artifact-pin.json ]]; then
    ci_fail 'the live publication flow must not depend on a checked-in web pin'
  fi
  grep -Fq 'tar -czf "$archive" -C teagram-web/dist-private .' <<< "$(ci_query '.jobs."check-demo-web-pin".steps[] | select(.name == "Package the verified demo web artifact") | .run')" ||
    ci_fail 'the secret-free CI job must package the verified web build'
  grep -Fq 'archive.sha256' <<< "$(ci_query '.jobs."check-demo-web-pin".steps[] | select(.name == "Package the verified demo web artifact") | .run')" ||
    ci_fail 'the secret-free CI job must package the archive checksum with the web artifact'
  [[ "$(ci_query '.jobs."check-demo-web-pin".steps[] | select(.name == "Upload the verified demo web artifact") | .uses')" == 'actions/upload-artifact@ea165f8d65b6e75b540449e92b4886f43607fa02' ]] ||
    ci_fail 'the verified web artifact must use the pinned upload action'
  [[ "$(ci_query '.jobs."check-demo-web-pin".steps[] | select(.name == "Upload the verified demo web artifact") | .with.name')" == 'demo-web-release-${{ steps.publication.outputs.source_commit }}' ]] ||
    ci_fail 'the verified web artifact name must include its live source commit'
  [[ "$(ci_query '.jobs."publish-demo-image".permissions | to_entries | sort_by(.key) | map(.key + "=" + .value) | join(",")')" == 'actions=write,contents=read' ]] ||
    ci_fail 'the demo image publisher must use only the required cache permissions'
  [[ "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Set up Buildx") | .id')" == 'buildx' &&
    "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Set up Buildx") | .with.cleanup')" == 'false' ]] ||
    ci_fail 'the demo BuildKit builder must be named and explicitly removed before tailnet access'
  [[ "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Set up Buildx") | .with["driver-opts"]')" == 'null' ]] ||
    ci_fail 'the demo BuildKit builder must not share the runner host network'
  local demo_build_index demo_remove_builder_index demo_tailnet_index demo_push_index
  demo_build_index=$(ci_query '.jobs."publish-demo-image".steps | map(.name) | index("Build the tested demo image before joining the tailnet")')
  demo_remove_builder_index=$(ci_query '.jobs."publish-demo-image".steps | map(.name) | index("Remove BuildKit before joining the tailnet")')
  demo_tailnet_index=$(ci_query '.jobs."publish-demo-image".steps | map(.name) | index("Join the tailnet for image publishing")')
  demo_push_index=$(ci_query '.jobs."publish-demo-image".steps | map(.name) | index("Push the tested demo image")')
  if [[ ! "$demo_build_index" =~ ^[0-9]+$ || ! "$demo_remove_builder_index" =~ ^[0-9]+$ ||
    ! "$demo_tailnet_index" =~ ^[0-9]+$ || ! "$demo_push_index" =~ ^[0-9]+$ ]] ||
    (( demo_build_index >= demo_remove_builder_index || demo_remove_builder_index >= demo_tailnet_index ||
      demo_tailnet_index >= demo_push_index )); then
    ci_fail 'the image must build and BuildKit must be removed before the runner joins the tailnet'
  fi
  grep -Fxq 'tailscale/github-action@d1b6cd204f8dceda5b3eaad7f1f767be390056cd' <<< "$(ci_query '.jobs."publish-demo-image".steps[].uses')" ||
    ci_fail 'the demo image publisher must join the tailnet with the pinned Tailscale action'
  grep -Fxq 'tag:ci-deploy' <<< "$(ci_query '.jobs."publish-demo-image".steps[].with.tags')" ||
    ci_fail 'the demo image publisher must use the CI deploy tailnet identity'
  grep -Fxq 'registry.tailaa4918.ts.net' <<< "$(ci_query '.jobs."publish-demo-image".steps[].with.ping')" ||
    ci_fail 'the demo image publisher must verify the tailnet registry is reachable'
  if grep -Fxq 'Log in to GHCR' <<< "$(ci_query '.jobs."publish-demo-image".steps[].name')"; then
    ci_fail 'the demo image publisher must not authenticate to GHCR'
  fi
  [[ "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Build the tested demo image before joining the tailnet") | .with.push')" == 'false' &&
    "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Build the tested demo image before joining the tailnet") | .with.load')" == 'true' &&
    "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Build the tested demo image before joining the tailnet") | .with.network')" == 'default' &&
    "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Build the tested demo image before joining the tailnet") | .with.allow')" == 'null' ]] ||
    ci_fail 'the demo image build must load locally with the default RUN network before tailnet access'
  [[ "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Build the tested demo image before joining the tailnet") | .with.tags')" == 'registry.tailaa4918.ts.net/teagram-server/teagram-server-demo:sha-${{ github.sha }}' ]] ||
    ci_fail 'the demo image tag must contain the full tested SHA'
  [[ "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Build the tested demo image before joining the tailnet") | .with."build-args"')" == *'TEAGRAMD_SOURCE_REVISION=${{ github.sha }}'* ]] ||
    ci_fail 'the demo image revision label must identify the tested SHA'
  [[ "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Build the tested demo image before joining the tailnet") | .with.labels')" == *'org.opencontainers.image.source=https://github.com/teagramhq/teagram-server'* ]] ||
    ci_fail 'the published demo image must link to the public source repository'
  [[ "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Remove BuildKit before joining the tailnet") | .env.BUILDER_NAME')" == '${{ steps.buildx.outputs.name }}' &&
    "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Remove BuildKit before joining the tailnet") | .run')" == 'docker buildx rm "$BUILDER_NAME"' ]] ||
    ci_fail 'the BuildKit builder must be removed before the tailnet identity is enabled'
  [[ "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Push the tested demo image") | .id')" == 'publish_image' &&
    "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Push the tested demo image") | .run')" == *'docker push "$IMAGE_TAG"'* &&
    "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Push the tested demo image") | .run')" == *'digest=%s'* ]] ||
    ci_fail 'the digest must come from the host push that follows tailnet join'
  [[ "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Save tested demo image digest") | .env.IMAGE_DIGEST')" == '${{ steps.publish_image.outputs.digest }}' ]] ||
    ci_fail 'the digest artifact must come from the publisher output'
  [[ "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Upload tested demo image digest") | .uses')" == 'actions/upload-artifact@v7.0.1' ]] ||
    ci_fail 'the tested image digest must be attached to its CI run as an artifact'
  [[ "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Upload tested demo image digest") | .with.name')" == 'demo-image-digest-${{ github.sha }}' ]] ||
    ci_fail 'the tested image digest artifact must be named for its source SHA'
  [[ "$(ci_query '.jobs."publish-demo-image".steps[] | select(.name == "Upload tested demo image digest") | .with."if-no-files-found"')" == 'error' ]] ||
    ci_fail 'publishing must fail if the trusted image digest artifact is missing'

  local manifest_download manifest_start deploy_start
  manifest_download="$(ci_query '.jobs."check-k8s-manifests".steps[] | select(.name == "Install pinned kubectl and kubeconform") | .run')"
  [[ "$(grep --fixed-strings --count -- '--retry 5 --retry-delay 2 --retry-max-time 120 --connect-timeout 10 --max-time 60' <<< "$manifest_download")" == 2 ]] ||
    ci_fail 'pinned Kubernetes tool downloads must retry transient upstream gateway failures'
  [[ "$(ci_query '.jobs."check-k8s-manifests".steps[] | select(.name == "Test QA bot rollout guard with pinned kubectl") | .run')" == 'python3 -B deploy/k8s/test_qa_bot_rollout.py' ]] ||
    ci_fail 'the QA bot rollout guard must be tested with pinned kubectl'
  manifest_start="$(ci_query '.jobs."check-k8s-manifests".steps[] | select(.name == "Start pinned k3s API for client dry-run") | .run')"
  [[ "$manifest_start" == *"docker exec k8s-manifest-check kubectl get nodes"* &&
     "$manifest_start" == *"docker exec k8s-manifest-check kubectl wait"* ]] ||
    ci_fail 'the manifest check must invoke kubectl directly in its k3s container'
  [[ "$manifest_start" == *"kubectl get nodes --no-headers 2>/dev/null | grep --quiet ."* ]] ||
    ci_fail 'the manifest check must wait for K3s to register a node before kubectl wait'
  [[ "$manifest_start" != *"k3s kubectl"* ]] ||
    ci_fail 'the manifest check must not invoke kubectl through the k3s CLI'
  deploy_start="$(ci_query '.jobs."test-k8s-deploy".steps[] | select(.name == "Start the pinned k3s server with production disable flags") | .run')"
  [[ "$deploy_start" == *"docker exec teagram-k3s kubectl get nodes"* &&
     "$deploy_start" == *"docker exec teagram-k3s kubectl wait"* ]] ||
    ci_fail 'the deployment check must invoke kubectl directly in its k3s container'
  [[ "$deploy_start" == *"kubectl get nodes --no-headers 2>/dev/null | grep --quiet ."* ]] ||
    ci_fail 'the deployment check must wait for K3s to register a node before kubectl wait'
  [[ "$deploy_start" == *'cp "$RUNNER_TEMP/k8s-images.tar" "$RUNNER_TEMP/k8s-agent-images/k8s-images.tar"'* &&
     "$deploy_start" == *'--volume "$RUNNER_TEMP/k8s-agent-images:/var/lib/rancher/k3s/agent/images:ro"'* &&
     "$deploy_start" == *'kubectl get nodes --output json'* &&
     "$deploy_start" == *'status.images[]?.names[]?'* ]] ||
    ci_fail 'the deployment check must preload workload images and verify them through the Kubernetes node API'
  [[ "$deploy_start" != *"teagram-k3s k3s ctr"* &&
     "$deploy_start" != *"teagram-k3s k3s crictl"* ]] ||
    ci_fail 'the deployment check must not invoke unavailable k3s image subcommands'
  [[ "$deploy_start" != *"teagram-k3s k3s kubectl"* ]] ||
    ci_fail 'the deployment check must not invoke kubectl through the k3s CLI'
}

# Run the actual target step against controlled forge responses.
check_target_selection() (
  set -euo pipefail
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  query '.jobs[].steps[] | select(.id == "target") | .run' > "$tmp/target.sh"
  cat > "$tmp/gh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  'api repos/test/server/actions/workflows/ci.yml/runs?branch=main&event=push&status=success&per_page=1 --jq .workflow_runs[0] | [.head_sha, (.id | tostring)] | @tsv')
    printf '%s\t%s\n' "$TEST_LATEST_SHA" "$TEST_LATEST_RUN_ID"
    ;;
  "api repos/test/server/compare/$RUN_HEAD_SHA...$TEST_LATEST_SHA --jq .status")
    [[ "$TEST_COMPARISON" != api-error ]] || exit 1
    printf '%s\n' "$TEST_COMPARISON"
    ;;
  *) echo "unexpected forge query: $*" >&2; exit 1 ;;
esac
SH
  chmod +x "$tmp/gh"
  # These overrides are consumed by the extracted workflow child process.
  # shellcheck disable=SC2030,SC2031
  export PATH="$tmp:$PATH" GITHUB_REPOSITORY=test/server
  export RUN_HEAD_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  export RUN_ID=111111111
  export TEST_LATEST_SHA=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
  export TEST_LATEST_RUN_ID=222222222
  # shellcheck disable=SC2030,SC2031
  export GITHUB_OUTPUT="$tmp/output" TEST_COMPARISON GITHUB_EVENT_NAME
  local runner_temp="$tmp/runner"
  mkdir -p "$runner_temp"
  # shellcheck disable=SC2030,SC2031
  export RUNNER_TEMP="$runner_temp"
  local expected status
  GITHUB_EVENT_NAME=workflow_run
  for status in ahead identical behind diverged; do
    TEST_COMPARISON="$status"
    TEST_LATEST_SHA=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
    if [[ "$status" == identical ]]; then
      TEST_LATEST_SHA="$RUN_HEAD_SHA"
    fi
    expected="$RUN_HEAD_SHA"
    if [[ "$status" == ahead || "$status" == identical ]]; then
      expected="$TEST_LATEST_SHA"
    fi
    : > "$GITHUB_OUTPUT"
    bash -euo pipefail "$tmp/target.sh" > /dev/null
    local expected_run_id="$RUN_ID"
    if [[ "$status" == ahead || "$status" == identical ]]; then
      expected_run_id="$TEST_LATEST_RUN_ID"
    fi
    [[ "$(cat "$GITHUB_OUTPUT")" == $'sha='"$expected"$'\nci_run_id='"$expected_run_id" ]] ||
      fail "workflow_run must select a successful descendant and otherwise retain head_sha ($status)"
    [[ "$(cat "$runner_temp/demo-deploy-target.json")" == '{"deploy_sha":"'"$expected"'","ci_run_id":"'"$expected_run_id"'"}' ]] ||
      fail "workflow_run must write the selected SHA and successful CI run to the demo handoff ($status)"
  done
  rm -f "$runner_temp/demo-deploy-target.json"
  TEST_COMPARISON=api-error
  if bash -euo pipefail "$tmp/target.sh" > /dev/null; then
    fail 'a failed forge comparison must fail the deploy'
  fi
  GITHUB_EVENT_NAME=workflow_dispatch
  RUN_HEAD_SHA=''
  : > "$GITHUB_OUTPUT"
  bash -euo pipefail "$tmp/target.sh" > /dev/null
  [[ "$(cat "$GITHUB_OUTPUT")" == $'sha='"$TEST_LATEST_SHA"$'\nci_run_id='"$TEST_LATEST_RUN_ID" ]] ||
    fail 'manual dispatch must select the latest successful CI push head'
  [[ "$(cat "$runner_temp/demo-deploy-target.json")" == '{"deploy_sha":"'"$TEST_LATEST_SHA"'","ci_run_id":"'"$TEST_LATEST_RUN_ID"'"}' ]] ||
    fail 'manual dispatch must write the selected SHA and successful CI run to the demo handoff'
  TEST_LATEST_SHA=null
  rm -f "$runner_temp/demo-deploy-target.json"
  if bash -euo pipefail "$tmp/target.sh" > /dev/null; then
    fail 'an invalid successful CI head must fail the deploy'
  fi
)

# Exercise the actual backup step with a stalled Job and a restricted API.
check_backup_diagnostics() (
  set -euo pipefail
  local tmp scenario output status
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  query '.jobs.deploy-server.steps[] | select(.name == "Take and verify a pre-deploy PostgreSQL backup") | .run' > "$tmp/backup.sh"
  cat > "$tmp/kubectl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$MOCK_CALLS"
case "$*" in
  'apply -k deploy/k8s/backup-bootstrap' | 'create job backup-fixture --from=cronjob/postgres-backup --namespace teagram') ;;
  'wait --for=jsonpath={.status.phase}=Bound pvc/postgres-backups --namespace teagram --timeout=300s')
    [[ "$TEST_SCENARIO" != pvc-timeout ]] || exit 1
    ;;
  'wait --for=condition=complete job/backup-fixture --namespace teagram --timeout=900s')
    [[ "$TEST_SCENARIO" == success ]] || exit 1
    ;;
  'logs job/backup-fixture --namespace teagram --all-containers=true')
    if [[ "$TEST_SCENARIO" != success ]]; then
      printf 'PodInitializing\n' >&2
      exit 1
    fi
    printf 'backup=verified path=/backups/teagram-test.dump bytes=1 sha256=%064d\n' 0
    ;;
  'describe pods --namespace teagram --selector=job-name=backup-fixture')
    if [[ "$TEST_SCENARIO" == describe-error ]]; then
      printf 'pod describe failed\n' >&2
      exit 1
    fi
    printf 'pod diagnostic\n'
    ;;
  'get events --namespace teagram --sort-by=.lastTimestamp') printf 'recent event diagnostic\n' ;;
  'describe pvc postgres-backups --namespace teagram')
    printf 'claim diagnostic\n'
    if [[ "$TEST_SCENARIO" == pvc-timeout ]]; then
      printf 'Status: Pending\nVolume: <none>\n'
    else
      printf 'Status: Bound\nVolume: pvc-fixture\n'
    fi
    ;;
  'get pvc postgres-backups --namespace teagram --output=jsonpath={.spec.volumeName}')
    printf 'pvc-fixture'
    ;;
  'get pv pvc-fixture --output wide')
    printf 'persistentvolumes is forbidden\n' >&2
    exit 1
    ;;
  *) printf 'unexpected kubectl call: %s\n' "$*" >&2; exit 1 ;;
esac
SH
  chmod +x "$tmp/kubectl"
  # These overrides are consumed by the extracted workflow child process.
  # shellcheck disable=SC2030,SC2031
  export PATH="$tmp:$PATH" BACKUP_JOB=backup-fixture RUNNER_TEMP="$tmp" MOCK_CALLS="$tmp/calls"
  for scenario in job-timeout pvc-timeout describe-error success; do
    : > "$MOCK_CALLS"
    status=0
    output="$(TEST_SCENARIO="$scenario" bash -euo pipefail "$tmp/backup.sh" 2>&1)" || status=$?
    if [[ "$scenario" == success ]]; then
      [[ "$status" == 0 && "$output" == *'backup=verified'* ]] ||
        fail 'a verified backup must still pass'
      [[ "$output" != *'diagnostic'* ]] || fail 'a successful backup must not emit failure diagnostics'
      continue
    fi
    [[ "$status" != 0 ]] || fail "a backup timeout must stop the deploy ($scenario)"
    [[ "$output" == *'recent event diagnostic'* && "$output" == *'claim diagnostic'* ]] ||
      fail "backup timeout must report events and claim status ($scenario)"
    if [[ "$scenario" != describe-error ]]; then
      [[ "$output" == *'pod diagnostic'* ]] || fail "backup timeout must describe the Job pod ($scenario)"
    fi
    if [[ "$scenario" == pvc-timeout ]]; then
      [[ "$output" == *'Status: Pending'* && "$output" == *'Volume: <none>'* ]] ||
        fail 'an unbound claim must be reported'
    else
      [[ "$output" == *'Status: Bound'* && "$output" == *'Volume: pvc-fixture'* ]] ||
        fail "backup timeout must report the claim status and bound volume ($scenario)"
    fi
    if grep -q '^get pv ' "$MOCK_CALLS"; then
      fail 'backup diagnostics must not query cluster-scoped PVs'
    fi
  done
)

check_demo_image_digest_download() (
  set -euo pipefail
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  demo_query '.jobs."check-demo-deploy-target".steps[] | select(.id == "image") | .run' > "$tmp/download.sh"
  cat > "$tmp/gh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == run && "$2" == download && "$3" == "$TEST_CI_RUN_ID" ]]
shift 3
repo=
name=
destination=
while (($#)); do
  case "$1" in
    --repo) repo="$2"; shift 2 ;;
    --name) name="$2"; shift 2 ;;
    --dir) destination="$2"; shift 2 ;;
    *) exit 1 ;;
  esac
done
[[ "$repo" == test/server ]]
[[ "$name" == "demo-image-digest-$TEST_DEPLOY_SHA" ]]
mkdir -p "$destination"
printf '%s\n' "$TEST_IMAGE_DIGEST" > "$destination/demo-image-digest.txt"
SH
  chmod +x "$tmp/gh"
  # These overrides are consumed by the extracted workflow child process.
  # shellcheck disable=SC2030,SC2031
  export PATH="$tmp:$PATH" GITHUB_REPOSITORY=test/server
  # shellcheck disable=SC2030,SC2031
  export RUNNER_TEMP="$tmp/runner" GITHUB_OUTPUT="$tmp/output"
  export CI_RUN_ID=222222222 DEPLOY_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  # shellcheck disable=SC2030,SC2031
  export TEST_CI_RUN_ID="$CI_RUN_ID" TEST_DEPLOY_SHA="$DEPLOY_SHA"
  export TEST_IMAGE_DIGEST=sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  GH_TOKEN=test-token bash -euo pipefail "$tmp/download.sh"
  [[ "$(cat "$GITHUB_OUTPUT")" == "digest=$TEST_IMAGE_DIGEST" ]] ||
    fail 'the demo deploy must pass through the digest from the selected CI run artifact'
  : > "$GITHUB_OUTPUT"
  TEST_IMAGE_DIGEST=untrusted-value
  export TEST_IMAGE_DIGEST
  if GH_TOKEN=test-token bash -euo pipefail "$tmp/download.sh"; then
    fail 'the demo deploy must reject an invalid digest from the CI artifact'
  fi
)

check_demo_deploy_target_download() (
  set -euo pipefail
  local tmp
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  demo_query '.jobs."check-demo-deploy-target".steps[] | select(.id == "target") | .run' > "$tmp/download.sh"
  cat > "$tmp/gh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$1" == api ]]; then
  case "$2" in
    repos/test/server/commits/main)
      printf '%s\n' "$TEST_API_MAIN_SHA"
      ;;
    'repos/test/server/actions/workflows/ci.yml/runs?branch=main&event=push&per_page=100')
      printf '{"workflow_runs":%s}\n' "$TEST_CI_RUNS"
      ;;
    *) exit 1 ;;
  esac
  exit 0
fi
[[ "$1" == run && "$2" == download && "$3" == "$TEST_DEPLOY_RUN_ID" ]]
shift 3
repo=
name=
destination=
while (($#)); do
  case "$1" in
    --repo) repo="$2"; shift 2 ;;
    --name) name="$2"; shift 2 ;;
    --dir) destination="$2"; shift 2 ;;
    *) exit 1 ;;
  esac
done
[[ "$repo" == test/server ]]
[[ "$name" == "demo-deploy-target-$TEST_DEPLOY_RUN_ID" ]]
[[ "$destination" == "$RUNNER_TEMP/demo-deploy-target" ]]
mkdir -p "$destination"
case "$TEST_TARGET_CASE" in
  valid)
    printf '{"deploy_sha":"%s","ci_run_id":"%s"}\n' "$TEST_DEPLOY_SHA" "$TEST_CI_RUN_ID" > "$destination/demo-deploy-target.json"
    ;;
  missing-file) ;;
  malformed-json)
    printf '{"deploy_sha":"%s","ci_run_id":' "$TEST_DEPLOY_SHA" > "$destination/demo-deploy-target.json"
    ;;
  missing-deploy-sha)
    printf '{"ci_run_id":"%s"}\n' "$TEST_CI_RUN_ID" > "$destination/demo-deploy-target.json"
    ;;
  missing-ci-run-id)
    printf '{"deploy_sha":"%s"}\n' "$TEST_DEPLOY_SHA" > "$destination/demo-deploy-target.json"
    ;;
  invalid-deploy-sha)
    printf '{"deploy_sha":"not-a-sha","ci_run_id":"%s"}\n' "$TEST_CI_RUN_ID" > "$destination/demo-deploy-target.json"
    ;;
  invalid-ci-run-id)
    printf '{"deploy_sha":"%s","ci_run_id":"not-a-run-id"}\n' "$TEST_DEPLOY_SHA" > "$destination/demo-deploy-target.json"
    ;;
  *) exit 1 ;;
esac
SH
  chmod +x "$tmp/gh"
  # These overrides are consumed by the extracted workflow child process.
  # shellcheck disable=SC2030,SC2031
  export PATH="$tmp:$PATH" GITHUB_REPOSITORY=test/server
  # shellcheck disable=SC2030,SC2031
  export RUNNER_TEMP="$tmp/runner" GITHUB_OUTPUT="$tmp/output"
  # shellcheck disable=SC2030,SC2031
  export EVENT_NAME=workflow_run DEPLOY_RUN_ID=111111111 TEST_DEPLOY_RUN_ID=111111111
  # shellcheck disable=SC2030,SC2031
  export TEST_DEPLOY_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  # shellcheck disable=SC2030,SC2031
  export TEST_CI_RUN_ID=222222222

  local target_case
  for target_case in valid missing-file malformed-json missing-deploy-sha missing-ci-run-id invalid-deploy-sha invalid-ci-run-id; do
    : > "$GITHUB_OUTPUT"
    rm -rf "$RUNNER_TEMP/demo-deploy-target"
    if [[ "$target_case" == valid ]]; then
      TEST_TARGET_CASE="$target_case" GH_TOKEN=test-token bash -euo pipefail "$tmp/download.sh" > /dev/null 2>&1
      [[ "$(cat "$GITHUB_OUTPUT")" == $'sha='"$TEST_DEPLOY_SHA"$'\nci_run_id='"$TEST_CI_RUN_ID" ]] ||
        fail 'the demo deploy must emit the server SHA and selected CI run ID from its target artifact'
    elif TEST_TARGET_CASE="$target_case" GH_TOKEN=test-token bash -euo pipefail "$tmp/download.sh" > /dev/null 2>&1; then
      fail "the demo deploy must reject invalid target artifact metadata ($target_case)"
    fi
  done

  local manual_sha manual_run_id
  manual_sha=cccccccccccccccccccccccccccccccccccccccc
  manual_run_id=333333333
  export EVENT_NAME=workflow_dispatch GITHUB_REF=refs/heads/main GITHUB_SHA="$manual_sha"
  export ISSUE_KEY=MAIN-3121 TEST_API_MAIN_SHA="$manual_sha"
  export TEST_CI_RUNS='[{"head_sha":"cccccccccccccccccccccccccccccccccccccccc","event":"push","status":"completed","conclusion":"success","run_number":52,"id":333333333},{"head_sha":"cccccccccccccccccccccccccccccccccccccccc","event":"push","status":"completed","conclusion":"failure","run_number":53,"id":444444444},{"head_sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","event":"push","status":"completed","conclusion":"success","run_number":99,"id":555555555}]'
  : > "$GITHUB_OUTPUT"
  GH_TOKEN=test-token bash -euo pipefail "$tmp/download.sh" > /dev/null 2>&1
  [[ "$(cat "$GITHUB_OUTPUT")" == $'sha='"$manual_sha"$'\nci_run_id='"$manual_run_id" ]] ||
    fail 'a direct demo deploy must select current main only after that exact SHA has successful push CI'

  : > "$GITHUB_OUTPUT"
  if TEST_API_MAIN_SHA=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb \
    GH_TOKEN=test-token bash -euo pipefail "$tmp/download.sh" > /dev/null 2>&1; then
    fail 'a direct demo deploy must reject a stale main SHA'
  fi
  : > "$GITHUB_OUTPUT"
  if TEST_CI_RUNS='[]' GH_TOKEN=test-token \
    bash -euo pipefail "$tmp/download.sh" > /dev/null 2>&1; then
    fail 'a direct demo deploy must reject a current main SHA without successful push CI'
  fi
)

check_deploy_target_validator() (
  set -euo pipefail
  local tmp output status known_hosts
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  known_hosts='[100.100.162.10]:2223 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIKQL+Dd24X1rDWRMeron0VAqflJ3S+c2BvDMIzQX570n'

  bash .github/scripts/validate-deploy-target.sh \
    QA_INVITE_DEPLOY_HOST 100.100.162.10 \
    QA_INVITE_DEPLOY_PORT 2223 \
    QA_INVITE_DEPLOY_KNOWN_HOSTS "$known_hosts" \
    QA_INVITE_DEPLOY_USER root

  assert_invalid() {
    local host_name=$1 port_name=$2 known_hosts_name=$3 user_name=$4 expected=$5
    local host=$6 port=$7 pinned_hosts=$8 user=$9 result=0 message
    message=$(bash .github/scripts/validate-deploy-target.sh \
      "$host_name" "$host" \
      "$port_name" "$port" \
      "$known_hosts_name" "$pinned_hosts" \
      "$user_name" "$user" 2>&1) || result=$?
    [[ "$result" != 0 && "$message" == *"::error::$expected is "* ]] ||
      fail "deployment target validation must reject $expected with its variable name"
  }

  assert_invalid QA_INVITE_DEPLOY_HOST QA_INVITE_DEPLOY_PORT QA_INVITE_DEPLOY_KNOWN_HOSTS QA_INVITE_DEPLOY_USER QA_INVITE_DEPLOY_HOST '' 2223 "$known_hosts" root
  assert_invalid QA_INVITE_DEPLOY_HOST QA_INVITE_DEPLOY_PORT QA_INVITE_DEPLOY_KNOWN_HOSTS QA_INVITE_DEPLOY_USER QA_INVITE_DEPLOY_PORT 100.100.162.10 '' "$known_hosts" root
  assert_invalid QA_INVITE_DEPLOY_HOST QA_INVITE_DEPLOY_PORT QA_INVITE_DEPLOY_KNOWN_HOSTS QA_INVITE_DEPLOY_USER QA_INVITE_DEPLOY_KNOWN_HOSTS 100.100.162.10 2223 '' root
  assert_invalid QA_INVITE_DEPLOY_HOST QA_INVITE_DEPLOY_PORT QA_INVITE_DEPLOY_KNOWN_HOSTS QA_INVITE_DEPLOY_USER QA_INVITE_DEPLOY_USER 100.100.162.10 2223 "$known_hosts" ''
  assert_invalid QA_INVITE_DEPLOY_HOST QA_INVITE_DEPLOY_PORT QA_INVITE_DEPLOY_KNOWN_HOSTS QA_INVITE_DEPLOY_USER QA_INVITE_DEPLOY_HOST 'bad host' 2223 "$known_hosts" root
  assert_invalid DEV_DEPLOY_HOST DEV_DEPLOY_PORT DEV_DEPLOY_KNOWN_HOSTS DEV_DEPLOY_USER DEV_DEPLOY_PORT 100.100.162.10 65536 "$known_hosts" deploy
  assert_invalid DEMO_DEPLOY_HOST DEMO_DEPLOY_PORT DEMO_DEPLOY_KNOWN_HOSTS DEMO_DEPLOY_USER DEMO_DEPLOY_KNOWN_HOSTS 100.100.162.10 2223 '[100.100.162.10]:2223 ssh-ed25519 invalid!' root
  assert_invalid DEV_DEPLOY_HOST DEV_DEPLOY_PORT DEV_DEPLOY_KNOWN_HOSTS DEV_DEPLOY_USER DEV_DEPLOY_USER 100.100.162.10 2223 "$known_hosts" 'root@charlie'

  dev_query '.jobs."check-dev-deploy-target".steps[] | select(.id == "target") | .run' > "$tmp/dev-gate.sh"
  : > "$tmp/output"
  output=$(DEV_DEPLOY_HOST='' GITHUB_OUTPUT="$tmp/output" \
    bash -euo pipefail "$tmp/dev-gate.sh" 2>&1)
  [[ "$output" == *'::notice::Dev deployment skipped because DEV_DEPLOY_HOST is unset' ]] ||
    fail 'an unset dev host must produce a skip notice'
  [[ "$(grep -Fc '::notice::Dev deployment skipped because DEV_DEPLOY_HOST is unset' <<< "$output")" == 1 &&
    "$(cat "$tmp/output")" == 'configured=false' ]] ||
    fail 'an unset dev host must produce one notice and skip the deploy job'
  [[ "$(dev_query '.jobs.check-demo-deploy-target.needs | join(",")')" == 'check-server-deploy-result,check-dev-deploy-target' &&
    "$(dev_query '.jobs.check-demo-deploy-target.if')" == "$expected_dev_target_if" ]] ||
    fail 'an unset dev host must skip target and image lookup even when no digest artifact exists'

  demo_query '.jobs.deploy-dev.steps[] | select(.id == "target") | .run' > "$tmp/dev-target.sh"

  : > "$tmp/output"
  output=$(DEV_DEPLOY_HOST=100.100.162.10 DEV_DEPLOY_PORT=2223 DEV_DEPLOY_KNOWN_HOSTS="$known_hosts" \
    DEV_DEPLOY_USER=deploy DEMO_DEPLOY_SSH_KEY=fixture-key TS_OAUTH_CLIENT_ID=fixture-id \
    TS_OAUTH_SECRET=fixture-secret GITHUB_OUTPUT="$tmp/output" \
    bash -euo pipefail "$tmp/dev-target.sh" 2>&1)
  [[ -z "$output" && "$(cat "$tmp/output")" == $'tailnet_enabled=false\nenabled=true' ]] ||
    fail 'a complete dev target must pass validation and enable the deploy steps'

  : > "$tmp/output"
  output=$(DEV_DEPLOY_HOST=100.100.162.10 DEV_DEPLOY_PORT=65536 DEV_DEPLOY_KNOWN_HOSTS="$known_hosts" \
    DEV_DEPLOY_USER=deploy DEMO_DEPLOY_SSH_KEY=fixture-key TS_OAUTH_CLIENT_ID=fixture-id \
    TS_OAUTH_SECRET=fixture-secret GITHUB_OUTPUT="$tmp/output" \
    bash -euo pipefail "$tmp/dev-target.sh" 2>&1) || status=$?
  [[ "${status:-0}" != 0 && "$output" == *'::error::DEV_DEPLOY_PORT is malformed'* ]] ||
    fail 'a malformed dev port must fail with its variable name before connecting'
)

check_demo_manual_request() (
  set -euo pipefail
  local tmp
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  demo_query '.jobs.check-server-deploy-result.steps[] | select(.id == "manual") | .run' > "$tmp/manual.sh"
  # The output path is scoped to this subshell and consumed by the extracted workflow step.
  # shellcheck disable=SC2030,SC2031
  export GITHUB_OUTPUT="$tmp/output"
  : > "$GITHUB_OUTPUT"
  GITHUB_REF=refs/heads/main ISSUE_KEY=MAIN-3121 WEB_ROLLBACK_RUN_ID='' bash -euo pipefail "$tmp/manual.sh"
  [[ "$(cat "$GITHUB_OUTPUT")" == 'succeeded=true' ]] || fail 'a valid direct demo request must pass its issue gate'
  GITHUB_REF=refs/heads/main ISSUE_KEY=MAIN-3121 WEB_ROLLBACK_RUN_ID=123 bash -euo pipefail "$tmp/manual.sh"
  if GITHUB_REF=refs/heads/fix ISSUE_KEY=MAIN-3121 WEB_ROLLBACK_RUN_ID='' bash -euo pipefail "$tmp/manual.sh" >/dev/null 2>&1; then
    fail 'a direct demo deployment must reject non-main refs'
  fi
  if GITHUB_REF=refs/heads/main ISSUE_KEY=OTHER-1 WEB_ROLLBACK_RUN_ID='' bash -euo pipefail "$tmp/manual.sh" >/dev/null 2>&1; then
    fail 'a direct demo deployment must reject non-MAIN issue keys'
  fi
  if GITHUB_REF=refs/heads/main ISSUE_KEY='MAIN-1] [web-rollback=123' WEB_ROLLBACK_RUN_ID='' bash -euo pipefail "$tmp/manual.sh" >/dev/null 2>&1; then
    fail 'an issue key must not forge a rollback marker in the run name'
  fi
  if GITHUB_REF=refs/heads/main ISSUE_KEY=MAIN-3121 WEB_ROLLBACK_RUN_ID='123] [other' bash -euo pipefail "$tmp/manual.sh" >/dev/null 2>&1; then
    fail 'a direct demo deployment must reject a malformed rollback run ID'
  fi
)

check_demo_deploy_result() (
  set -euo pipefail
  local tmp
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  demo_query '.jobs.check-server-deploy-result.steps[] | select(.id == "verify") | .run' > "$tmp/verify.sh"
  cat > "$tmp/gh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == api ]]
[[ "$2" == "repos/test/server/actions/runs/$TEST_DEPLOY_RUN_ID/jobs?per_page=100" ]]
case "$TEST_DEPLOY_CONCLUSION" in
  missing) printf '{"jobs":[]}\n' ;;
  ambiguous) printf '{"jobs":[{"name":"deploy: server (prod)","conclusion":"success"},{"name":"deploy: server (prod)","conclusion":"success"}]}\n' ;;
  *) printf '{"jobs":[{"name":"deploy: server (prod)","conclusion":"%s"}]}\n' "$TEST_DEPLOY_CONCLUSION" ;;
esac
SH
  chmod +x "$tmp/gh"
  # These overrides are consumed by the extracted workflow child process.
  # shellcheck disable=SC2030,SC2031
  export PATH="$tmp:$PATH" GITHUB_REPOSITORY=test/server
  # shellcheck disable=SC2030,SC2031
  export DEPLOY_RUN_ID=111111111 TEST_DEPLOY_RUN_ID=111111111
  # shellcheck disable=SC2030,SC2031
  export GITHUB_OUTPUT="$tmp/output"

  local conclusion expected
  for conclusion in success skipped failure missing ambiguous; do
    : > "$GITHUB_OUTPUT"
    expected=false
    if [[ "$conclusion" == success ]]; then
      expected=true
    fi
    TEST_DEPLOY_CONCLUSION="$conclusion" GH_TOKEN=test-token \
      bash -euo pipefail "$tmp/verify.sh" > /dev/null
    [[ "$(cat "$GITHUB_OUTPUT")" == "succeeded=$expected" ]] ||
      fail "the demo gate must accept only one successful server deploy job ($conclusion)"
  done
)

check_demo_credential_gate() (
  set -euo pipefail
  local tmp
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  query '.jobs.deploy-demo.steps[] | select(.id == "demo-gate") | .run' > "$tmp/gate.sh"
  # shellcheck disable=SC2031
  export GITHUB_OUTPUT="$tmp/output"

  run_gate() {
    local enabled="$1" client_id="$2" oauth_secret="$3" expected_state="$4" expected_notice="$5" gate_log
    : > "$GITHUB_OUTPUT"
    gate_log="$(
      TEAGRAM_DEMO_DEPLOY_ENABLED="$enabled" \
        TS_OAUTH_CLIENT_ID="$client_id" \
        TS_OAUTH_SECRET="$oauth_secret" \
        bash -euo pipefail "$tmp/gate.sh"
    )"
    [[ "$(cat "$GITHUB_OUTPUT")" == "enabled=$expected_state" ]] ||
      fail 'the demo credential gate produced the wrong enabled state'
    if [[ -n "$expected_notice" ]]; then
      grep -Fq -- "$expected_notice" <<< "$gate_log" ||
        fail 'the demo credential gate must report why deployment was skipped'
    elif [[ -n "$gate_log" ]]; then
      fail 'the demo credential gate must not emit a notice when deployment is enabled'
    fi
    [[ "$gate_log" != *'fixture-client-id'* && "$gate_log" != *'fixture-oauth-secret'* ]] ||
      fail 'the demo credential gate must not log credential values'
  }

  local missing_credentials_notice='::notice::Public demo deployment skipped: Tailscale OAuth credentials are missing'
  run_gate true '' fixture-oauth-secret false "$missing_credentials_notice"
  run_gate true fixture-client-id '' false "$missing_credentials_notice"
  run_gate true fixture-client-id fixture-oauth-secret true ''
  run_gate false '' '' false '::notice::Public demo deployment is disabled'
)

check_server_deploy_contract() {
  [[ "$(query '.on | keys | sort | join(",")')" == 'workflow_dispatch,workflow_run' ]] ||
    fail 'triggers must be exactly workflow_run and workflow_dispatch'
  [[ "$(query '.on.workflow_dispatch.inputs | keys | join(",")')" == 'issue' ]] ||
    fail 'workflow_dispatch must take only the optional issue input'
  [[ "$(query '.on.workflow_dispatch.inputs.issue.description')" == "$expected_issue_description" ]] ||
    fail 'the issue input description must explain optional reporting'
  [[ "$(query '.on.workflow_dispatch.inputs.issue.required')" == 'false' ]] ||
    fail 'the issue input must be optional'
  [[ "$(query '.on.workflow_dispatch.inputs.issue.type')" == 'string' ]] ||
    fail 'the issue input must be a string'
  [[ -z "$(query '.on.workflow_dispatch.inputs.issue.default')" ]] ||
    fail 'the issue input must default to empty'
  [[ "$(query '."run-name"')" == "$expected_run_name" ]] ||
    fail 'run names must include only non-empty issue keys'
  [[ "$(query '.on.workflow_run.workflows | join(",")')" == 'CI' ]] ||
    fail 'workflow_run must follow only the CI workflow'
  [[ "$(query '.on.workflow_run.types | join(",")')" == 'completed' ]] ||
    fail 'workflow_run must fire only on completed'
  [[ "$(query '.on.workflow_run.branches | join(",")')" == 'main' ]] ||
    fail 'workflow_run must be limited to branches: [main]'
  [[ "$(query '.concurrency.group')" == 'deploy-teagram-server' ]] ||
    fail 'concurrency group must be deploy-teagram-server'
  [[ "$(query '.concurrency."cancel-in-progress"')" == 'false' ]] ||
    fail 'concurrency must not cancel a deploy in progress'
  [[ "$(query '.concurrency.queue')" == 'max' ]] ||
    fail 'production deploys must not replace pending runs in the shared group'
  [[ "$(query '[.jobs | to_entries[] | select(.value.concurrency.queue != null) | .key] | join(",")')" == '' ]] ||
    fail 'the production workflow must use its workflow-level queue without job-level queues'
  [[ "$(query '.permissions | to_entries | map(.key + "=" + .value) | join(",")')" == 'contents=read' ]] ||
    fail 'workflow permissions must be contents: read only'

  [[ "$(query '.jobs | keys | sort | join(",")')" == 'check-deploy-gate,deploy-server' ]] ||
    fail 'the production workflow must contain the deploy gate notice and server deploy jobs'
  [[ "$(query '.jobs."check-deploy-gate".name')" == 'check: deploy-gate' ]] ||
    fail 'the disabled deploy notice job must use the check stage naming contract'
  [[ "$(query '.jobs."check-deploy-gate".if')" == "$expected_disabled_if" ]] ||
    fail 'the disabled deploy notice must run only for deploy candidates when the gate is false'
  [[ "$(query '.jobs."check-deploy-gate"."continue-on-error" // false')" == 'false' ]] ||
    fail 'a disabled production deploy must fail the gate job'
  [[ "$(query '.jobs."check-deploy-gate".steps[] | select(.name == "Report the disabled production deploy") | ."continue-on-error" // false')" == 'false' ]] ||
    fail 'a disabled production deploy must not ignore the reporting step failure'
  [[ "$(query '.jobs."check-deploy-gate".steps[] | select(.name == "Report the disabled production deploy") | .if // ""')" == '' ]] ||
    fail 'the disabled production deploy reporting step must not be skipped'
  local disabled_notice_run disabled_notice_output
  disabled_notice_run="$(query '.jobs."check-deploy-gate".steps[] | select(.name == "Report the disabled production deploy") | .run')"
  grep -Fq 'GITHUB_STEP_SUMMARY' <<< "$disabled_notice_run" ||
    fail 'a disabled production deploy must write a step summary'
  if disabled_notice_output="$(GITHUB_STEP_SUMMARY=/dev/null bash -c "$disabled_notice_run" 2>&1)"; then
    fail 'a disabled production deploy must fail the reporting step'
  fi
  grep -Eq '^::error::.*K3S_TAILNET_API_READY' <<< "$disabled_notice_output" ||
    fail 'a disabled production deploy must name K3S_TAILNET_API_READY in a workflow error'
  [[ "$(query '.jobs."deploy-server".name')" == 'deploy: server (prod)' ]] ||
    fail 'the production deploy job must use the deploy stage naming contract'
  [[ "$(query '.jobs."deploy-server".if')" == "$expected_if" ]] ||
    fail 'the dev job must run only on dispatch or a successful CI push run'
  [[ "$(query '.jobs."deploy-server".environment')" == 'k3s-prod' ]] ||
    fail 'the k3s deploy job must use environment: k3s-prod'
  [[ "$(query '.jobs."deploy-server".steps[] | select(.id == "target") | .env.RUN_HEAD_SHA')" == '${{ github.event.workflow_run.head_sha }}' ]] ||
    fail 'the production deploy must begin from the commit whose CI completed'
  [[ "$(query '.jobs."deploy-server".permissions // {} | to_entries | map(select(.value != "read")) | length')" == 0 ]] ||
    fail 'the dev job must not request write permissions'
  [[ "$(query '.jobs."deploy-server".permissions | to_entries | map(.key + "=" + .value) | join(",")')" == 'actions=read,attestations=read,contents=read' ]] ||
    fail 'the production deploy job must use only actions, attestation, and contents read permissions'
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Upload the demo deployment target") | .uses')" == 'actions/upload-artifact@043fb46d1a93c77aae656e7c1c64a875d1fc6a0a' ]] ||
    fail 'the production deploy must upload its selected SHA and CI run for the demo workflow'
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Upload the demo deployment target") | .with.name')" == 'demo-deploy-target-${{ github.run_id }}' ]] ||
    fail 'the demo target artifact must be named for its Deploy. run'
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Upload the demo deployment target") | .with."if-no-files-found"')" == 'error' ]] ||
    fail 'a missing demo target artifact must fail its upload step visibly'
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Upload the demo deployment target") | ."continue-on-error"')" == 'true' ]] ||
    fail 'a demo handoff upload error must not block the production deploy'
  local target_run
  target_run="$(query '.jobs.deploy-server.steps[] | select(.id == "target") | .run')"
  grep -Fq 'demo-deploy-target.json' <<< "$target_run" ||
    fail 'the production deploy must write the tested target for the demo workflow'
  grep -Fq '"deploy_sha":"%s","ci_run_id":"%s"' <<< "$target_run" ||
    fail 'the demo target must contain the selected server SHA and CI run ID'
  local handoff_step_index deploy_step_index cleanup_step_index
  handoff_step_index="$(grep -nF -m1 '      - name: Upload the demo deployment target' "$workflow" | cut -d: -f1)"
  deploy_step_index="$(grep -nF -m1 '      - name: Deploy, wait for workloads, and smoke the tested release' "$workflow" | cut -d: -f1)"
  cleanup_step_index="$(grep -nF -m1 '      - name: Remove the restricted cluster kubeconfig' "$workflow" | cut -d: -f1)"
  if [[ ! "$handoff_step_index" =~ ^[0-9]+$ || ! "$deploy_step_index" =~ ^[0-9]+$ ||
    ! "$cleanup_step_index" =~ ^[0-9]+$ ]] ||
    (( handoff_step_index <= deploy_step_index || handoff_step_index <= cleanup_step_index )); then
    fail 'the demo handoff must run after production deployment and kubeconfig cleanup'
  fi
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Upload the demo deployment target") | .if')" == '${{ success() }}' ]] ||
    fail 'the demo target artifact must be uploaded only after a verified production deployment'
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Install the restricted cluster kubeconfig") | .env.KUBECONFIG_CONTENT')" == '${{ secrets.KUBECONFIG }}' ]] ||
    fail 'the production deploy must use the dedicated restricted kubeconfig secret'
  kubeconfig_run="$(query '.jobs.deploy-server.steps[] | select(.name == "Install the restricted cluster kubeconfig") | .run')"
  for kubeconfig_check in \
    "https://teagram.tailaa4918.ts.net:6443" \
    'certificate-authority-data' \
    'insecure-skip-tls-verify'; do
    grep --fixed-strings --quiet "$kubeconfig_check" <<< "$kubeconfig_run" ||
      fail "the deploy kubeconfig check must validate $kubeconfig_check"
  done
  grep --fixed-strings --quiet '[[ -z "$insecure_skip" ]]' <<< "$kubeconfig_run" ||
    fail 'the deploy workflow must reject kubeconfigs that set insecure-skip-tls-verify'
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Join the tailnet") | .with.oauth-client-id')" == '${{ secrets.K3S_TS_OAUTH_CLIENT_ID }}' &&
     "$(query '.jobs.deploy-server.steps[] | select(.name == "Join the tailnet") | .with.oauth-secret')" == '${{ secrets.K3S_TS_OAUTH_SECRET }}' &&
     "$(query '.jobs.deploy-server.steps[] | select(.name == "Join the tailnet") | .with.tags')" == 'tag:k3s-deploy' ]] ||
    fail 'the production deploy must join with the k3s-prod-only tagged OAuth client'
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Remove the restricted cluster kubeconfig") | .if')" == '${{ always() }}' ]] ||
    fail 'the restricted kubeconfig must be removed even when a deployment step fails'
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Check out the tested source") | .with.ref')" == '${{ steps.target.outputs.sha }}' &&
     "$(query '.jobs.deploy-server.steps[] | select(.name == "Check out the tested source") | .with."persist-credentials"')" == 'false' ]] ||
    fail 'the deploy runner must check out the selected tested commit without persisting its token'
  [[ "$(query '.jobs.deploy-server.steps[] | select(.id == "digest-artifact") | .env.CI_RUN_ID')" == '${{ steps.target.outputs.ci_run_id }}' &&
     "$(query '.jobs.deploy-server.steps[] | select(.id == "digest-artifact") | .env.DEPLOY_SHA')" == '${{ steps.target.outputs.sha }}' ]] ||
    fail 'production image digests must come from the exact selected CI run and commit'
  digest_run="$(query '.jobs.deploy-server.steps[] | select(.id == "digest-artifact") | .run')"
  { grep -Fq 'gh run download "$CI_RUN_ID"' <<< "$digest_run" &&
    grep -Fq 'k8s-image-digests-$DEPLOY_SHA' <<< "$digest_run"; } ||
    fail 'the deploy runner must download the selected run artifact named for its commit'
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Verify build provenance for every production image") | .env.DEPLOY_SHA')" == '${{ steps.target.outputs.sha }}' ]] ||
    fail 'image provenance must be tied to the selected tested source SHA'
  provenance_run="$(query '.jobs.deploy-server.steps[] | select(.name == "Verify build provenance for every production image") | .run')"
  for provenance_check in '--source-ref refs/heads/main' '--source-digest "$DEPLOY_SHA"' \
    '--signer-workflow teagramhq/teagram-server/.github/workflows/ci.yml' \
    'ghcr.io/teagramhq/teagramd' 'ghcr.io/teagramhq/teagram-migrations' \
    'ghcr.io/teagramhq/teagramd-mc-init' 'ghcr.io/teagramhq/link-edge-landing' \
    'ghcr.io/teagramhq/link-edge-selector'; do
    grep -Fq -- "$provenance_check" <<< "$provenance_run" ||
      fail 'the production deploy must verify main CI provenance for all five images'
  done
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Validate the production release manifest") | .run')" == *'kubectl apply --dry-run=server --filename "$RUNNER_TEMP/k8s-prod.yaml"'* ]] ||
    fail 'the production release must pass server-side dry-run before applying changes'
  local deploy_preflight_run
  deploy_preflight_run="$(query '.jobs.deploy-server.steps[] | select(.name == "Validate the production release manifest") | .run')"
  [[ "$deploy_preflight_run" == *'kubectl create --dry-run=server --filename deploy/k8s/initialize-channel-post-expiring-summaries-job.yaml'* ]] ||
    fail 'the restricted deployer must server-dry-run the maintenance Job before applying resources'
  for permission in 'delete pods' 'create jobs.batch' 'get jobs.batch' 'patch jobs.batch' \
    'create cronjobs.batch' 'get cronjobs.batch' \
    'create persistentvolumeclaims' 'patch persistentvolumeclaims'; do
    grep -Fq "kubectl auth can-i $permission --namespace teagram" <<< "$deploy_preflight_run" ||
      fail 'the restricted deployer must verify its required namespace permissions before applying'
  done
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Take and verify a pre-deploy PostgreSQL backup") | .run')" == *'kubectl create job "$BACKUP_JOB" --from=cronjob/postgres-backup'*'backup=verified'* ]] ||
    fail 'the production release must verify a fresh PostgreSQL dump before deploying'
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Deploy, wait for workloads, and smoke the tested release") | .env.DEPLOY_SHA')" == '${{ steps.target.outputs.sha }}' ]] ||
    fail 'the release runner must receive the commit whose CI passed'
  [[ "$(query '.jobs.deploy-server.steps[] | select(.name == "Deploy, wait for workloads, and smoke the tested release") | .run')" == *'deploy/k8s/deploy-release.sh'* ]] ||
    fail 'the production workflow must delegate apply, rollback, and smoke to the release runner'

  check_target_selection
}

check_qa_invite_contract() {
  local qa_create_account_run qa_operation_run qa_key_install_run qa_validate_index qa_tailnet_index
  [[ "$(qa_query '.name')" == 'Deploy qa-invite.' ]] ||
    fail 'the QA invite workflow name must remain stable'
  [[ "$(qa_query '.jobs.qa-invite.environment')" == 'demo' ]] ||
    fail 'qa-invite must keep using the demo environment and shared deployment key'
  [[ "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Validate operation and deployment settings") | .env.QA_INVITE_DEPLOY_HOST')" == '${{ vars.QA_INVITE_DEPLOY_HOST }}' &&
    "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Validate operation and deployment settings") | .env.QA_INVITE_DEPLOY_PORT')" == '${{ vars.QA_INVITE_DEPLOY_PORT }}' &&
    "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Validate operation and deployment settings") | .env.QA_INVITE_DEPLOY_KNOWN_HOSTS')" == '${{ vars.QA_INVITE_DEPLOY_KNOWN_HOSTS }}' &&
    "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Validate operation and deployment settings") | .env.QA_INVITE_DEPLOY_USER')" == '${{ vars.QA_INVITE_DEPLOY_USER }}' ]] ||
    fail 'qa-invite must read its host, port, known host, and login user from QA_INVITE_DEPLOY_*'
  [[ "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Join the tailnet") | .with.ping')" == '${{ vars.QA_INVITE_DEPLOY_HOST }}' ]] ||
    fail 'qa-invite must ping its pinned QA invite host'
  [[ "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Validate operation and deployment settings") | .run')" == *'.github/scripts/validate-deploy-target.sh'* ]] ||
    fail 'qa-invite must validate all target variables before joining the tailnet'
  qa_validate_index="$(qa_query '.jobs.qa-invite.steps | map(.name) | to_entries | .[] | select(.value == "Validate operation and deployment settings") | .key')"
  qa_tailnet_index="$(qa_query '.jobs.qa-invite.steps | map(.name) | to_entries | .[] | select(.value == "Join the tailnet") | .key')"
  [[ -n "$qa_validate_index" && -n "$qa_tailnet_index" && "$qa_validate_index" -lt "$qa_tailnet_index" ]] ||
    fail 'qa-invite target variables must be validated before connecting to the tailnet'
  ! grep -Eq 'DEMO_DEPLOY_(HOST|PORT|KNOWN_HOSTS|USER)' "$qa_workflow" ||
    fail 'qa-invite must not read the mutable demo target variables'
  ! grep -Fq 'root@' "$qa_workflow" || fail 'qa-invite must not hard-code root as its deploy login'
  [[ "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Create an operator account and store its credential on QA") | .env.QA_INVITE_DEPLOY_USER')" == '${{ vars.QA_INVITE_DEPLOY_USER }}' &&
    "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Run the reviewed QA invite operation") | .env.QA_INVITE_DEPLOY_USER')" == '${{ vars.QA_INVITE_DEPLOY_USER }}' ]] ||
    fail 'all qa-invite deploy commands must use the configured login user'
  [[ "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Create an operator account and store its credential on QA") | .env.QA_INVITE_DEPLOY_HOST')" == '${{ vars.QA_INVITE_DEPLOY_HOST }}' &&
    "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Create an operator account and store its credential on QA") | .env.QA_INVITE_DEPLOY_PORT')" == '${{ vars.QA_INVITE_DEPLOY_PORT }}' &&
    "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Create an operator account and store its credential on QA") | .env.QA_INVITE_DEPLOY_USER')" == '${{ vars.QA_INVITE_DEPLOY_USER }}' ]] ||
    fail 'create-account must receive the configured QA invite host, port, and user'
  [[ "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Run the reviewed QA invite operation") | .env.QA_INVITE_DEPLOY_HOST')" == '${{ vars.QA_INVITE_DEPLOY_HOST }}' &&
    "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Run the reviewed QA invite operation") | .env.QA_INVITE_DEPLOY_PORT')" == '${{ vars.QA_INVITE_DEPLOY_PORT }}' &&
    "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Run the reviewed QA invite operation") | .env.QA_INVITE_DEPLOY_USER')" == '${{ vars.QA_INVITE_DEPLOY_USER }}' ]] ||
    fail 'QA operations must receive the configured QA invite host, port, and user'
  qa_create_account_run="$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Create an operator account and store its credential on QA") | .run')"
  qa_operation_run="$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Run the reviewed QA invite operation") | .run')"
  qa_key_install_run="$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Install the restricted deployment keys") | .run')"
  if [[ "$(qa_query '.jobs.qa-invite.steps[] | select(.name == "Install the restricted deployment keys") | .env.QA_INVITE_DEPLOY_KNOWN_HOSTS')" != '${{ vars.QA_INVITE_DEPLOY_KNOWN_HOSTS }}' ]] ||
    ! grep -Fq 'QA_INVITE_DEPLOY_KNOWN_HOSTS" > "$RUNNER_TEMP/ssh-qa-invite/demo_known_hosts"' <<< "$qa_key_install_run"; then
    fail 'qa-invite must install the configured host pin for its target'
  fi
  grep -Fq '"$QA_INVITE_DEPLOY_USER@$QA_INVITE_DEPLOY_HOST"' <<< "$qa_create_account_run" ||
    fail 'create-account SSH must use the configured QA invite login and host'
  grep -Fq 'ssh -T -p "$QA_INVITE_DEPLOY_PORT"' <<< "$qa_create_account_run" ||
    fail 'create-account SSH must use the configured QA invite port'
  if ! grep -Fq 'StrictHostKeyChecking=yes' <<< "$qa_create_account_run" ||
    ! grep -Fq 'UserKnownHostsFile="$RUNNER_TEMP/ssh-qa-invite/demo_known_hosts"' <<< "$qa_create_account_run"; then
    fail 'create-account SSH must verify the configured QA invite host pin'
  fi
  grep -Fq '"$QA_INVITE_DEPLOY_USER@$QA_INVITE_DEPLOY_HOST"' <<< "$qa_operation_run" ||
    fail 'QA operation SSH must use the configured QA invite login and host'
  grep -Fq 'ssh -T -p "$QA_INVITE_DEPLOY_PORT"' <<< "$qa_operation_run" ||
    fail 'QA operation SSH must use the configured QA invite port'
  if ! grep -Fq 'StrictHostKeyChecking=yes' <<< "$qa_operation_run" ||
    ! grep -Fq 'UserKnownHostsFile="$RUNNER_TEMP/ssh-qa-invite/demo_known_hosts"' <<< "$qa_operation_run"; then
    fail 'QA operation SSH must verify the configured QA invite host pin'
  fi

}

check_demo_contract() {
  local demo_dev_run dev_target_index dev_tailnet_index
  [[ "$(demo_entry_query '.name')" == 'Deploy demo.' ]] ||
    fail 'the demo must have its own workflow status and router result'
  [[ "$(demo_entry_query '.run-name')" == "$expected_demo_run_name" ]] ||
    fail 'direct demo deploy runs must include the issue key in the name for failure routing'
  [[ "$(demo_entry_query '.on | keys | sort | join(",")')" == 'workflow_dispatch,workflow_run' ]] ||
    fail 'the demo workflow must support automatic and direct deployments'
  [[ "$(demo_entry_query '.on.workflow_dispatch.inputs | keys | sort | join(",")')" == 'issue,web_rollback_run_id' ]] ||
    fail 'a direct demo deployment must accept only the issue key and explicit web rollback flag'
  [[ "$(demo_entry_query '.on.workflow_dispatch.inputs.issue.required')" == 'true' ]] ||
    fail 'a direct demo deployment must require an issue key for CI routing'
  [[ "$(demo_entry_query '.on.workflow_dispatch.inputs.issue.type')" == 'string' ]] ||
    fail 'the direct demo deployment issue key must be a string'
  [[ "$(demo_entry_query '.on.workflow_dispatch.inputs.web_rollback_run_id.type')" == 'string' && "$(demo_entry_query '.on.workflow_dispatch.inputs.web_rollback_run_id.default')" == '' && "$(demo_entry_query '.on.workflow_dispatch.inputs.web_rollback_run_id.required')" == 'false' ]] ||
    fail 'web rollback must require an explicit publication run ID and default to no rollback'
  [[ "$(demo_entry_query '.on.workflow_run.workflows | join(",")')" == 'Deploy.' ]] ||
    fail 'the demo workflow must start from the server Deploy. workflow'
  [[ "$(demo_entry_query '.on.workflow_run.types | join(",")')" == 'completed' ]] ||
    fail 'the demo workflow must observe completed Deploy. runs'
  [[ "$(demo_entry_query '.on.workflow_run.branches | join(",")')" == 'main' ]] ||
    fail 'the demo workflow must be limited to Deploy. runs from main'
  [[ "$(demo_entry_query '.permissions | to_entries | map(.key + "=" + .value) | join(",")')" == 'contents=read' ]] ||
    fail 'the demo workflow must use contents: read only'
  [[ "$(demo_entry_query '.concurrency // ""')" == '' ]] ||
    fail 'demo and dev deploys must not share a workflow-wide concurrency slot'
  [[ "$(demo_query '.name')" == 'Deploy demo target.' &&
    "$(demo_query '.on | keys | join(",")')" == 'workflow_call' ]] ||
    fail 'the demo target workflow must only run as a reusable workflow'
  [[ "$(demo_query '.on.workflow_call.inputs | keys | sort | join(",")')" == 'issue,web_rollback_run_id' &&
    "$(demo_query '.on.workflow_call.inputs.issue.type')" == 'string' &&
    "$(demo_query '.on.workflow_call.inputs.issue.default')" == '' &&
    "$(demo_query '.on.workflow_call.inputs.web_rollback_run_id.type')" == 'string' &&
    "$(demo_query '.on.workflow_call.inputs.web_rollback_run_id.default')" == '' ]] ||
    fail 'the reusable demo target must accept the issue key and explicit rollback run ID'
  [[ "$(demo_query '.permissions | to_entries | sort_by(.key) | map(.key + "=" + .value) | join(",")')" == 'actions=read,contents=read' ]] ||
    fail 'the reusable demo target must use read-only permissions'
  [[ "$(demo_entry_query '.jobs.deploy-demo.concurrency.group')" == 'deploy-teagram-demo-target' &&
    "$(demo_entry_query '.jobs.deploy-demo.concurrency."cancel-in-progress"')" == 'false' &&
    "$(demo_entry_query '.jobs.deploy-demo.concurrency.queue')" == 'max' ]] ||
    fail 'the demo caller must hold an independent non-canceling max queue'
  [[ "$(demo_entry_query '.jobs.deploy-demo.needs // [] | join(",")')" == '' &&
    "$(demo_entry_query '.jobs.deploy-demo.if')" == "$expected_demo_caller_if" &&
    "$(demo_entry_query '.jobs.deploy-demo.uses')" == './.github/workflows/deploy-demo-target.yml' &&
    "$(demo_entry_query '.jobs.deploy-demo.with.issue')" == "\${{ inputs.issue || '' }}" &&
    "$(demo_entry_query '.jobs.deploy-demo.with.web_rollback_run_id')" == "\${{ inputs.web_rollback_run_id || '' }}" &&
    "$(demo_entry_query '.jobs.deploy-demo.secrets')" == 'inherit' ]] ||
    fail 'the demo queue must start before target lookup and cover the reusable target workflow'
  [[ "$(demo_query '.jobs.check-demo-deploy-target.needs')" == 'check-server-deploy-result' &&
    "$(demo_query '.jobs."build-demo-web".needs')" == 'check-demo-deploy-target' &&
    "$(demo_query '.jobs.deploy-demo.needs | join(",")')" == 'check-server-deploy-result,check-demo-deploy-target,build-demo-web' ]] ||
    fail 'the held reusable call must resolve the target before building and publish before releasing its queue'
  [[ "$(demo_entry_query '.jobs.deploy-dev.concurrency.group')" == 'deploy-teagram-dev-target' &&
    "$(demo_entry_query '.jobs.deploy-dev.concurrency."cancel-in-progress"')" == 'false' &&
    "$(demo_entry_query '.jobs.deploy-dev.concurrency.queue')" == 'max' ]] ||
    fail 'dev deployments must have an independent non-canceling max queue'
  [[ "$(demo_entry_query '.jobs.deploy-dev.concurrency.group == .jobs.deploy-demo.concurrency.group')" == 'false' ]] ||
    fail 'demo and dev deployments must use separate concurrency groups'
  [[ "$(demo_query '.concurrency // ""')" == '' &&
    "$(demo_query '.jobs.build-demo-web.concurrency // ""')" == '' &&
    "$(demo_query '.jobs.deploy-demo.concurrency // ""')" == '' ]] ||
    fail 'the reusable demo target must rely on the caller queue instead of nested concurrency locks'
  [[ "$(demo_query '.jobs | keys | sort | join(",")')" == 'build-demo-web,check-demo-deploy-target,check-server-deploy-result,deploy-demo' ]] ||
    fail 'the reusable target must keep lookup, web build, and publication in the serialized call'
  [[ "$(demo_entry_query '.jobs | keys | sort | join(",")')" == 'deploy-demo,deploy-dev' ]] ||
    fail 'the caller must put each target path in its own queue before running checks'
  [[ "$(dev_query '.name')" == 'Deploy dev target.' &&
    "$(dev_query '.on | keys | join(",")')" == 'workflow_call' &&
    "$(dev_query '.on.workflow_call.inputs | keys | join(",")')" == 'issue' &&
    "$(dev_query '.on.workflow_call.inputs.issue.type')" == 'string' &&
    "$(dev_query '.on.workflow_call.inputs.issue.default')" == '' ]] ||
    fail 'the dev target workflow must be reusable and accept only the issue key'
  [[ "$(dev_query '.permissions | to_entries | sort_by(.key) | map(.key + "=" + .value) | join(",")')" == 'actions=read,contents=read' ]] ||
    fail 'the reusable dev target must use read-only permissions'
  [[ "$(demo_entry_query '.jobs.deploy-dev.needs // [] | join(",")')" == '' &&
    "$(demo_entry_query '.jobs.deploy-dev.if')" == "$expected_demo_caller_if" &&
    "$(demo_entry_query '.jobs.deploy-dev.uses')" == './.github/workflows/deploy-dev-target.yml' &&
    "$(demo_entry_query '.jobs.deploy-dev.with.issue')" == "\${{ inputs.issue || '' }}" &&
    "$(demo_entry_query '.jobs.deploy-dev.secrets')" == 'inherit' ]] ||
    fail 'the dev queue must be acquired before lookup and hold through rollout, including delayed lookups'
  [[ "$(dev_query '.concurrency // ""')" == '' &&
    "$(dev_query '.jobs.deploy-dev.concurrency // ""')" == '' &&
    "$(dev_query '.jobs | keys | sort | join(",")')" == 'check-demo-deploy-target,check-dev-deploy-target,check-server-deploy-result,deploy-dev' ]] ||
    fail 'the dev reusable workflow must keep lookup and rollout inside the caller queue without nested locks'
  [[ "$(demo_query '.jobs.check-server-deploy-result.name')" == 'check: server-deploy-result' ]] ||
    fail 'the server deploy verification job must follow the check-stage naming contract'
  [[ "$(demo_query '.jobs.check-server-deploy-result.permissions | to_entries | map(.key + "=" + .value) | join(",")')" == 'actions=read' ]] ||
    fail 'the verification job must use actions: read only'
  [[ "$(demo_query '.jobs.check-server-deploy-result.outputs.succeeded')" == '${{ steps.verify.outputs.succeeded || steps.manual.outputs.succeeded }}' ]] ||
    fail 'the verified deploy or direct-request result must gate the demo job'
  [[ "$(demo_query '.jobs.check-demo-deploy-target.name')" == 'check: demo-deploy-target' &&
    "$(demo_query '.jobs.check-demo-deploy-target.needs')" == 'check-server-deploy-result' &&
    "$(demo_query '.jobs.check-demo-deploy-target.if')" == "\${{ needs.check-server-deploy-result.outputs.succeeded == 'true' }}" ]] ||
    fail 'the shared deploy target must resolve only after the server deploy succeeds'
  [[ "$(demo_query '.jobs.check-demo-deploy-target.outputs.sha')" == '${{ steps.target.outputs.sha }}' &&
    "$(demo_query '.jobs.check-demo-deploy-target.outputs.ci_run_id')" == '${{ steps.target.outputs.ci_run_id }}' &&
    "$(demo_query '.jobs.check-demo-deploy-target.outputs.digest')" == '${{ steps.image.outputs.digest }}' ]] ||
    fail 'the demo target must expose the tested SHA and image digest inside the held queue'
  [[ "$(dev_query '.jobs.check-demo-deploy-target.needs | join(",")')" == 'check-server-deploy-result,check-dev-deploy-target' &&
    "$(dev_query '.jobs.check-demo-deploy-target.if')" == "$expected_dev_target_if" &&
    "$(dev_query '.jobs.check-demo-deploy-target.outputs.sha')" == '${{ steps.target.outputs.sha }}' &&
    "$(dev_query '.jobs.check-demo-deploy-target.outputs.digest')" == '${{ steps.image.outputs.digest }}' ]] ||
    fail 'the queued dev path must resolve its target and digest only after the configured-host gate'
  [[ "$(dev_query '.jobs.check-demo-deploy-target.steps[] | select(.id == "target") | .run')" == "$(demo_query '.jobs.check-demo-deploy-target.steps[] | select(.id == "target") | .run')" &&
    "$(dev_query '.jobs.check-demo-deploy-target.steps[] | select(.id == "image") | .run')" == "$(demo_query '.jobs.check-demo-deploy-target.steps[] | select(.id == "image") | .run')" ]] ||
    fail 'the independent dev path must resolve the same server target and image digest as demo'
  [[ "$(demo_query '.jobs.check-demo-deploy-target.steps[] | select(.id == "target") | .env.DEPLOY_RUN_ID')" == '${{ github.event.workflow_run.id }}' &&
    "$(demo_query '.jobs.check-demo-deploy-target.steps[] | select(.id == "target") | .env.EVENT_NAME')" == '${{ github.event_name }}' &&
    "$(demo_query '.jobs.check-demo-deploy-target.steps[] | select(.id == "target") | .env.ISSUE_KEY')" == '${{ inputs.issue }}' ]] ||
    fail 'target resolution must distinguish workflow_run and direct demo deployments'
  [[ "$(demo_query '.jobs.check-demo-deploy-target.steps[] | select(.id == "image") | .env.CI_RUN_ID')" == '${{ steps.target.outputs.ci_run_id }}' &&
    "$(demo_query '.jobs.check-demo-deploy-target.steps[] | select(.id == "image") | .env.DEPLOY_SHA')" == '${{ steps.target.outputs.sha }}' ]] ||
    fail 'the shared image digest must come from the CI run selected for the target SHA'
  [[ "$(dev_query '.jobs.check-dev-deploy-target.name')" == 'check: dev-deploy-target' &&
    "$(dev_query '.jobs.check-dev-deploy-target.needs')" == 'check-server-deploy-result' &&
    "$(dev_query '.jobs.check-dev-deploy-target.outputs.configured')" == '${{ steps.target.outputs.configured }}' &&
    "$(dev_query '.jobs.check-dev-deploy-target.environment')" == 'demo' ]] ||
    fail 'the dev target gate must run before image lookup inside the held dev queue'
  [[ "$(dev_query '.jobs.check-dev-deploy-target.steps[] | select(.id == "target") | .env.DEV_DEPLOY_HOST')" == '${{ vars.DEV_DEPLOY_HOST }}' ]] ||
    fail 'the dev target gate must inspect the demo-environment host variable'
  [[ "$(dev_query '.jobs.check-dev-deploy-target.steps[] | select(.id == "target") | .run')" == *'configured=false'* &&
    "$(dev_query '.jobs.check-dev-deploy-target.steps[] | select(.id == "target") | .run')" == *'::notice::Dev deployment skipped because DEV_DEPLOY_HOST is unset'* ]] ||
    fail 'an unset dev host must report one notice and skip the deploy job'
  [[ "$(demo_query '.jobs.check-server-deploy-result.steps[] | select(.id == "verify").if')" == '${{ github.event_name == '"'"'workflow_run'"'"' }}' ]] ||
    fail 'the server deploy check must run only for workflow_run events'
  [[ "$(demo_query '.jobs.check-server-deploy-result.steps[] | select(.id == "manual").if')" == '${{ github.event_name == '"'"'workflow_dispatch'"'"' }}' ]] ||
    fail 'direct demo deploys must validate the selected main ref and issue key'
  [[ "$(demo_query '.jobs.check-server-deploy-result.steps[] | select(.id == "manual") | .env.WEB_ROLLBACK_RUN_ID')" == '${{ inputs.web_rollback_run_id }}' ]] ||
    fail 'direct demo deploys must validate the requested rollback run ID'
  [[ "$(dev_query '.jobs.check-server-deploy-result.steps[] | select(.id == "manual") | .env.ISSUE_KEY')" == '${{ inputs.issue }}' &&
    "$(dev_query '.jobs.check-server-deploy-result.steps[] | select(.id == "manual") | .env.WEB_ROLLBACK_RUN_ID // ""')" == '' &&
    "$(dev_query '.jobs.check-server-deploy-result.steps[] | select(.id == "manual") | .run')" != *'WEB_ROLLBACK_RUN_ID'* ]] ||
    fail 'the direct dev path must validate its issue attribution without depending on web rollback input'
  [[ "$(demo_query '.jobs.check-server-deploy-result.steps[] | select(.id == "verify") | .env.DEPLOY_RUN_ID')" == '${{ github.event.workflow_run.id }}' ]] ||
    fail 'the verifier must inspect the workflow run that triggered the demo'
  local deploy_verify_run
  deploy_verify_run="$(demo_query '.jobs.check-server-deploy-result.steps[] | select(.id == "verify") | .run')"
  grep -Fq 'actions/runs/$DEPLOY_RUN_ID/jobs?per_page=100' <<< "$deploy_verify_run" ||
    fail 'the verifier must inspect jobs from the triggering Deploy. run'
  grep -Fq 'select(.name == "deploy: server (prod)")' <<< "$deploy_verify_run" ||
    fail 'the verifier must identify the production server deploy job'
  [[ "$(demo_query '.jobs."build-demo-web".name')" == 'build: demo-web' ]] ||
    fail 'the web build job must follow the build-stage naming contract'
  [[ "$(demo_query '.jobs."build-demo-web".needs')" == 'check-demo-deploy-target' && "$(demo_query '.jobs."build-demo-web".if')" == "$expected_demo_build_if" ]] ||
    fail 'the web build must wait for the tested target lookup while holding the caller queue'
  [[ "$(demo_query '.jobs."build-demo-web".permissions | to_entries | map(.key + "=" + .value) | join(",")')" == 'contents=read' ]] ||
    fail 'the web build must use only read-only contents permission'
  [[ "$(demo_query '.jobs."build-demo-web".environment // ""')" == '' ]] ||
    fail 'the web build must not access the demo environment'
  [[ "$(demo_query '.jobs."build-demo-web"."continue-on-error"')" == 'true' && "$(demo_query '.jobs."build-demo-web".outputs.result')" == '${{ steps.build_result.outputs.result }}' && "$(demo_query '.jobs."build-demo-web".steps[] | select(.id == "build_result") | .env.WEB_BUILD_STATUS')" == '${{ job.status }}' && "$(demo_query '.jobs."build-demo-web".steps[] | select(.id == "build_result") | .if')" == '${{ always() }}' ]] ||
    fail 'the raw web build result must remain available when the build fails'
  if grep -Fq 'secrets.' <<< "$(demo_query '.jobs."build-demo-web" | to_json')"; then
    fail 'the web build must not reference secrets'
  fi
  [[ "$(demo_query '.jobs."build-demo-web".outputs.source_commit')" == '${{ steps.publication.outputs.source_commit }}' && "$(demo_query '.jobs."build-demo-web".outputs.artifact_digest')" == '${{ steps.publication.outputs.artifact_digest }}' ]] ||
    fail 'the web build must expose the resolved publication identity'
  [[ "$(demo_query '.jobs."build-demo-web".outputs.publication_run_id')" == '${{ steps.publication.outputs.run_id }}' ]] ||
    fail 'the web build must expose the verified publication run ID'
  [[ "$(demo_query '.jobs."build-demo-web".steps[] | select(.name == "Check out the workflow source commit") | .with.ref')" == "$expected_demo_resolver_ref" && "$(demo_query '.jobs."build-demo-web".steps[] | select(.name == "Check out the workflow source commit") | .with."persist-credentials"')" == 'false' ]] ||
    fail 'the web build must use the trusted workflow source without persisting credentials'
  [[ "$(demo_query '.jobs."build-demo-web".steps[] | select(.name == "Check out the resolved web source") | .with.ref')" == '${{ steps.publication.outputs.source_commit }}' && "$(demo_query '.jobs."build-demo-web".steps[] | select(.name == "Check out the resolved web source") | .with."persist-credentials"')" == 'false' ]] ||
    fail 'the web build must check out the resolved source without persisting credentials'
  [[ "$(demo_query '.jobs."build-demo-web".steps[] | select(.name == "Rebuild and verify the live web artifact") | .env.WEB_SOURCE_SHA')" == '${{ steps.publication.outputs.source_commit }}' && "$(demo_query '.jobs."build-demo-web".steps[] | select(.name == "Rebuild and verify the live web artifact") | .env.WEB_ARTIFACT_DIGEST')" == '${{ steps.publication.outputs.artifact_digest }}' ]] ||
    fail 'the rebuild must verify the resolved source and digest'
  [[ "$(demo_query '.jobs."build-demo-web".steps[] | select(.name == "Rebuild and verify the live web artifact") | .run')" == *'deploy/teagram-demo/build-web-artifact.sh'* ]] ||
    fail 'the build must use the digest-verifying script'
  [[ "$(demo_query '.jobs."build-demo-web".outputs.artifact_name')" == '${{ steps.package.outputs.name }}' && "$(demo_query '.jobs."build-demo-web".steps[] | select(.name == "Upload the verified web artifact") | .with.name')" == '${{ steps.package.outputs.name }}' ]] ||
    fail 'the current deploy run must upload the resolved web archive'
  [[ "$(demo_query '.jobs."build-demo-web".steps[] | select(.id == "package") | .run')" == *'demo-web-release-%s-%s'* && "$(demo_query '.jobs."build-demo-web".steps[] | select(.id == "package") | .run')" == *'"$WEB_SOURCE_SHA" "$GITHUB_RUN_ATTEMPT"'* ]] ||
    fail 'the web artifact name must include the source and build attempt'
  [[ "$(demo_query '.jobs."build-demo-web".steps[] | select(.id == "package") | .run')" == *'tar -czf "$archive" -C teagram-web/dist-private .'* && "$(demo_query '.jobs."build-demo-web".steps[] | select(.id == "package") | .run')" == *'sha256sum "$archive"'* ]] ||
    fail 'the verified web build must be packaged with its checksum'
  [[ "$(demo_query '.jobs."build-demo-web".steps[] | select(.name == "Upload the verified web artifact") | .with.path')" == *'.tar.gz.sha256'* ]] ||
    fail 'the uploaded web archive must include its checksum'
  [[ "$(demo_query '.jobs."build-demo-web".steps[] | select(.name == "Upload the verified web artifact") | .with."if-no-files-found"')" == 'error' ]] ||
    fail 'the web archive upload must fail when files are missing'
  [[ "$(demo_query '.jobs.deploy-demo.needs | join(",")')" == 'check-server-deploy-result,check-demo-deploy-target,build-demo-web' ]] ||
    fail 'the demo deployment must wait for server verification, shared target resolution, and the deploy-time web build'
  [[ "$(demo_query '.jobs.deploy-demo.if')" == "$expected_demo_if" ]] ||
    fail 'the demo job must require both workflow success and a successful server deploy job'
  [[ "$(demo_query '.jobs.deploy-demo.continue-on-error // ""')" == '' ]] ||
    fail 'the demo workflow must report deployment failures'
  [[ "$(demo_query '.jobs.deploy-demo.environment')" == 'demo' ]] ||
    fail 'the demo job must use the separate demo environment'
  [[ "$(query '.jobs.deploy-demo.steps[0].id')" == 'demo-gate' ]] ||
    fail 'the demo environment gate must be the first step in the demo environment'
  [[ "$(query '.jobs.deploy-demo.steps[0].env.TEAGRAM_DEMO_DEPLOY_ENABLED')" == '${{ vars.TEAGRAM_DEMO_DEPLOY_ENABLED }}' ]] ||
    fail 'the demo gate must read the environment-scoped deployment variable after environment setup'
  [[ "$(query '.jobs.deploy-demo.steps[0].env.TS_OAUTH_CLIENT_ID')" == '${{ secrets.TS_OAUTH_CLIENT_ID }}' ]] ||
    fail 'the demo gate must read the Tailscale OAuth client ID from the demo environment'
  [[ "$(query '.jobs.deploy-demo.steps[0].env.TS_OAUTH_SECRET')" == '${{ secrets.TS_OAUTH_SECRET }}' ]] ||
    fail 'the demo gate must read the Tailscale OAuth secret from the demo environment'
  local demo_gate_run
  demo_gate_run="$(query '.jobs.deploy-demo.steps[0].run')"
  [[ "$demo_gate_run" == *'enabled=true'* && "$demo_gate_run" == *'enabled=false'* ]] ||
    fail 'the demo gate must explicitly set its output for both enabled and disabled states'
  grep -Fq '[[ -z "$TS_OAUTH_CLIENT_ID" || -z "$TS_OAUTH_SECRET" ]]' <<< "$demo_gate_run" ||
    fail 'the demo gate must skip when either Tailscale OAuth credential is missing'
  grep -Fq '::notice::Public demo deployment skipped: Tailscale OAuth credentials are missing' <<< "$demo_gate_run" ||
    fail 'the demo gate must report when it skips for missing Tailscale OAuth credentials'
  [[ "$(query '[.jobs.deploy-demo.steps[] | select(has("continue-on-error")) | .id] | join(",")')" == '' ]] ||
    fail 'the demo deploy steps must not suppress errors'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.id == "web-gate") | .env.DEMO_WEB_BUILD_RESULT')" == '${{ needs.build-demo-web.outputs.result }}' && "$(query '.jobs.deploy-demo.steps[] | select(.id == "web-gate") | .env.DEMO_WEB_JOB_RESULT')" == '${{ needs.build-demo-web.result }}' ]] ||
    fail 'the web gate must evaluate the deploy-time web build result'
  local demo_web_gate_run
  demo_web_gate_run="$(query '.jobs.deploy-demo.steps[] | select(.id == "web-gate") | .run')"
  [[ "$demo_web_gate_run" == *'"$DEMO_WEB_BUILD_RESULT" == '\''success'\'''* && "$demo_web_gate_run" == *'"$DEMO_WEB_JOB_RESULT" == '\''success'\'''* ]] ||
    fail 'the web gate must reject a non-deployable live publication'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Download the web artifact from this deploy run") | .if')" == "$expected_demo_web_step_if" ]] ||
    fail 'web artifact download must run only when the live publication is deployable'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Join the tailnet") | .if')" == "$expected_demo_step_if" ]] ||
    fail 'the demo tailnet connection must run only when public demo deployment is enabled'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Install the demo deploy key") | .if')" == "$expected_demo_step_if" ]] ||
    fail 'the demo key installation must run only when public demo deployment is enabled'
  local demo_validate_index demo_tailnet_index
  demo_validate_index="$(query '.jobs.deploy-demo.steps | map(.name) | to_entries | .[] | select(.value == "Install the demo deploy key") | .key')"
  demo_tailnet_index="$(query '.jobs.deploy-demo.steps | map(.name) | to_entries | .[] | select(.value == "Join the tailnet") | .key')"
  [[ -n "$demo_validate_index" && -n "$demo_tailnet_index" && "$demo_validate_index" -lt "$demo_tailnet_index" ]] ||
    fail 'the demo target must be validated before connecting to the tailnet'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Install the demo deploy key") | .run')" == *'.github/scripts/validate-deploy-target.sh'* ]] ||
    fail 'the demo target must use the shared variable validator before connecting'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Deploy the tested server commit to demo") | .if')" == "$expected_demo_step_if" ]] ||
    fail 'the demo server deployment must run when public demo deployment is enabled, regardless of web pin state'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Fail if the live web publication is not deployable") | .if')" == "$expected_demo_web_failure_if" ]] ||
    fail 'a rejected live web publication must fail visibly after the public server deployment'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Publish the verified web artifact on the demo origin") | .if')" == "$expected_demo_web_step_if" ]] ||
    fail 'the web publish step must require a deployable live publication'
  local demo_server_step_index demo_resolver_failure_step_index demo_web_download_step_index demo_web_pin_failure_step_index
  demo_server_step_index="$(grep -nF -m1 '      - name: Deploy the tested server commit to demo' "$demo_workflow" | cut -d: -f1)"
  demo_resolver_failure_step_index="$(grep -nF -m1 '      - name: Fail after server deploy when web build failed' "$demo_workflow" | cut -d: -f1)"
  demo_web_download_step_index="$(grep -nF -m1 '      - name: Download the web artifact from this deploy run' "$demo_workflow" | cut -d: -f1)"
  demo_web_pin_failure_step_index="$(grep -nF -m1 '      - name: Fail if the live web publication is not deployable' "$demo_workflow" | cut -d: -f1)"
  if [[ ! "$demo_server_step_index" =~ ^[0-9]+$ || ! "$demo_web_download_step_index" =~ ^[0-9]+$ ||
    ! "$demo_resolver_failure_step_index" =~ ^[0-9]+$ || ! "$demo_web_pin_failure_step_index" =~ ^[0-9]+$ ]] ||
    (( demo_server_step_index >= demo_web_download_step_index ||
      demo_server_step_index >= demo_resolver_failure_step_index ||
      demo_resolver_failure_step_index >= demo_web_download_step_index ||
      demo_web_download_step_index >= demo_web_pin_failure_step_index )); then
    fail 'web publication or artifact failures must not prevent the public server deployment from running'
  fi
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Deploy the tested server commit to demo") | .id')" == 'server-deploy' ]] ||
    fail 'the server deployment must expose its result to the resolver failure gate'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Fail after server deploy when web build failed") | .if')" == "\${{ always() && steps.demo-gate.outputs.enabled == 'true' && (needs.build-demo-web.result != 'success' || needs.build-demo-web.outputs.result != 'success') && steps.server-deploy.outcome == 'success' }}" ]] ||
    fail 'resolver errors must fail visibly only after a successful demo server deployment'
  local resolver_failure_run
  resolver_failure_run="$(query '.jobs.deploy-demo.steps[] | select(.name == "Fail after server deploy when web build failed") | .run')"
  grep -Fq '::error::Public server deployed, but the live web publication build failed' <<< "$resolver_failure_run" ||
    fail 'resolver errors after server deployment must be annotated'
  grep -Fq 'exit 1' <<< "$resolver_failure_run" ||
    fail 'resolver errors after server deployment must fail the demo workflow'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Remove the demo deploy key") | .if')" == "$expected_demo_cleanup_if" ]] ||
    fail 'the demo deploy key must be removed even when deployment fails'
  [[ "$(query '.jobs.deploy-demo.permissions // {} | to_entries | map(select(.value != "read")) | length')" == 0 ]] ||
    fail 'the demo job must not request write permissions'
  [[ "$(query '.jobs.deploy-demo.permissions.actions')" == 'read' ]] ||
    fail 'the demo job must use read-only access to the tested CI artifact'
  local web_download_run
  web_download_run="$(query '.jobs.deploy-demo.steps[] | select(.name == "Download the web artifact from this deploy run") | .run')"
  grep -Fq 'gh run download "$GITHUB_RUN_ID"' <<< "$web_download_run" ||
    fail 'the credentialed demo job must download the web artifact built in this deploy run'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.id == "demo-web-artifact") | .env.WEB_SOURCE_SHA')" == '${{ needs.build-demo-web.outputs.source_commit }}' ]] ||
    fail 'the download must use the deploy-time build source'
  grep -Fq 'demo-web-release-${WEB_SOURCE_SHA}-[1-9][0-9]*' <<< "$web_download_run" ||
    fail 'the web artifact name must match the resolved source and build attempt'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.id == "demo-web-artifact") | .env.WEB_ARTIFACT_NAME')" == '${{ needs.build-demo-web.outputs.artifact_name }}' ]] ||
    fail 'the download must use the exact artifact name produced by the build'
  grep -Fq 'sha256sum "$archive"' <<< "$web_download_run" ||
    fail 'the credentialed demo job must verify the archived web artifact checksum'

  [[ "$(query '.jobs[].steps[] | select(.id == "target") | .env.RUN_HEAD_SHA')" == '${{ github.event.workflow_run.head_sha }}' ]] ||
    fail 'the target step must take the CI run head_sha'
  [[ "$(query '.jobs[].steps[] | select(.id == "target") | .env.RUN_ID')" == '${{ github.event.workflow_run.id }}' ]] ||
    fail 'the target step must retain the triggering CI run id'
  grep -Fq 'actions/workflows/ci.yml/runs?branch=main&event=push&status=success&per_page=1' <<< "$(query '.jobs[].steps[] | select(.id == "target") | .run')" ||
    fail 'a manual run must resolve the newest successful CI push run on main'
  local ssh_steps demo_ssh_steps demo_port_run
  ssh_steps="$(query '[.jobs."deploy-server".steps[] | select(.run // "" | test("(^|\\s)ssh\\s"))] | length')"
  [[ "$ssh_steps" == 0 ]] || fail 'the production deploy must apply to k3s instead of SSHing to the Compose host'
  local checkout_steps dev_step_names
  checkout_steps="$(query '[.jobs."deploy-server".steps[] | select(.uses // "" | test("^actions/checkout@"))] | length')"
  [[ "$checkout_steps" == 1 ]] || fail 'the server deploy runner must check out only the selected tested source'
  checkout_steps="$(query '[.jobs.deploy-demo.steps[] | select(.uses // "" | test("^actions/checkout@"))] | length')"
  [[ "$checkout_steps" == 1 ]] || fail 'the credentialed demo job must check out only the trusted workflow source'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Check out the workflow source commit") | .with.ref')" == "$expected_demo_resolver_ref" ]] ||
    fail 'the credentialed demo job must check out the trusted workflow revision'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Check out the workflow source commit") | .with."persist-credentials"')" == 'false' ]] ||
    fail 'the workflow-source checkout must not persist its credential'
  [[ "$(query '[.jobs.deploy-demo.steps[] | select(.uses // "" | test("^pnpm/action-setup@|^actions/setup-node@"))] | length')" == 0 ]] ||
    fail 'the credentialed demo job must not install or run web build dependencies'
  dev_step_names="$(query '.jobs."deploy-server".steps | map(.name) | join("|")')"
  [[ "$dev_step_names" == *'Deploy, wait for workloads, and smoke the tested release|Remove the restricted cluster kubeconfig|Upload the demo deployment target' && "$(query '.jobs."deploy-server".steps[-2].name')" == 'Remove the restricted cluster kubeconfig' ]] ||
    fail 'the restricted cluster kubeconfig must be removed before the demo handoff'
  grep -Fq 'KUBECONFIG_CONTENT: ${{ secrets.KUBECONFIG }}' "$workflow" ||
    fail 'only the restricted cluster kubeconfig secret may be installed in the deploy runner'
  [[ "$(query '.jobs."deploy-server".steps[] | select(.name == "Join the tailnet") | .with.ping')" == '${{ steps.kubeconfig.outputs.api_host }}' ]] ||
    fail 'the deploy runner must ping the k3s API host taken from the kubeconfig secret'
  kubeconfig_index="$(query '.jobs."deploy-server".steps | map(.name) | to_entries | .[] | select(.value == "Install the restricted cluster kubeconfig") | .key')"
  tailnet_index="$(query '.jobs."deploy-server".steps | map(.name) | to_entries | .[] | select(.value == "Join the tailnet") | .key')"
  [[ -n "$kubeconfig_index" && -n "$tailnet_index" && "$kubeconfig_index" -lt "$tailnet_index" ]] ||
    fail 'the kubeconfig must be installed before the tailnet join that reads its API host'
  [[ "$(query '.jobs."deploy-server".steps[] | select(.name == "Install the restricted cluster kubeconfig") | .id')" == kubeconfig ]] ||
    fail 'the kubeconfig step must expose the API host output'
  ! grep -Fq '100.124.236.66' "$workflow" ||
    fail 'the deploy workflow must not name the deleted teagram LXC address'
  demo_ssh_steps="$(query '[.jobs.deploy-demo.steps[] | select(.run // "" | test("(^|\\s)ssh\\s"))] | length')"
  [[ "$demo_ssh_steps" == 2 ]] || fail "expected server and web demo ssh steps, found $demo_ssh_steps"
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Deploy the tested server commit to demo") | .env.DEPLOY_SHA')" == '${{ needs.check-demo-deploy-target.outputs.sha }}' ]] ||
    fail 'the demo ssh step must deploy the exact SHA from the Deploy. run'
  grep -Fq '"$DEMO_DEPLOY_USER@$DEMO_DEPLOY_HOST" "$DEPLOY_SHA $DEPLOY_IMAGE_DIGEST"' <<< "$(query '.jobs.deploy-demo.steps[] | select(.name == "Deploy the tested server commit to demo") | .run')" ||
    fail 'the demo ssh step must send the tested SHA and trusted image digest using the configured login'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Deploy the tested server commit to demo") | .env.DEPLOY_IMAGE_DIGEST')" == '${{ needs.check-demo-deploy-target.outputs.digest }}' ]] ||
    fail 'the demo ssh step must use the shared tested image digest'
  local digest_run
  digest_run="$(demo_query '.jobs."check-demo-deploy-target".steps[] | select(.id == "image") | .run')"
  grep -Fq 'gh run download "$CI_RUN_ID"' <<< "$digest_run" ||
    fail 'the demo image digest must be read from the trusted CI run artifact'
  grep -Fq 'demo-image-digest-$DEPLOY_SHA' <<< "$digest_run" ||
    fail 'the demo digest artifact must be selected by the exact tested SHA'
  grep -Fq '^sha256:[0-9a-f]{64}$' <<< "$digest_run" ||
    fail 'the downloaded image digest must be validated before SSH'
  if ! grep -Fq 'resolve_web_artifact_pin.py' "$demo_forced_command" ||
    ! grep -Fq -- '--verify-release-identity "$WEB_SOURCE_SHA" "$WEB_ARTIFACT_DIGEST"' "$demo_forced_command" ||
    ! grep -Fq -- '--verify-rollback-request "$WEB_ROLLBACK_DISPATCH_RUN_ID" "$DEMO_SHA" "$WEB_PUBLICATION_RUN_ID"' "$demo_forced_command"; then
    fail 'the forced demo command must verify the release identity against the live publication'
  fi
  local forced_identity_binding
  for forced_identity_binding in \
    'WEB_IDENTITY=$(python3' \
    'DEPLOY_WEB_PUBLICATION_RUN_ID="$WEB_PUBLICATION_RUN_ID"' \
    'DEPLOY_WEB_EXPECTED_ENDPOINT="$WEB_EXPECTED_ENDPOINT"' \
    'DEPLOY_WEB_EXPECTED_FINGERPRINT="$WEB_EXPECTED_FINGERPRINT"' \
    'DEPLOY_WEB_ROLLBACK_ALLOWED="$WEB_ROLLBACK_ALLOWED"'; do
    grep -Fq "$forced_identity_binding" "$demo_forced_command" ||
      fail 'the forced command must pass its independently verified publication identity and rollback authorization'
  done
  local rollback_section
  rollback_section="$(sed -n '/^WEB_ROLLBACK_ALLOWED=false$/,/^fi$/p' "$demo_forced_command")"
  [[ "$rollback_section" == *'if [[ "$WEB_ROLLBACK_DISPATCH_RUN_ID" != 0 ]]; then'*'--verify-rollback-request "$WEB_ROLLBACK_DISPATCH_RUN_ID" "$DEMO_SHA" "$WEB_PUBLICATION_RUN_ID"'*'WEB_ROLLBACK_ALLOWED=true'* ]] ||
    fail 'rollback must default to denied and be enabled only after dispatch verification'
  local pin_resolver_run
  pin_resolver_run="$(demo_query '.jobs."build-demo-web".steps[] | select(.name == "Resolve the current live web publication") | .run')"
  [[ "$(demo_query '.jobs."build-demo-web".steps[] | select(.name == "Resolve the current live web publication") | .env.GITHUB_TOKEN')" == '${{ github.token }}' ]] ||
    fail 'the demo web publication lookup must use the read-only workflow token'
  grep -Fq 'resolve_web_artifact_pin.py' <<< "$pin_resolver_run" ||
    fail 'the deploy preflight must resolve the current live manifest and publication run'
  grep -Fq '"web $DEPLOY_SHA $WEB_SOURCE_SHA $WEB_ARTIFACT_DIGEST $WEB_ARCHIVE_SHA256 $rollback_dispatch_run_id" < "$WEB_ARCHIVE"' <<< "$(query '.jobs.deploy-demo.steps[] | select(.name == "Publish the verified web artifact on the demo origin") | .run')" ||
    fail 'the verified web archive must be streamed to the forced demo command'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Publish the verified web artifact on the demo origin") | .env.WEB_ROLLBACK_REQUESTED')" == '${{ github.event_name == '"'"'workflow_dispatch'"'"' && inputs.web_rollback_run_id || '"'"''"'"' }}' ]] ||
    fail 'the rollback flag must come only from explicit workflow dispatch'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Publish the verified web artifact on the demo origin") | .env.WEB_PUBLICATION_RUN_ID')" == '${{ needs.build-demo-web.outputs.publication_run_id }}' ]] ||
    fail 'rollback must be bound to the live publication selected by the build'
  grep -Fq '[[ "$GITHUB_EVENT_NAME" == workflow_dispatch && "$GITHUB_RUN_ID" =~ ^[1-9][0-9]*$ ]]' <<< "$(query '.jobs.deploy-demo.steps[] | select(.name == "Publish the verified web artifact on the demo origin") | .run')" ||
    fail 'the workflow must bind rollback to its own manual dispatch run'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Publish the verified web artifact on the demo origin") | .env.WEB_SOURCE_SHA')" == '${{ needs.build-demo-web.outputs.source_commit }}' && "$(query '.jobs.deploy-demo.steps[] | select(.name == "Publish the verified web artifact on the demo origin") | .env.WEB_ARTIFACT_DIGEST')" == '${{ needs.build-demo-web.outputs.artifact_digest }}' ]] ||
    fail 'the published web identity must come from the deploy-time build'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Publish the verified web artifact on the demo origin") | .env.DEMO_DEPLOY_USER')" == '${{ vars.DEMO_DEPLOY_USER }}' ]] ||
    fail 'the web publish command must use the configured demo login user'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Install the demo deploy key") | .env.DEMO_DEPLOY_PORT')" == '${{ vars.DEMO_DEPLOY_PORT }}' ]] ||
    fail 'the demo key step must validate the configured SSH port'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Install the demo deploy key") | .env.DEMO_DEPLOY_HOST')" == '${{ vars.DEMO_DEPLOY_HOST }}' ]] ||
    fail 'the demo key step must validate the configured SSH host'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Install the demo deploy key") | .env.DEMO_DEPLOY_USER')" == '${{ vars.DEMO_DEPLOY_USER }}' ]] ||
    fail 'the demo key step must use the configured login user'
  [[ "$(query '[.jobs.deploy-demo.steps[] | select(.run // "" | test("(^|\\s)ssh\\s")) | .env.DEMO_DEPLOY_PORT] | unique | .[0]')" == '${{ vars.DEMO_DEPLOY_PORT }}' ]] ||
    fail 'both demo SSH steps must use the configured SSH port'
  demo_ssh_runs="$(query '.jobs.deploy-demo.steps[] | select(.run // "" | test("(^|\\s)ssh\\s")) | .run')"
  grep -Fq 'ssh -T -p "$DEMO_DEPLOY_PORT"' <<< "$demo_ssh_runs" ||
    fail 'demo SSH must pass the non-default port'
  demo_port_run="$(query '.jobs.deploy-demo.steps[] | select(.name == "Install the demo deploy key") | .run')"
  grep -Fq 'DEMO_DEPLOY_PORT "$DEMO_DEPLOY_PORT"' <<< "$demo_port_run" ||
    fail 'demo SSH port must be validated by the shared deploy target validator'
  grep -Fq 'DEMO_DEPLOY_USER "$DEMO_DEPLOY_USER"' <<< "$demo_port_run" ||
    fail 'demo SSH user must be validated by the shared deploy target validator'
  query '.jobs.deploy-demo.steps[] | select(.run // "" | test("(^|\\s)ssh\\s")) | .run' |
    grep -F 'StrictHostKeyChecking=yes' >/dev/null || fail 'the demo ssh step must verify the host key'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Install the demo deploy key") | .env.DEMO_DEPLOY_SSH_KEY')" == '${{ secrets.DEMO_DEPLOY_SSH_KEY }}' ]] ||
    fail 'the demo job must use its environment-scoped deploy key'
  [[ "$(query '.jobs.deploy-demo.steps[] | select(.name == "Install the demo deploy key") | .env.DEMO_DEPLOY_KNOWN_HOSTS')" == '${{ vars.DEMO_DEPLOY_KNOWN_HOSTS }}' ]] ||
    fail 'the demo job must use its pinned known-hosts value'
  if grep -Fq 'root@' "$demo_workflow" || grep -Fq 'root@' "$demo_entrypoint_workflow" || grep -Fq 'root@' "$dev_workflow"; then
    fail 'demo and dev workflows must not hard-code root as a deploy login'
  fi

  [[ "$(demo_query '.jobs.deploy-dev.name')" == 'deploy: dev' &&
    "$(demo_query '.jobs.deploy-dev.needs | join(",")')" == 'check-server-deploy-result,check-demo-deploy-target,check-dev-deploy-target' &&
    "$(demo_query '.jobs.deploy-dev.if')" == "$expected_dev_if" &&
    "$(demo_query '.jobs.deploy-dev.environment')" == 'demo' ]] ||
    fail 'the dev deploy must be a separate sibling job using the shared target in the demo environment'
  [[ "$(demo_query '.jobs.deploy-dev.permissions | to_entries | sort_by(.key) | map(.key + "=" + .value) | join(",")')" == 'actions=read,contents=read' ]] ||
    fail 'the dev deploy must use read-only repository and artifact permissions'
  [[ "$(demo_query '.jobs.deploy-dev.steps[] | select(.id == "target") | .env.DEV_DEPLOY_HOST')" == '${{ vars.DEV_DEPLOY_HOST }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.id == "target") | .env.DEV_DEPLOY_PORT')" == '${{ vars.DEV_DEPLOY_PORT }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.id == "target") | .env.DEV_DEPLOY_KNOWN_HOSTS')" == '${{ vars.DEV_DEPLOY_KNOWN_HOSTS }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.id == "target") | .env.DEV_DEPLOY_USER')" == '${{ vars.DEV_DEPLOY_USER }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.id == "target") | .env.TEAGRAM_DEV_TAILNET_ENABLED')" == '${{ vars.TEAGRAM_DEV_TAILNET_ENABLED }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.id == "target") | .run')" == *'tailnet_enabled=$tailnet_enabled'* ]] ||
    fail 'the dev job must validate the tailnet opt-in alongside its target variables'
  [[ "$(demo_query '.jobs.deploy-dev.steps[] | select(.name == "Deploy the tested server commit to dev") | .env.DEPLOY_SHA')" == '${{ needs.check-demo-deploy-target.outputs.sha }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.name == "Deploy the tested server commit to dev") | .env.DEPLOY_IMAGE_DIGEST')" == '${{ needs.check-demo-deploy-target.outputs.digest }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.name == "Deploy the tested server commit to dev") | .env.TEAGRAM_DEV_TAILNET_ENABLED')" == '${{ steps.target.outputs.tailnet_enabled }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.name == "Deploy the tested server commit to dev") | .env.DEV_DEPLOY_USER')" == '${{ vars.DEV_DEPLOY_USER }}' ]] ||
    fail 'the dev job must deploy the same tested commit and image digest as demo'
  demo_dev_run="$(demo_query '.jobs.deploy-dev.steps[] | select(.name == "Deploy the tested server commit to dev") | .run')"
  if ! grep -Fq '"$DEV_DEPLOY_USER@$DEV_DEPLOY_HOST" "$remote_command" </dev/null' <<< "$demo_dev_run" ||
    ! grep -Fq 'if [[ "$TEAGRAM_DEV_TAILNET_ENABLED" == true ]]; then' <<< "$demo_dev_run" ||
    ! grep -Fq 'dev_ssh "$DEPLOY_SHA $DEPLOY_IMAGE_DIGEST true"' <<< "$demo_dev_run" ||
    ! grep -Fq 'grep -Fxq "$legacy_rejection" "$ssh_stderr"' <<< "$demo_dev_run"; then
    fail 'the dev job must try the tailnet opt-in first and bootstrap only after the old wrapper rejects it'
  fi
  (
    transition_tmp=$(mktemp -d)
    trap 'rm -rf -- "$transition_tmp"' EXIT
    mkdir -p "$transition_tmp/bin" "$transition_tmp/ssh-dev"
    cat > "$transition_tmp/bin/ssh" <<'SSH'
#!/usr/bin/env bash
set -Eeuo pipefail
remote_command="${!#}"
read -r -a remote_args <<< "$remote_command"
call_number=0
if [[ -f "$DEV_TEST_SSH_CALLS" ]]; then
  mapfile -t previous_calls < "$DEV_TEST_SSH_CALLS"
  call_number=${#previous_calls[@]}
fi
call_number=$((call_number + 1))
printf '%s\n' "$remote_command" >> "$DEV_TEST_SSH_CALLS"
[[ "${remote_args[0]:-}" == "$DEPLOY_SHA" && "${remote_args[1]:-}" == "$DEPLOY_IMAGE_DIGEST" ]] || {
  printf 'dev deploy sent invalid release coordinates: %s\n' "$remote_command" >&2
  exit 1
}
if [[ "$DEV_TEST_WRAPPER_MODE" == legacy && "$call_number" == 1 && "${#remote_args[@]}" == 3 ]]; then
  printf '%s\n' 'demo deploy key accepts server/web releases or a reviewed qa-invite operation' >&2
  exit 255
fi
case "$TEAGRAM_DEV_TAILNET_ENABLED:${DEV_TEST_WRAPPER_MODE}:${#remote_args[@]}:${remote_args[2]:-}" in
  false:*:2:)
    ;;
  true:modern:3:true|true:legacy:2:|true:legacy:3:true)
    ;;
  true:unrelated:3:true)
    printf 'Connection reset by peer\n' >&2
    exit 255
    ;;
  *)
    printf 'dev deploy sent an unexpected command for %s mode: %s\n' "$DEV_TEST_WRAPPER_MODE" "$remote_command" >&2
    exit 1
    ;;
esac
SSH
    chmod 0755 "$transition_tmp/bin/ssh"
    printf '%s\n' "$demo_dev_run" > "$transition_tmp/deploy.sh"
    local tailnet_enabled wrapper_mode expected_calls
    for wrapper_mode in modern legacy unrelated; do
      for tailnet_enabled in false true; do
        : > "$transition_tmp/ssh-calls"
        # shellcheck disable=SC2031 # PATH is deliberately limited to the generated workflow process.
        if RUNNER_TEMP="$transition_tmp" \
          DEPLOY_SHA=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa \
          DEPLOY_IMAGE_DIGEST=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb \
          TEAGRAM_DEV_TAILNET_ENABLED="$tailnet_enabled" \
          DEV_DEPLOY_HOST=dev.example.test DEV_DEPLOY_PORT=2222 DEV_DEPLOY_USER=deploy \
          DEV_TEST_WRAPPER_MODE="$wrapper_mode" DEV_TEST_SSH_CALLS="$transition_tmp/ssh-calls" \
          PATH="$transition_tmp/bin:$PATH" bash "$transition_tmp/deploy.sh"; then
          deploy_status=0
        else
          deploy_status=$?
        fi
        mapfile -t transition_calls < "$transition_tmp/ssh-calls"
        expected_calls=1
        if [[ "$tailnet_enabled" == true && "$wrapper_mode" == legacy ]]; then
          expected_calls=3
        fi
        if [[ "$tailnet_enabled" == true && "$wrapper_mode" == unrelated ]]; then
          [[ "$deploy_status" != 0 && "${#transition_calls[@]}" == 1 &&
            "${transition_calls[0]}" == 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb true' ]] ||
            fail 'the dev workflow must stop on an unrelated opt-in SSH failure without bootstrapping'
          continue
        fi
        [[ "$deploy_status" == 0 && "${#transition_calls[@]}" == "$expected_calls" ]] ||
          fail 'the dev workflow must complete the expected wrapper transition'
        if [[ "$tailnet_enabled" == true ]]; then
          [[ "${transition_calls[0]}" == 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb true' ]] ||
            fail 'the dev workflow must attempt tailnet opt-in before any bootstrap deploy'
          if [[ "$wrapper_mode" == legacy ]]; then
            [[ "${transition_calls[1]}" == 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' &&
              "${transition_calls[2]}" == 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb true' ]] ||
              fail 'the dev workflow must bootstrap and retry opt-in after an old-wrapper rejection'
          fi
        else
          [[ "${transition_calls[0]}" == 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb' ]] ||
            fail 'the dev workflow must preserve the two-argument command when tailnet is disabled'
        fi
      done
    done
  )
  [[ "$(demo_query '.jobs.deploy-dev.steps[] | select(.name == "Join the tailnet") | .if')" == '${{ steps.target.outputs.enabled == '\''true'\'' }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.name == "Join the tailnet") | .with.ping')" == '${{ vars.DEV_DEPLOY_HOST }}' ]] ||
    fail 'the dev job must connect only after target validation and ping its configured host'
  [[ "$(demo_query '.jobs.deploy-dev.steps[] | select(.id == "target") | .env.DEMO_DEPLOY_SSH_KEY')" == '${{ secrets.DEMO_DEPLOY_SSH_KEY }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.id == "target") | .env.TS_OAUTH_CLIENT_ID')" == '${{ secrets.TS_OAUTH_CLIENT_ID }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.id == "target") | .env.TS_OAUTH_SECRET')" == '${{ secrets.TS_OAUTH_SECRET }}' ]] ||
    fail 'the dev deploy must check its shared SSH key and tailnet credentials before connecting'
  [[ "$(demo_query '.jobs.deploy-dev.steps[] | select(.name == "Install the dev deploy key") | .env.DEMO_DEPLOY_SSH_KEY')" == '${{ secrets.DEMO_DEPLOY_SSH_KEY }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.name == "Install the dev deploy key") | .env.DEV_DEPLOY_KNOWN_HOSTS')" == '${{ vars.DEV_DEPLOY_KNOWN_HOSTS }}' ]] ||
    fail 'the dev deploy must install the shared key with its pinned host key'
  dev_target_index="$(demo_query '.jobs.deploy-dev.steps | map(.name) | to_entries | .[] | select(.value == "Validate the dev deployment target") | .key')"
  dev_tailnet_index="$(demo_query '.jobs.deploy-dev.steps | map(.name) | to_entries | .[] | select(.value == "Join the tailnet") | .key')"
  [[ -n "$dev_target_index" && -n "$dev_tailnet_index" && "$dev_target_index" -lt "$dev_tailnet_index" ]] ||
    fail 'dev target variables must be validated before connecting to the tailnet'
  [[ "$(demo_query '.jobs.deploy-dev.if')" == *"needs.check-dev-deploy-target.outputs.configured == 'true'"* ]] ||
    fail 'the deploy-dev job must be skipped when its target is unset'
  [[ "$(demo_query '.jobs.deploy-dev.steps[] | select(.id == "target") | .run')" == *'.github/scripts/validate-deploy-target.sh'* ]] ||
    fail 'a configured dev target must use the shared deploy target validator'
  [[ "$(demo_query '.jobs.deploy-dev.steps[] | select(.name == "Install the dev deploy key") | .if')" == '${{ steps.target.outputs.enabled == '\''true'\'' }}' &&
    "$(demo_query '.jobs.deploy-dev.steps[] | select(.name == "Deploy the tested server commit to dev") | .if')" == '${{ steps.target.outputs.enabled == '\''true'\'' }}' ]] ||
    fail 'an unset dev host must skip key installation and deployment'
  ! grep -Fq 'deploy-dev' < <(demo_query '.jobs.deploy-demo.needs[]') ||
    fail 'the public demo deploy must not depend on the independent dev deploy'
  ! grep -Fq 'deploy-demo' < <(demo_query '.jobs.deploy-dev.needs[]') ||
    fail 'the dev deploy must not depend on the independent public demo deploy'
  [[ "$(query '[.jobs[].steps[].run // "" | select(test("\\$\\{\\{"))] | length')" == 0 ]] ||
    fail 'run blocks must not interpolate ${{ }}; pass values through env'
  [[ "$(demo_query '[.jobs[].steps[].run // "" | select(test("\\$\\{\\{"))] | length')" == 0 ]] ||
    fail 'demo run blocks must not interpolate ${{ }}; pass values through env'
  [[ "$(dev_query '[.jobs[].steps[].run // "" | select(test("\\$\\{\\{"))] | length')" == 0 ]] ||
    fail 'dev run blocks must not interpolate ${{ }}; pass values through env'

  local uses
  while IFS= read -r uses; do
    [[ -n "$uses" ]] || continue
    [[ "$uses" =~ ^[^@]+@[0-9a-f]{40}$ ]] || fail "action not pinned to a commit SHA: $uses"
  done < <(query '.jobs[].steps[].uses // ""')
  while IFS= read -r uses; do
    [[ -n "$uses" ]] || continue
    [[ "$uses" =~ ^[^@]+@[0-9a-f]{40}$ ]] || fail "action not pinned to a commit SHA: $uses"
  done < <(demo_query '.jobs[].steps[].uses // ""')
  while IFS= read -r uses; do
    [[ -n "$uses" ]] || continue
    [[ "$uses" =~ ^[^@]+@[0-9a-f]{40}$ ]] || fail "action not pinned to a commit SHA: $uses"
  done < <(demo_entry_query '.jobs[].steps[].uses // ""')
  while IFS= read -r uses; do
    [[ -n "$uses" ]] || continue
    [[ "$uses" =~ ^[^@]+@[0-9a-f]{40}$ ]] || fail "action not pinned to a commit SHA: $uses"
  done < <(dev_query '.jobs[].steps[].uses // ""')
  check_demo_image_digest_download
}

check_contract() {
  check_server_deploy_contract
  check_qa_invite_contract
  check_demo_contract
}

# Each mutation breaks one rule; the contract must reject all of them.
self_test() {
  local tmp mutation
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' RETURN
  local mutations=(
    'del(.jobs."check-deploy-gate")'
    '.jobs."check-deploy-gate".if = "always()"'
    '.jobs."check-deploy-gate"."continue-on-error" = true'
    '(.jobs."check-deploy-gate".steps[] | select(.name == "Report the disabled production deploy") | ."continue-on-error") = true'
    '(.jobs."check-deploy-gate".steps[] | select(.name == "Report the disabled production deploy") | .if) = "${{ false }}"'
    '(.jobs."check-deploy-gate".steps[] | select(.name == "Report the disabled production deploy") | .run) |= sub("::error::"; "::notice::")'
    '(.jobs."check-deploy-gate".steps[] | select(.name == "Report the disabled production deploy") | .run) |= sub("GITHUB_STEP_SUMMARY"; "WRONG_SUMMARY")'
    '(.jobs."check-deploy-gate".steps[] | select(.name == "Report the disabled production deploy") | .run) |= sub("exit 1"; "exit 0")'
    '.on.pull_request = {}'
    '.on.pull_request_target = {}'
    '.on.push = {"branches": ["main"]}'
    '.on.workflow_dispatch.inputs.issue.required = true'
    '.on.workflow_dispatch.inputs.extra = .on.workflow_dispatch.inputs.issue'
    'del(."run-name")'
    'del(.on.workflow_run.branches)'
    '.on.workflow_run.branches = ["main", "dev"]'
    '.jobs."deploy-server".if = "${{ github.event.workflow_run.event == '"'push'"' }}"'
    '.jobs."deploy-server".if = "${{ github.event.workflow_run.conclusion == '"'success'"' }}"'
    'del(.jobs."deploy-server".if)'
    'del(.jobs."deploy-server".environment)'
    'del(.concurrency)'
    '.concurrency.group = "deploy"'
    '.concurrency."cancel-in-progress" = true'
    '.concurrency.queue = "single"'
    'del(.concurrency.queue)'
    '(.jobs."deploy-server".steps[] | select(.name == "Check out the tested source") | .with.ref) = "main"'
    '(.jobs."deploy-server".steps[] | select(.name == "Check out the tested source") | .with."persist-credentials") = true'
    '(.jobs."deploy-server".steps[] | select(.name == "Upload the demo deployment target") | .with.name) = "wrong-target"'
    '(.jobs."deploy-server".steps[] | select(.id == "digest-artifact") | .run) |= sub("k8s-image-digests-\\$DEPLOY_SHA"; "latest")'
    '(.jobs."deploy-server".steps[] | select(.name == "Verify build provenance for every production image") | .run) |= sub("refs/heads/main"; "refs/heads/dev")'
    '(.jobs."deploy-server".steps[] | select(.name == "Install the restricted cluster kubeconfig") | .env.KUBECONFIG_CONTENT) = "${{ secrets.ADMIN_KUBECONFIG }}"'
    '(.jobs."deploy-server".steps[] | select(.name == "Remove the restricted cluster kubeconfig") | .if) = "${{ success() }}"'
    '.permissions.contents = "write"'
    'del(.jobs."deploy-server".permissions.actions)'
    'del(.jobs."deploy-server".permissions.attestations)'
    '(.jobs."deploy-server".permissions.attestations) = "write"'
    '(.jobs."deploy-server".steps[] | select(.id == "target") | .run) |= sub("== workflow_run"; "== disabled")'
    '(.jobs."deploy-server".steps[] | select(.id == "target") | .run) |= sub("comparison\" == ahead"; "comparison\" == behind")'
    '(.jobs."deploy-server".steps[] | select(.id == "target") | .run) |= sub("compare/\$sha...\$latest"; "compare/$latest...$sha")'
    '(.jobs."deploy-server".steps[] | select(.id == "target") | .run) |= sub("comparison\" == identical"; "comparison\" == diverged")'
    '(.jobs."deploy-server".steps[] | select(.id == "target") | .env.RUN_HEAD_SHA) = "${{ github.sha }}"'
    '(.jobs."deploy-server".steps[] | select(.id == "target") | .run) |= sub("event=push&"; "")'
    '(.jobs."deploy-server".steps[] | select(.id == "target") | .run) |= sub("deploying \$sha"; "deploying ${{ github.sha }}")'
    '(.jobs."deploy-server".steps[] | select(.name == "Validate the production release manifest") | .run) |= sub("--dry-run=server"; "--dry-run=client")'
    'del(.jobs."deploy-server".steps[] | select(.name == "Take and verify a pre-deploy PostgreSQL backup"))'
    '(.jobs."deploy-server".steps[] | select(.name == "Deploy, wait for workloads, and smoke the tested release") | .run) = "true"'
  )
  for mutation in "${mutations[@]}"; do
    yq "$mutation" "$workflow" > "$tmp/deploy.yml"
    if DEPLOY_WORKFLOW="$tmp/deploy.yml" CONTRACT_ONLY_TARGET=deploy "$0" --contract-only 2>/dev/null; then
      printf 'contract accepted a broken workflow: %s\n' "$mutation" >&2
      exit 1
    fi
  done

  local qa_mutations=(
    '(.jobs.qa-invite.steps[] | select(.name == "Validate operation and deployment settings") | .env.QA_INVITE_DEPLOY_HOST) = "${{ vars.DEMO_DEPLOY_HOST }}"'
    'del(.jobs.qa-invite.steps[] | select(.name == "Validate operation and deployment settings").env.QA_INVITE_DEPLOY_USER)'
    '(.jobs.qa-invite.steps[] | select(.name == "Create an operator account and store its credential on QA") | .run) |= sub("QA_INVITE_DEPLOY_USER"; "root")'
    '(.jobs.qa-invite.steps[] | select(.name == "Run the reviewed QA invite operation") | .run) |= sub("QA_INVITE_DEPLOY_USER"; "root")'
    '(.jobs.qa-invite.steps[] | select(.name == "Create an operator account and store its credential on QA") | .run) |= sub("QA_INVITE_DEPLOY_PORT"; "QA_ACCOUNTS_PORT")'
    '(.jobs.qa-invite.steps[] | select(.name == "Run the reviewed QA invite operation") | .run) |= sub("QA_INVITE_DEPLOY_PORT"; "QA_ACCOUNTS_PORT")'
    '(.jobs.qa-invite.steps[] | select(.name == "Create an operator account and store its credential on QA") | .run) |= sub("QA_INVITE_DEPLOY_HOST"; "QA_ACCOUNTS_HOST")'
    '(.jobs.qa-invite.steps[] | select(.name == "Run the reviewed QA invite operation") | .run) |= sub("QA_INVITE_DEPLOY_HOST"; "QA_ACCOUNTS_HOST")'
    '(.jobs.qa-invite.steps[] | select(.name == "Create an operator account and store its credential on QA") | .run) |= sub("demo_known_hosts"; "qa_known_hosts")'
    '(.jobs.qa-invite.steps[] | select(.name == "Run the reviewed QA invite operation") | .run) |= sub("demo_known_hosts"; "qa_known_hosts")'
  )
  for mutation in "${qa_mutations[@]}"; do
    yq "$mutation" "$qa_workflow" > "$tmp/deploy-qa-invite.yml"
    if QA_INVITE_DEPLOY_WORKFLOW="$tmp/deploy-qa-invite.yml" CONTRACT_ONLY_TARGET=qa "$0" --contract-only 2>/dev/null; then
      printf 'contract accepted a broken QA invite workflow: %s\n' "$mutation" >&2
      exit 1
    fi
  done

  local demo_mutations=(
    '.concurrency.group = "deploy-teagram-demo-target"'
    '.on.workflow_call.inputs.web_rollback_run_id.default = "123"'
    '.jobs."build-demo-web".concurrency.group = "deploy-teagram-demo-target"'
    '.jobs."deploy-demo".concurrency.group = "deploy-teagram-demo-target"'
    'del(.jobs."check-server-deploy-result")'
    '(.jobs."check-server-deploy-result".steps[] | select(.id == "verify") | .run) |= sub("deploy: server"; "wrong deploy job")'
    'del(.jobs."check-demo-deploy-target")'
    '(.jobs."check-demo-deploy-target".needs) = []'
    '.jobs."build-demo-web".needs = ["check-server-deploy-result"]'
    '.jobs."build-demo-web".if = "${{ always() }}"'
    '.jobs."deploy-demo".needs = ["check-server-deploy-result", "build-demo-web"]'
    '.jobs."deploy-demo".if = "${{ always() }}"'
    '.jobs."deploy-demo"."continue-on-error" = true'
    '(.jobs."deploy-demo".steps[] | select(.name == "Publish the verified web artifact on the demo origin") | .env.WEB_ROLLBACK_REQUESTED) = "true"'
    'del(.jobs."deploy-demo".steps[] | select(.name == "Fail after server deploy when web build failed"))'
    '(.jobs."deploy-demo".steps[] | select(.id == "web-gate") | .env.DEMO_WEB_BUILD_RESULT) = "success"'
    '.jobs."build-demo-web".environment = "demo"'
    '.jobs."build-demo-web".env.TOKEN = "${{ secrets.DEMO_DEPLOY_SSH_KEY }}"'
    '.jobs."build-demo-web".permissions.contents = "write"'
    '(.jobs."build-demo-web".steps[] | select(.name == "Check out the resolved web source") | .with.ref) = "master"'
    '(.jobs."deploy-demo".steps[] | select(.id == "demo-web-artifact") | .run) |= sub("GITHUB_RUN_ID"; "CI_RUN_ID")'
    '.jobs."deploy-demo".steps[0].run = "echo enabled=true"'
    '(.jobs."deploy-demo".steps[] | select(.name == "Publish the verified web artifact on the demo origin") | .if) = "${{ always() }}"'
    '(.jobs."deploy-demo".steps[] | select(.name == "Deploy the tested server commit to demo") | .if) = "${{ always() }}"'
    '.jobs."deploy-demo".if = "${{ github.event_name == '"'"'workflow_dispatch'"'"' }}"'
    '.jobs."deploy-demo".steps[0].env.TEAGRAM_DEMO_DEPLOY_ENABLED = "true"'
    'del(.jobs."deploy-demo".steps[] | select(.id == "web-gate").env.DEMO_WEB_BUILD_RESULT)'
    'del(.jobs."deploy-demo".steps[0].env.TS_OAUTH_CLIENT_ID)'
    'del(.jobs."deploy-demo".steps[0].env.TS_OAUTH_SECRET)'
    '(.jobs."deploy-demo".steps[0].run) |= sub("TS_OAUTH_CLIENT_ID"; "WRONG_OAUTH_CLIENT_ID")'
    '(.jobs."deploy-demo".steps[0].run) |= sub("Tailscale OAuth credentials are missing"; "credentials missing")'
    '(.jobs."deploy-demo".steps[] | select(.id == "web-gate").run) |= sub("DEMO_WEB_BUILD_RESULT"; "WRONG_WEB_BUILD_RESULT")'
    '.jobs."deploy-demo".environment = "production"'
    '(.jobs."deploy-demo".steps[] | select(.name == "Install the demo deploy key") | .env.DEMO_DEPLOY_SSH_KEY) = "${{ secrets.DEPLOY_SSH_KEY }}"'
    '(.jobs."deploy-demo".steps[] | select(.name == "Install the demo deploy key") | .env.DEMO_DEPLOY_PORT) = "${{ vars.WRONG_PORT }}"'
    '(.jobs."deploy-demo".steps[] | select(.name == "Install the demo deploy key") | .env.DEMO_DEPLOY_USER) = "${{ vars.WRONG_USER }}"'
    '(.jobs."deploy-demo".steps[] | select(.run // "" | test("(^|\\s)ssh\\s")) | .run) |= sub("StrictHostKeyChecking=yes"; "StrictHostKeyChecking=no")'
    '(.jobs."deploy-demo".steps[] | select(.run // "" | test("(^|\\s)ssh\\s")) | .run) |= sub("ssh -T -p"; "ssh -T")'
    '(.jobs."deploy-demo".steps[] | select(.run // "" | test("(^|\\s)ssh\\s")) | .env.DEPLOY_SHA) = "${{ github.sha }}"'
  )
  for mutation in "${demo_mutations[@]}"; do
    yq "$mutation" "$demo_workflow" > "$tmp/deploy-demo.yml"
    if DEMO_DEPLOY_WORKFLOW="$tmp/deploy-demo.yml" CONTRACT_ONLY_TARGET=demo "$0" --contract-only 2>/dev/null; then
      printf 'contract accepted a broken demo workflow: %s\n' "$mutation" >&2
      exit 1
    fi
  done

  local demo_entry_mutations=(
    '.concurrency.group = "deploy-teagram-demo-target"'
    'del(.jobs."deploy-demo".concurrency)'
    '.jobs."deploy-demo".concurrency.group = "deploy-teagram-dev-target"'
    '.jobs."deploy-demo".concurrency.queue = "single"'
    '.jobs."deploy-demo".concurrency."cancel-in-progress" = true'
    '.jobs."deploy-demo".needs = ["check-demo-deploy-target"]'
    '.jobs."deploy-demo".if = "${{ always() }}"'
    '.jobs."deploy-demo".uses = "./.github/workflows/deploy-demo.yml"'
    'del(.jobs."deploy-demo")'
    'del(.jobs."deploy-dev")'
    '.jobs."deploy-dev".concurrency.group = "deploy-teagram-demo-target"'
    'del(.jobs."deploy-dev".concurrency)'
    '.jobs."deploy-dev".concurrency.queue = "single"'
    '.jobs."deploy-dev".concurrency."cancel-in-progress" = true'
    '.jobs."deploy-dev".uses = "./.github/workflows/deploy-demo-target.yml"'
    '.jobs."deploy-dev".needs = ["check-demo-deploy-target"]'
    '.jobs."deploy-dev".needs += ["deploy-demo"]'
    '.on.workflow_dispatch.inputs.issue.required = false'
    '.on.workflow_dispatch.inputs.web_rollback_run_id.default = "123"'
    'del(.on.workflow_run.branches)'
    '.permissions.contents = "write"'
  )
  for mutation in "${demo_entry_mutations[@]}"; do
    yq "$mutation" "$demo_entrypoint_workflow" > "$tmp/deploy-demo-entry.yml"
    if DEMO_ENTRYPOINT_WORKFLOW="$tmp/deploy-demo-entry.yml" CONTRACT_ONLY_TARGET=demo "$0" --contract-only 2>/dev/null; then
      printf 'contract accepted a broken demo queue caller: %s\n' "$mutation" >&2
      exit 1
    fi
  done

  local dev_mutations=(
    'del(.jobs."check-demo-deploy-target")'
    'del(.jobs."check-dev-deploy-target")'
    'del(.jobs."deploy-dev")'
    '.jobs."check-demo-deploy-target".needs = "check-dev-deploy-target"'
    '.jobs."check-dev-deploy-target".needs = ["check-server-deploy-result", "check-demo-deploy-target"]'
    '.jobs."check-demo-deploy-target".if = "${{ always() }}"'
    '.jobs."deploy-dev".needs = ["check-server-deploy-result", "check-dev-deploy-target"]'
    '.jobs."deploy-dev".concurrency.group = "deploy-teagram-dev-target"'
    '(.jobs."deploy-dev".steps[] | select(.name == "Deploy the tested server commit to dev") | .env.DEPLOY_SHA) = "${{ github.sha }}"'
  )
  for mutation in "${dev_mutations[@]}"; do
    yq "$mutation" "$dev_workflow" > "$tmp/deploy-dev-target.yml"
    if DEV_DEPLOY_WORKFLOW="$tmp/deploy-dev-target.yml" CONTRACT_ONLY_TARGET=demo "$0" --contract-only 2>/dev/null; then
      printf 'contract accepted a broken queued dev target workflow: %s\n' "$mutation" >&2
      exit 1
    fi
  done

  local ci_mutations=(
    'del(.on.merge_group)'
    '.on.merge_group.types = ["workflow_dispatch"]'
    '.on.push.branches = ["main", "release"]'
    '.concurrency.group = "CI-run"'
    '.concurrency."cancel-in-progress" = false'
    'del(.jobs."check-k8s-manifests".steps[] | select(.name == "Test QA bot rollout guard with pinned kubectl"))'
    '.jobs."publish-demo-image".if = "${{ success() }}"'
    '.jobs."publish-demo-image".needs = ["lint-go"]'
    'del(.jobs."publish-demo-image".environment)'
    '.jobs."publish-demo-image".permissions.packages = "read"'
    '(.jobs."test-alpha-bootstrap".steps[] | select(.name == "Run alpha bootstrap apply fixture in a private root namespace") | .run) |= sub("exit"; "echo")'
    '(.jobs."publish-demo-image".steps[] | select(.name == "Build the tested demo image before joining the tailnet") | .with.tags) = "ghcr.io/teagramhq/teagram-server-demo:latest"'
    '(.jobs."publish-demo-image".steps[] | select(.name == "Build the tested demo image before joining the tailnet") | .with.push) = true'
    '(.jobs."publish-demo-image".steps[] | select(.name == "Build the tested demo image before joining the tailnet") | .with.network) = "host"'
    '(.jobs."publish-demo-image".steps[] | select(.name == "Build the tested demo image before joining the tailnet") | .with.allow) = ["network.host"]'
    '(.jobs."publish-demo-image".steps[] | select(.name == "Push the tested demo image") | .run) = "echo skipped"'
  )
  for mutation in "${ci_mutations[@]}"; do
    yq "$mutation" "$ci_workflow" > "$tmp/ci.yml"
    if CI_WORKFLOW="$tmp/ci.yml" CONTRACT_ONLY_TARGET=ci "$0" --contract-only 2>/dev/null; then
      printf 'contract accepted a broken CI workflow: %s\n' "$mutation" >&2
      exit 1
    fi
  done
}

run_contract_target() {
  case "${CONTRACT_ONLY_TARGET:-all}" in
    all)
      check_contract
      check_ci_contract
      ;;
    deploy) check_server_deploy_contract ;;
    qa) check_qa_invite_contract ;;
    demo) check_demo_contract ;;
    ci) check_ci_contract ;;
    *) fail "unknown contract target: $CONTRACT_ONLY_TARGET" ;;
  esac
}

if [[ "${1:-}" == '--contract-only' ]]; then
  run_contract_target
  exit 0
fi

check_contract
check_ci_contract
if [[ "${1:-}" != '--contract-only' ]]; then
  check_backup_diagnostics
  python3 deploy/teagram-demo/test-deploy-web-artifact.py
  check_demo_credential_gate
  check_demo_manual_request
  check_demo_deploy_result
  check_demo_deploy_target_download
  check_deploy_target_validator
  self_test
  printf 'deploy workflow contract holds\n'
fi
