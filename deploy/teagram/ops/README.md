# Teagram ops scripts

Retired production reference: the SSH and Compose operations runner documented
below is no longer the production operations path. Current production runs on
k3s; see the [deployment guide](../../k8s/README.md). Treat all commands and
procedures here as historical, not instructions for the live production stack.

The ops scripts execute as root in `/tmp` through the `teagram-ops`
forced-command menu. Its `run` verb accepts only these eleven operation names:
`target-failure-report`, `rollout-evidence`, `invite-web-signup-url`,
`start-server`, `encrypt-media`, `cleanup-media`, `backup-media-key`,
`attest-blob-mode-reports`, `bot-api-qa-bot`, `quarantine-unaccounted-media`,
and `qa-password-timestamps`. The operation-name allowlist is checked before
the dispatcher performs any Git lookup. A retired name such as `bot-api-qa`
or `apply-user-invite-quota` is rejected with exit 64 even when the requested
older `main` commit still contains its script; historical presence cannot
restore root access through the runner. Only after a name passes that check
does the dispatcher fetch `origin/main`, verify commit ancestry, and require
the matching script blob at that commit. The allowlist lives in
`teagram-ops.sh`; tests cover retired names at an older `main` SHA. Keep every
operation narrowly scoped to its named purpose. Validate arguments before
using them, fail closed, and never put secrets in arguments, logs, or output.

## QA account state and password timestamps

`qa-password-timestamps` is a no-argument, read-only query for the fixed
`qa`, `qa2`, `test1`, and `test2` handles. It checks the running server and
Postgres container identities and the expected Compose file set before
querying user, username, and password-row state. Each tab-separated output row
contains the handle, user-row state, username-row state, whether that row
points to a user, the username timestamp, and the password row's UTC
`updated_at`. After those four rows, a second result lists every
`login_mode = 'username'` user with no user-owned `usernames` row. It contains
only the user ID, account creation time, password-row presence, and password
row `updated_at`; `NOT_APPLICABLE` means there is no password row. This list is
not handle-keyed and cannot by itself attribute an orphan to one of the four
handles.

`UNRESOLVED_BY_HANDLE` means neither the username row nor `users.username`
currently identifies a user row for that handle; check the second result for
username-mode user rows without a user-owned username mapping. The
`usernames` schema stores no row timestamp, so the timestamp field is
`NOT_STORED`. A password timestamp is `NULL` when the associated user has no
password row, `UNKNOWN` when no unique user row can be identified, and
`AMBIGUOUS` when multiple rows match. The operation never selects or prints
names, phone numbers, salts, verifiers, or password values.

### Threat model

The protected data is the existence and current owner of these four QA handles
and their password-row update times, plus the IDs, creation times, and password
row state/timestamps of all username-mode users without a user-owned username
row. The invoker controls the SSH menu request, but the forced-command
dispatcher accepts only an allowlisted operation from a full commit SHA on
`origin/main`, builds the script path itself, and `qa-password-timestamps`
accepts no arguments. Any agent runtime holding the `teagram-ops` SSH key can
invoke this read; key custody, the dispatcher, and reviewed `main` are trusted.
A stolen key or malicious reviewed script could expose this account metadata,
while the operation cannot change account rows or read names, phone numbers, or
credential material.

The script verifies the existing server and Postgres containers and Compose
selection, runs two fixed `SELECT`s, validates the four handle rows and every
orphan row, and stores no result. Query output and Postgres diagnostics are
returned to the caller's terminal. If reported, keep the metadata in the issue
that requested it and include no credential material; do not copy raw output
into CI logs, PR text, repository files, or general logs. Issue readers can see
the account existence, ownership, creation times, and password-row state/timing
described above. Because the operation remains allowlisted after merge, this
is a standing disclosure risk for every authorized key holder; remove the
operation from the dispatcher and allowlist when it is no longer needed.

Run it from its merged `main` commit:

```sh
ssh teagram-ops run <reviewed-main-sha> qa-password-timestamps
```

## Bot API QA relays

The optional `bot-api-qa` Compose profile uses two pinned TCP relays. The host
publishes the ingress relay on `127.0.0.1:2447` on a dedicated bridge network.
Only the two relays mount the private socket volume; the inner relay shares
teagramd's network namespace and forwards that socket to the Bot API listener
on `127.0.0.1:2447`.

`bot-api-qa.sh` is a sourced recovery helper used by `start-server.sh`,
`encrypt-media.sh` and `cleanup-media.sh`. In optional mode it leaves the
relays absent when the listener is unset. When enabled, it recreates the inner
relay in teagramd's current network namespace and verifies both relay health
checks. The former `bot-api-qa` remote operation has been retired; the helper
does not change the server environment or configure Tailscale Serve.

The relay configuration fixture checks Compose isolation, and the recovery
fixture covers the optional restore path. A wrong relay configuration can make
the QA endpoint unreachable or permit peer-address forgery. The relays expose
Docker health status and bounded connection logs for diagnosis.

## Bot API QA test bot

`bot-api-qa-bot` manages only the fixed `teagram_qa_test_bot` account. Its
`create` is idempotent and returns `state=exists` without issuing a token when
the bot already exists. `rotate` issues a new token, `revoke` is an idempotent
no-op after revocation, and `status` prints only the bot id, username and token
state. Every mode checks that the pinned username still belongs to the expected
bot account and refuses a channel, human account or mismatched bot.
Every mode holds the host's shared `/tmp/teagram-deploy.lock` across lookup,
mutation, verification and cleanup so bot operations cannot race each other or
a server rollout.

The Linux QA host keeps its age identity at `~/.config/age/keys.txt` with mode
0600 and stores the encrypted bot token at
`~/.config/teagram/qa-bot-api-token.age` with mode 0600. The operation pins the
public age recipient. For `create` on an absent bot or `rotate`, stdout contains
one metadata line followed by the age armor; pipe only the armor to that QA
secret path. The plaintext token is captured only in memory, passed to
`teagramd bot encrypt` through stdin, and encrypted before the operation prints
anything. If encryption or output verification fails, the just-issued token is
revoked. Never put the command's output in CI logs, a comment, or a file outside
the encrypted QA path.

`probe` makes 24 bounded `getMe` requests to the host's own tailnet IPv4 address
using a fabricated invalid token for the QA bot id. It prints only HTTP status
codes and succeeds only if one request reaches 429. The request URL travels to
curl through `--config -`; it is not placed in the process arguments. This
checks the host peer's auth bucket without rotating the active QA token. The QA
host performs the real-token `getMe` check from the encrypted file. Revoke the
QA bot after MAIN-3411 passes unless this issue records a standing test need.

## Threat model

Assets at risk include the host filesystem and root-owned evidence,
`/opt/teagram` configuration and secrets, the Docker daemon, and persistent
service data. The caller supplies `SSH_ORIGINAL_COMMAND`; `run` executes a
selected Git blob as root. An ancestor SHA from `origin/main` proves reviewed
lineage, but does not authorize every path present in that historical tree.
The host, Git origin,
protected `main`, review process, and custody of the forced-command key are
trusted. This command menu is not a sandbox.

The main threat is a caller using the privileged key to select an unintended
operation or arguments, or a bug in a root operation exposing secrets or
changing the host. A compromised key or maliciously merged operation can
therefore become host-root execution. The dispatcher limits `run` to the thirteen
current operation names before fetching Git data, verifies the full SHA is on
`origin/main`, constructs the script path itself, and does not evaluate a
caller-provided shell command. The evidence operations validate their inputs
and emit bounded, sanitized output. `invite-web-signup-url` accepts only the
documented no-argument apply, `--check`, and `--rollback` modes; check is
read-only, and apply or rollback changes only its public URL assignment and the
matching rollout-environment digest record. It verifies the current record,
refuses unrelated or desktop URL changes, and stages the update under the
deployment lock. Dispatcher tests check every shipped operation at the `git
show` boundary, cover all three invite URL modes, and refuse attempts to select
deleted scripts from an older main commit.

The allowlist blocks retired operation names at every SHA, while older
versions of an allowlisted operation remain callable if present on `main`.
Keep the list narrow and review each operation as root code. Adding an
operation requires updating the allowlist and its boundary tests.

Do not `source` the deploy runner or rollout verifier. Invoke reviewed tools as
child processes with explicit arguments and check their exit status. Access
files under `/root` only inside a narrowly scoped, reviewed operation exposed
by this forced-command CLI. Never accept a caller-supplied root path or expose
generic read, write, copy, or delete access there.

Prefer read-only and repeatable operations. Avoid recursive deletion. If an
operation needs `rm -rf`, first verify the canonical target is a real directory
inside the exact temporary directory owned by that invocation; pass that exact
path to `rm -rf`, never a parent or a glob. Keep temporary evidence in private,
invocation-owned directories and print a concise result, including the target
and evidence path where relevant. A repeated invocation must not change the
live service state. The forced-command runner removes only the `/tmp/teagram-ops.*`
directory it created with `mktemp`.

`rollout-evidence.sh` is read-only and takes no arguments. From a reviewed
`main` SHA, run:

```sh
ssh teagram-ops run <reviewed-main-sha> rollout-evidence
```

It reports the latest failed target gate, the bounded readiness sample tail
when present, and allowlisted summary lines from the matching runner log's
final 80 lines. The runner log captures child-process stdout and stderr and
may contain secrets or configuration values, so this operation emits only
validated failure-gate and rollback summary shapes; every other line is omitted.
If the target failure
marker could not be persisted, it uses the matching rollback warning and
identifies the target failure marker and capture time as unavailable. It reads
only validated root-owned mode-0600 files from mode-0700 evidence directories.

## Cutting over to the local Compose profile

The local profile changes the container identities to
`teagram-local-postgres-1` and `teagram-local-teagramd-1`, while retaining the
existing `teagram_pgdata`, `teagram_tgkey` and `teagram_tgblobs` volumes. Do not
start the new profile beside the old `teagram-postgres-1` and
`teagram-teagramd-1` pair: two Postgres instances must never open the same data
volume, and both server containers would be database writers.

During a maintenance window, set `SHA` to the reviewed 40-character main commit
before running the cutover block. It holds the deployment lock, checks that the
checkout is clean apart from the required local `docker-compose.override.yml`
and exactly at `SHA`, stages the authority helpers from that commit, and
renders the Compose config before stopping the old pair.

```sh
SHA=REPLACE_WITH_REVIEWED_MAIN_SHA
incus exec teagram -- bash -lc '
set -Eeuo pipefail
umask 077
REPO=/opt/teagram
SHA=${1:?reviewed main SHA is required}
[[ "$SHA" =~ ^[0-9a-f]{40}$ ]]
cd "$REPO"
exec 9>/tmp/teagram-deploy.lock
flock -x 9
checkout_sha=$(git -C "$REPO" rev-parse HEAD)
[[ "$checkout_sha" == "$SHA" ]]
[[ -z "$(git -C "$REPO" status --porcelain -- . ":(exclude)docker-compose.override.yml")" ]]
git -C "$REPO" diff --quiet "$SHA" -- docker-compose.yml
temp_dir=$(mktemp -d /tmp/teagram-cutover.XXXXXXXX)
[[ -d "$temp_dir" && ! -L "$temp_dir" && "$(stat -c '%a' -- "$temp_dir")" == 700 ]]
cleanup() {
  local status=$?
  trap - EXIT
  case "${temp_dir:-}" in
    /tmp/teagram-cutover.????????)
      if [[ -d "$temp_dir" && ! -L "$temp_dir" ]]; then
        rm -rf -- "$temp_dir" || status=1
      else
        status=1
      fi
      ;;
    *) status=1 ;;
  esac
  exit "$status"
}
trap cleanup EXIT
git -C "$REPO" show "$SHA:deploy/teagram/ops/blob-transition-runner.py" \
  > "$temp_dir/blob-transition-runner.py"
git -C "$REPO" show "$SHA:deploy/teagram-demo/blob-mode/blob-mode-state.py" \
  > "$temp_dir/blob-mode-state.py"
chmod 600 "$temp_dir/blob-transition-runner.py" "$temp_dir/blob-mode-state.py"
report_root=${TEAGRAM_BLOB_MODE_REPORT_ROOT:-/var/lib/teagram-blob-mode-reports}
authority_json=$(python3 "$temp_dir/blob-transition-runner.py" deployment-env \
  --checkout "$REPO" --state-dir "$REPO/.state/blob-mode" \
  --report-root "$report_root" --lock-path /tmp/teagram-deploy.lock)
env_file_lines=$(jq -er "select(.outcome == \"s3-accepted\") | .env_files | if type == \"array\" and length == 2 and all(.[]; type == \"string\" and length > 0) then .[] else error(\"invalid environment file list\") end" <<< "$authority_json")
mapfile -t COMPOSE_ENV_FILE_PATHS <<< "$env_file_lines"
[[ "${#COMPOSE_ENV_FILE_PATHS[@]}" == 2 && "${COMPOSE_ENV_FILE_PATHS[0]}" == "$REPO/.env" ]]
legacy_parked="$(dirname "$REPO")/telegram-server/.env.rustfs-parked"
case "${COMPOSE_ENV_FILE_PATHS[1]}" in
  "$REPO/.env.rustfs-parked"|"$legacy_parked"|/root/.env.rustfs-parked) ;;
  *) exit 1 ;;
esac
for env_file in "${COMPOSE_ENV_FILE_PATHS[@]}"; do
  [[ -f "$env_file" && ! -L "$env_file" ]]
done
for compose_file in "$REPO/docker-compose.yml" "$REPO/docker-compose.override.yml"; do
  [[ -f "$compose_file" && ! -L "$compose_file" ]]
done
COMPOSE=(docker compose --project-directory "$REPO" --project-name teagram \
  --file "$REPO/docker-compose.yml" --file "$REPO/docker-compose.override.yml" \
  --env-file "${COMPOSE_ENV_FILE_PATHS[0]}" --env-file "${COMPOSE_ENV_FILE_PATHS[1]}")
"${COMPOSE[@]}" --profile local config --quiet
for new_container in teagram-local-teagramd-1 teagram-local-postgres-1; do
  if docker ps --format "{{.Names}}" | grep -Fxq "$new_container"; then
    printf "refusing cutover while %s is running\\n" "$new_container" >&2
    exit 1
  fi
done
docker stop --time 120 teagram-teagramd-1
docker stop --time 120 teagram-postgres-1
for old_container in teagram-teagramd-1 teagram-postgres-1; do
  if docker ps --format "{{.Names}}" | grep -Fxq "$old_container"; then
    printf "refusing cutover while %s is running\\n" "$old_container" >&2
    exit 1
  fi
done
checkout_sha=$(git -C "$REPO" rev-parse HEAD)
[[ "$checkout_sha" == "$SHA" ]]
[[ -z "$(git -C "$REPO" status --porcelain -- . ":(exclude)docker-compose.override.yml")" ]]
git -C "$REPO" diff --quiet "$SHA" -- docker-compose.yml
"${COMPOSE[@]}" --profile local up -d local-postgres local-teagramd
' cutover "$SHA"
```

The cutover stops the old pair with a 120-second timeout, then verifies both
containers are no longer running before Compose starts the new pair. Compose
starts the migration and RustFS dependencies as required. The named volumes are
preserved; do not remove them during the cutover. If the new pair must be rolled
back, stop `teagram-local-teagramd-1` and `teagram-local-postgres-1`, verify
neither is running, start `teagram-postgres-1`, wait for `pg_isready`, then start
`teagram-teagramd-1`. Never start the old pair while either local container is
running.

## Restarting the existing server containers

`start-server.sh` recovers the existing S3-backed server stack after its
containers stop. It takes the deployment lock, validates both containers'
Compose project, service names and recorded file selection, then checks the
S3 authority and environment-file paths with the reviewed blob-transition
helper. Only the live `docker-compose.yml` plus `docker-compose.override.yml`
selection is accepted. It starts the existing `local-postgres` container, waits
five seconds and checks `pg_isready` for up to 60 seconds before starting only
the inspected `teagramd` container. It uses `docker start` on each existing
container, not Compose dependency startup, so this recovery cannot restart the
`migrate` container. When the Bot API listener is enabled, it recreates the
inner relay in the started server's network namespace and waits for both relay
health checks. It does not create or replace server containers, run migrations,
or issue volume operations; the resumed server can make its normal database
writes after it is running.

Run the operation from a merged `main` commit:

```sh
ssh teagram-ops run <reviewed-main-sha> start-server
```

There is no staging LXC. The preflight and fixture suite are the preview gate;
the operation reports success only after Postgres is ready and `teagramd` is
running. If both containers were stopped before recovery and it must be rolled
back, the Steward can stop them from alpha with this command. It preserves the
named volumes; `teagramd` can take up to 120 seconds to finish its configured
graceful stop.

```sh
incus exec teagram -- docker stop teagram-local-teagramd-1 teagram-local-postgres-1
```

## User-invite quota threat model

The protected asset is the account-admission boundary. A user-issued invite is
a bearer link that lets its holder create an account; it does not grant access
to the inviter's account. The relevant actors are an abusive or compromised
authenticated account, someone who obtains a live invite link, and an operator
misconfiguration.

- An authenticated inviter can issue links only on an invite-mode listener
  after the inviter account is seven days old. The configured limit is five
  issued invites per inviter in a trailing seven-day window. Links expire after
  seven days, can be revoked by their owner, and are redeemed once. Secrets are
  generated from `crypto/rand`; only their SHA-256 digests are stored.
- A leaked link can be used by whoever holds it before it expires or is
  revoked. Expiry, revocation, single-use consumption, and the issuance limit
  reduce exposure but do not verify that invitees are trustworthy.
- Applying the quota could expose the feature on the wrong listener or change
  the account-age policy. The operation verifies the invite-mode listener,
  rejects additional WebSocket listeners and an account-age override, backs up
  `.env`, and checks `help.getAppConfig` after the rollout. Inspection failures
  reject the operation rather than being treated as absent settings.

An eligible account can still invite up to five new accounts each week. The
quota limits the rate of expansion; it does not replace signup abuse
monitoring, account enforcement, or revocation of exposed links.

`invite-web-signup-url.sh` adds only the public Web signup target to `.env` and
updates `.state/rollout-env` to keep the next verified rollout's environment
baseline consistent. Check the current state before the no-argument apply:

```sh
ssh teagram-ops run <reviewed-main-sha> invite-web-signup-url --check
ssh teagram-ops run <reviewed-main-sha> invite-web-signup-url
```

The operation refuses a mismatched rollout record, an existing different or
duplicate target, or any `TG_INVITE_DESKTOP_URL` assignment. The target is the
live Web app root at
`https://web.teagram.io/`; the `/signup` path is not the app route. To undo the
addition, use its `--rollback` mode:

```sh
ssh teagram-ops run <reviewed-main-sha> invite-web-signup-url --rollback
```

## Backing up the media key

After deploying the reviewed SHA, run:

```sh
ssh teagram-ops run <deployed-main-sha> backup-media-key
```

The operation copies the mounted version 1 key to
`/etc/teagramd/media-key-backups/1.key`, verifies it without displaying key
material or digests, and refuses to overwrite an existing backup. Retain the
backup for recovery; investigate any mismatch before proceeding. The operation
does not restart services.

## Attesting missing blob-mode reports

Run `attest-blob-mode-reports` from its reviewed `main` SHA only when strict
blob-mode verification reports missing transition reports and the deployment
head is still S3-backed:

```sh
ssh teagram-ops run <reviewed-main-sha> attest-blob-mode-reports
```

The one-shot operation holds the deployment lock, checks the current Compose
and S3 authority, compares a live S3 object census with database references,
and refuses missing or size-mismatched referenced objects. It copies the
existing mode journal and report tree into a private archive, then writes
hash-bound census and archive manifests plus an attestation limited to the
missing reports in that journal prefix. It does not change `mode.json` or the
journal and does not restart or recreate services. Output includes only the
head ID, counts, paths, and hashes; credentials and object contents are not
printed.

## Quarantining unaccounted media

`quarantine-unaccounted-media` handles only the exact unaccounted plaintext
keys recorded in the latest authority-bound inventory. It verifies the live
encrypted authority, running service stack, current database references,
stopped-writer migration journal, and full RustFS listing. `--check` performs
the read-only preflight. `--apply` copies each candidate into a root-owned
0700 directory under `/var/lib/teagram-plaintext-quarantine`, verifies the
0600 copy by size and SHA-256, rechecks the candidate set and references, and
then removes those exact keys. A fresh `blob-inventory` run checks encrypted
envelope headers against the current references before copying, before
deletion, and after removal. If the post-delete inventory finds invalid,
missing, unaccounted, or unversioned objects, the apply command reports an
incomplete result and leaves the manifest pending. Run `--check-post <run-id>`
to take a fresh post-quarantine snapshot and envelope inventory; the manifest
becomes complete only after that inventory verifies there are no invalid,
missing, unaccounted, or unversioned objects. The private manifest records
full keys, digests, and a deletion date 30 days out; operator output contains
only counts, bytes, category/age buckets, and the quarantine path. The final full listing must show zero
unaccounted plaintext and zero referenced objects without a valid envelope,
with encrypted authority unchanged and `teagramd` still running.
`--restore <run-id>` restores verified copies from an earlier run. The operation
does not restart services.

Use the operation's check, apply, post-check, and restore modes as needed:

```sh
ssh teagram-ops run <deployed-main-sha> quarantine-unaccounted-media --check
ssh teagram-ops run <deployed-main-sha> quarantine-unaccounted-media --apply
ssh teagram-ops run <deployed-main-sha> quarantine-unaccounted-media --check-post <run-id>
ssh teagram-ops run <deployed-main-sha> quarantine-unaccounted-media --restore <run-id>
```

## Encrypting and cleaning up media

`encrypt-media` converts the accepted S3 media authority to encrypted media.
It requires the deployed image and checkout to match, the live stack to use
the verified S3 Compose selection, the current media key to match the recorded
root-only backup, and healthy Postgres and RustFS containers. It stops the
existing `teagramd` writer, creates a custom-format `pg_dump`, and restores
that archive into an isolated PostgreSQL container with no network before
accepting the backup. It then migrates and reads back every referenced object,
publishes encrypted authority, restarts RustFS, repeats encrypted readback,
starts `teagramd`, restores the configured Bot API relays in its current network
namespace, and runs the deployed image's MTProto smoke probe.
The operation fails closed if the full-tree inventory reports an object with no
database reference; its key is retained in the private inventory report for
review, and the script does not claim migration completion.

Run it only from the exact deployed `main` SHA after the reviewed migration
code is live:

```sh
ssh teagram-ops run <deployed-main-sha> encrypt-media
```

The private evidence directory
`/var/lib/teagram-blob-mode-reports/teagram-media-encryption` stores the
verified database dump and manifest, migration JSON results, smoke output, and
raw diagnostics. It is root-owned mode 0700 and follows
`TEAGRAM_BLOB_MODE_REPORT_ROOT` when the report root is configured. On
`pg_restore` failure, the operator output includes only its phase and
sanitized error kind; raw stderr stays mode 0600 in this directory. The command
reports reference counts, the backup path, and the recorded media key backup
path without printing key material. If interrupted before encrypted authority
is published, the operation restarts the existing server under the
still-authoritative S3 mode. After publication, the plaintext source objects
remain intact and a repeated invocation verifies/resumes encrypted copies;
keep encrypted authority and use that forward-recovery path rather than
restoring an older application image.

Plaintext deletion is a separate operation and requires an explicit
`--acceptance-passed` argument. Before invoking it, verify old and new media
downloads, including a range read, after restarting `teagramd` and RustFS, and
complete the requested Linux QA media probe. The cleanup operation independently
checks encrypted authority, the verified database dump and key backup, the
stopped-writer progress journal, and every encrypted reference. It removes only
verified plaintext copies, runs a second cleanup pass that must remove zero
objects, repeats encrypted readback across a RustFS restart, restarts
`teagramd`, restores the configured Bot API relays in its current network
namespace, and runs the MTProto smoke probe. Before deleting referenced
plaintext, it also rejects any unaccounted objects reported by the current
full-tree inventory. These objects have no database reference and remain
untouched for explicit operator review; cleanup cannot report success while
they remain.

Run the cleanup from the exact deployed `main` SHA with the
`--acceptance-passed` argument:

```sh
ssh teagram-ops run <deployed-main-sha> cleanup-media --acceptance-passed
```

The encrypted copies and encrypted authority remain in place after cleanup.
If cleanup stops partway through, retain encrypted authority and rerun it only
after the acceptance checks still pass; cleanup revalidates the encrypted
copies before removing any remaining source. The verified pre-migration dump
remains in the private evidence directory as recovery evidence; the media key
backup is at `/etc/teagramd/media-key-backups/1.key`.

The transition's threat boundary is the reviewed `main` SHA, the single
verified Compose stack, the root-owned media key and database backup, the
Postgres reference inventory, and the private RustFS network. Migration stops
the server writer and preserves plaintext until encrypted references pass
readback. Cleanup is destructive: it requires the explicit acceptance flag,
revalidates encrypted copies, and removes only database-referenced or
journaled plaintext objects; an unaccounted object stops the operation for
review. If interrupted, authority remains encrypted after publication and the
script restores service under the recorded authority; rerun the operation to
resume from its journal. The SSH forced command executes only an allowlisted
script from a commit on `origin/main`; privileged work runs as root under the
shared deployment lock, with secrets read from protected files and excluded
from operation output. The private dump, key backup, journal, and inventory
reports are the recovery evidence; do not roll back encrypted authority or
restore an older server image.
