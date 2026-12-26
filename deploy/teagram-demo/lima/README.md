# Public demo on lima

This is the public demo stack (`demo.teagram.io`) as a plain Docker Compose
project on lima, without qa-invite. The root `docker-compose.yml` and the
charlie demo files are unchanged; this directory is a separate Compose file.

## Files

| File | Purpose |
| --- | --- |
| `compose.yaml` | The stack: postgres, migrate, one teagramd, edge, cloudflared. Edge proxies the public WebSocket directly to teagramd, which accepts `CF-Connecting-IP` only from edge's fixed backend address. |
| `postgresql.conf` | Postgres settings sized for its 68 MiB limit. |
| `prepare-blobs.sh` | Root, idempotent: fully allocated 4 GiB ext4 filesystem at `/srv/teagram-demo-blobs`, preserving 100 MiB free on the host filesystem, and the edge runtime directory outside the privileged checkout. Run once before starting the stack. |
| `install-egress-isolation.sh` | Root, idempotent: installs source-scoped `FORWARD`, `DOCKER-USER`, and host `INPUT` rules and enables ordered OpenRC firewall and stack services. |
| `egress-isolation-threat-model.md` | Scope, trust boundaries, controls, and residual risks for the Lima demo firewall policy. |
| `ci-startup-threat-model.md` | Trust boundary, assets, and residual risk of the full-stack CI probe. |
| `deploy-access-threat-model.md` | Key custody and revocation, forced-command effects, listener isolation, and recovery for root SSH deployment access. |
| `../image-publishing-threat-model.md` | CI publisher credentials, `ci-deploy` tailnet reach, registry push authority, and residual risk. |
| `check.sh` | Read-only preflight. Pulls nothing, starts and stops nothing, writes nothing. Ends with `would_apply` or `would_reject`. |
| `test-lima-compose.sh` | Renders the stack against fixture values and asserts the acceptance criteria. CI runs it through `test-demo-compose.sh`. |
| `test-startup-memory.sh` | By default, starts the pinned full stack with production-shaped secrets, blob authority, key volume, and runtime directories, verifies client-address trust through edge and directly against teagramd, checks every container's `nofile` limit, and records cgroup memory and OOM state. `--reseed` measures a repeated demo seed; `--idle-soak` seeds once and waits exactly one hour before the final sample. CI omits cloudflared because its tunnel cannot be connected with test credentials. |
| `seed-memory-watch.sh` | Samples PostgreSQL cgroup counters during demo-seed, stops the seed immediately on a backend OOM kill or PostgreSQL exit, and fails a seed phase that leaves PostgreSQL less than 14,000,000 bytes of headroom. |
| `verify-runtime.sh` | Read-only checkpoint check that requires the configured tunnel connector to pass `/ready` by default, applies one 180-second deadline to readiness and Docker inspections, verifies the durable project OOM record from OpenRC startup, then checks each container's `nofile` limit, OOM state, any `oom_kill`, memory headroom, and host `MemAvailable`. Scenario and Compose project names can be supplied for CI. Use `--allow-held-aside` only for a pre-cutover checkpoint with an explicit empty token. |
| `record-oom-events.sh` | Starts the Docker event recorder before Compose and waits for its unique internal-network sentinel event before allowing startup. |
| `record-oom-events.py` | Converts the startup cursor to Unix seconds, waits for its sentinel event on the Docker stream, then writes a token-scoped `READY` record and durably appends project OOM observations. |
| `oom-event-monitor-control.py` | Uses Linux pidfds and a per-recorder token to inspect or stop the OOM event monitor without signaling a recycled PID. |
| `deploy-main.sh` | Stops the old server, migrates, starts one new server, checks `/healthz`, and restores the previous image if the new release fails. |
| `install-deploy-entry.sh` | Idempotent root installer for the root forced-command key and port 2223 SSH listener. It moves legacy runtime temp paths outside the privileged checkout before scanning checkout ownership. Run by Steward at cutover. |

## Root-only inputs on the host

Nothing secret is in the repository.

| Path | Mode | Contents |
| --- | --- | --- |
| `/var/lib/teagram-demo/lima.env` | root:root 0600 | `POSTGRES_PASSWORD`, `TG_PUBLIC_LINK_PREFIX`, `TG_FRAGMENT_LINK_HOST`, `TG_AUTHKEY_ENC_KEY`, `TEAGRAM_DEMO_TURNSTILE_SITE_KEY`, the digest-pinned bootstrap `TEAGRAM_DEMO_IMAGE_REF` (`name@sha256:`), and the `TG_RSA_KEY_FINGERPRINT` written by identity import. Once present, `.state/teagram-demo/active-release.json` selects the validated active image on boot. |
| `/var/lib/teagram-demo/secrets/` | root:root 0700 | Directory. |
| `.../secrets/turnstile-secret-key` | root:65532 0440 | Siteverify secret, readable by the server uid through its group. |
| `.../secrets/turnstile-qa-bypass-token` | root:65532 0440 | QA bypass token, readable by the server uid through its group. |
| `.../secrets/cloudflared.env` | root:root 0600 | `TUNNEL_TOKEN=...` and nothing else. Keep it empty while the tunnel is held aside; the supervisor enables the `tunnel` profile when a token is present. |

`TEAGRAM_DEMO_LIMA_ENV_FILE` and `TEAGRAM_DEMO_SECRETS_DIR` override the
default paths, for tests only. The production Compose bind stays fixed at
`/srv/teagram-demo-blobs/data`; tests that need another blob path rewrite a
fixture Compose render. `TEAGRAM_DEMO_BLOB_MOUNT` only selects the host path
checked by `check.sh` and does not change the Compose bind.

Import the copied Charlie identity before starting the Lima stack:

Set `CHARLIE_RSA_SPKI` to `.mtproto.rsa_spki` from Charlie's live
`client-config` output. Use that live value, not a value copied with the key.

```sh
deploy/teagram-demo/init-demo.sh \
  --import-key /root/server_key.pem \
  --expected-rsa-spki "$CHARLIE_RSA_SPKI"
```

The command reads the root-only `lima.env`, installs the key into the Compose
`tgkey` volume, verifies `client-config`, and writes the matching public RSA
fingerprint into `lima.env`. Lima server starts require that fingerprint.

`docker compose config` prints environment values, including the password and
the tunnel token. Never print it to a log, a comment or a PR.

## Bootstrap image before first start

Before starting the Lima stack for the first time, set `TEAGRAM_DEMO_IMAGE_REF`
to the digest from the successful `main` CI run for the current `main` SHA. The
`publish: demo-image` job uploads it as `demo-image-digest-<SHA>`; its
`demo-image-digest.txt` contains the `sha256:...` value. On a trusted workstation,
select the current main SHA and its successful push run, then download that
artifact:

```sh
set -euo pipefail
MAIN_SHA=$(git ls-remote https://github.com/teagramhq/teagram-server.git refs/heads/main | cut -f1)
CI_RUN_ID=$(gh run list -R teagramhq/teagram-server --workflow ci.yml --branch main --commit "$MAIN_SHA" --event push --status success --limit 1 --json databaseId --jq '.[0].databaseId')
if [[ ! $CI_RUN_ID =~ ^[0-9]+$ ]]; then
  printf 'No successful main CI run found for %s; wait for CI on that commit to complete successfully before downloading its artifact.\n' "$MAIN_SHA" >&2
  exit 1
fi
DIGEST_DIR=$(mktemp -d)
gh run download "$CI_RUN_ID" -R teagramhq/teagram-server --name "demo-image-digest-$MAIN_SHA" \
  --dir "$DIGEST_DIR" &&
  cat "$DIGEST_DIR/demo-image-digest.txt"
```

In `/var/lib/teagram-demo/lima.env`, set its single bootstrap entry to the
complete image reference. The artifact value already starts with `sha256:`;
keep that prefix in the image reference and copy only the 64 hexadecimal digits
after it into the placeholder:

```sh
TEAGRAM_DEMO_IMAGE_REF=registry.tailaa4918.ts.net/teagram-server/teagram-server-demo@sha256:<64-hex-digits-after-sha256-prefix>
```

Do this before `init-demo.sh --prepare-lima-runtime`, `check.sh`, and the first
stack start. The current image includes the public discovery route on `:2446`
that edge `/healthz` proxies to. An older bootstrap image holds that request as
a pre-auth WebSocket, so the first `Deploy demo.` fails its strict edge health
preflight. Keep that preflight enabled and bootstrap from the current main
digest. See [the demo first-install digest procedure](../README.md#first-install)
for the artifact selection and download details.

For the first registry cutover on an existing Lima host, leave the bootstrap
reference unchanged. The deployment preflight renders the trusted tailnet
candidate digest without editing `lima.env`. Before pulling it, the rollout
resolves the running GHCR image by its pinned digest and records that verified
reference as active. A failed candidate pull therefore leaves reboot selection
on the cached GHCR image. The rollout keeps the local Docker image ID for
rollback and does not pull the old image from GHCR. After a successful
rollback, it keeps that reference active so a reboot uses the restored image.

After a successful tailnet cutover, `active-release.json` names the verified
tailnet digest, but `lima.env` still holds the GHCR bootstrap reference. Copy
the active reference into `lima.env` so a standalone `check.sh` accepts the
file and a boot without the active release file selects the same image. Run
this from the checkout as root. It stops unless the active reference is a
tailnet digest:

```sh
ACTIVE_REF=$(jq --raw-output --slurp --exit-status '
  select(length == 1) | .[0].image_ref
  | select(type == "string" and (test("\n") | not)
    and test("^registry\\.tailaa4918\\.ts\\.net/teagram-server/teagram-server-demo@sha256:[0-9a-f]{64}$"))
' .state/teagram-demo/active-release.json) &&
test "$(grep -c '^TEAGRAM_DEMO_IMAGE_REF=' /var/lib/teagram-demo/lima.env)" = 1 &&
sed -i "s#^TEAGRAM_DEMO_IMAGE_REF=.*#TEAGRAM_DEMO_IMAGE_REF=$ACTIVE_REF#" \
  /var/lib/teagram-demo/lima.env &&
TEAGRAM_DEMO_LIMA_ENV_FILE=/var/lib/teagram-demo/lima.env \
  deploy/teagram-demo/lima/check.sh
```

Each line runs only if the one before it succeeded. A duplicate or missing
`TEAGRAM_DEMO_IMAGE_REF` line stops the block before `sed` edits the file.

`check.sh` must end with `would_apply`. On `would_reject`, read the `FAIL` lines
it printed; each names the failing check, such as `FAIL blob-cap` for an
unmounted blob volume. Fix that check and rerun it. Do not pass `--image-ref`
to get past a reject.

## Memory budget

Limits of the long-running services and the one-shot migration, in MiB. The
long-running sum stays at or below 200; migrate is excluded from that sum. Every
Compose service, including migrate and the reseed helper, pins both soft and
hard `nofile` to 1048576. CI checks the rendered limits and inspects running
containers; its job summary records the limit used.

Historical reseed evidence from [test: compose run 47163164866, job
144456334591](https://github.com/teagramhq/teagram-server/actions/runs/47163164866/job/144456334591)
at head `fcea355e` measured the earlier Lima service set. It does not verify the
current nofile policy or client-address trust; the pull request's `test: compose`
run exercises those checks.

| Service | Limit | Basis and memory evidence |
| --- | --- | --- |
| postgres | 68 | `seed-server`: `peak=71,303,168 bytes`, `unreclaimable=62,513,152 bytes`, `limit=71,303,168 bytes`, `headroom=8,790,016 bytes`, `oom_kill=0`; `restored-server`: `peak=71,303,168 bytes`, `unreclaimable=22,458,368 bytes`, `limit=71,303,168 bytes`, `headroom=48,844,800 bytes`, `oom_kill=0` |
| teagramd | 64 | On cutover attempt 6, the prior 47 MiB cgroup recorded about 21 MiB anon, 19.7 MiB file and 7.2 MiB kernel memory, with 153,570 `memory.max` events and 7.5% full `avg60` pressure in about 11 minutes. A 64 MiB cap adds 17 MiB above that limit and about 16 MiB over the measured footprint. |
| cloudflared | 48 | Attempt 5 registered four live connections and then OOM-killed the connector at 28 MiB while its 2-second `ready` healthcheck started a second `cloudflared`. At the then-current 47 MiB server and 6 MiB edge caps, the 48 MiB connector cap brought the long-running total to 169 MiB. The updated server and edge caps bring the current total to 196 MiB. Actual usage with the single-process tunnel is not yet measured; the next Lima run records it with `verify-runtime.sh`. |
| edge (nginx) | 16 | On cutover attempt 6, `runc:[2:INIT]` was OOM-killed at the prior 6 MiB cgroup limit (`memory.usage=6,144 kB`, anon RSS about 6.5 MiB). A 16 MiB cap leaves about 9.5 MiB above that observed RSS for container start and `docker exec`. |
| migrate (one-shot) | 128 | First-start sample in run 47163164866: `peak=106,217,472 bytes`, `unreclaimable=105,287,680 bytes`, `limit=134,217,728 bytes`, `headroom=28,930,048 bytes`, `oom_kill=0`, exit 0 ([test: compose job](https://github.com/teagramhq/teagram-server/actions/runs/47163164866/job/144456334591)) |
| **Long-running total** | **196** | **4 MiB below the 200 MiB budget** |

### One-hour idle soak

The [Lima memory soak run 47193791519](https://github.com/teagramhq/teagram-server/actions/runs/47193791519) passed on `main` at `d0b5aeefc7a6e4b9b9e40f370e19b9b2760b8779`. These are the final `after-idle-3600s` readings from the earlier Lima service set; the table keeps only services that remain. `unreclaimable` sums `anon`, `shmem`, and `kernel` from `memory.stat`; `headroom` is the limit minus that value, while raw `memory.peak` is shown for context. Each retained service had `oom_kill=0` and at least 2 MiB of headroom. CI omits `cloudflared` because its tunnel cannot stay connected with test credentials; `migrate` exits before the idle sample.

| Service | Peak (bytes) | Unreclaimable (bytes) | Limit (bytes) | Headroom (bytes) | `oom_kill` |
| --- | ---: | ---: | ---: | ---: | ---: |
| postgres | 71,303,168 | 33,681,408 | 71,303,168 | 37,621,760 | 0 |
| teagramd | 28,270,592 | 25,337,856 | 49,283,072 | 23,945,216 | 0 |
| edge (nginx) | 4,812,800 | 3,297,280 | 6,291,456 | 2,994,176 | 0 |

The Lima Compose environment caps the server pool at `TG_PG_MAX_CONNS=3`.
The rollout uses one server and a short maintenance window: it stops the old
teagramd, runs migrations, starts the new image, and checks `/healthz`. If that
health check fails, it restarts the previous image without restoring or
otherwise changing the database. The two revisions never run together, so
deploys do not need headroom for a second server. The 128 MiB `migrate` container
runs while the server is stopped. A 20-second, 9-client pgbench run sampled
43.82 MiB under the 56 MiB test container limit; the configured Lima cap is 68 MiB, leaving
24.18 MiB above that sample. The local host is ARM64,
so this measurement used its local PostgreSQL 18.7 ARM64 image; the Lima
Compose image remains pinned to linux/amd64.

Hosted x86 CI measured the pinned linux/amd64 service image in a 44 MiB memory
and swap cgroup with `GOMEMLIMIT=24MiB`, `GOMAXPROCS=1`, and
`TG_PG_MAX_CONNS=3`. One synchronized 1600×1600 profile-photo upload and one
media-photo send both passed in phase
`concurrent_profile_and_media_photo_uploads`. Run
[`45710872548`](https://github.com/teagramhq/teagram-server/actions/runs/45710872548)
peaked at 37.72 MiB (39,555,072 bytes); run
[`45715431287`](https://github.com/teagramhq/teagram-server/actions/runs/45715431287)
peaked at 43.25 MiB (45,346,816 bytes), 0.75 MiB below the cap. Both had
`memory.max=46,137,344`, `max=0`, `oom=0`, and `oom_kill=0`; both uploads passed.
These pinned release runs did not enable the WebSocket listener. The image was
published before the registry cutover as
`ghcr.io/teagramhq/teagram-server-demo@sha256:65c6c2445df3a1e9e4a11160d78c9cc45dbaf927d309262e255165e2d4ad41e6`, revision
`609ae698dbacbb94d1028d6d6e45327a82078080`. At `df13493`, the built-image
probe enabled Lima's WebSocket listener at `:2446` with the Compose origin and
browser-only settings. It peaked at 39.13 MiB (41,029,632 bytes), with
`memory.max=46,137,344`, `max=0`, `oom=0`, and `oom_kill=0`; both uploads passed
([CI job](https://github.com/teagramhq/teagram-server/actions/runs/45721450279/job/139580703653)).
The production teagramd Compose service now runs in a 64 MiB cgroup with
`GOMEMLIMIT=17MiB`. The separate isolated CI upload probe remains in a 47 MiB
cgroup with `GOMEMLIMIT=20MiB`; it measures uploads, not full-stack startup.
Raising the probe cgroup cap from 46 to 47 MiB moved its 2 MiB-headroom peak
gate from at or below 44 MiB to at or below 45 MiB. CI defaults to three
attempts and allows ten for diagnostics through the `LIMA_MEMORY_PROBE_ATTEMPTS`
Actions variable. The
Compose service's previous 20 MiB soft limit reached 44.31 MiB and 44.04 MiB on PR head
`fab6469765ac507753abbba443ee2e42559e9b00`, leaving less than the required
two-MiB margin. An 18 MiB limit narrowly missed that margin in one of ten runs
on PR head `3c5e6a984006efc2e409115ccb73e276128f14df` (44.05 MiB, with no cgroup
pressure or OOM events), so the soft limit is lowered another MiB. The Lima
Compose server limit is now 64 MiB; the isolated CI upload probe remains at
47 MiB.
Earlier 44 MiB-capped runs
completed the same synchronized uploads successfully. The run on PR head
`e1b212ae3457194d5500219bbfc76c6593f4e58e` peaked at 43.00,
40.13, and 41.98 MiB; the first exceeded the former 42 MiB threshold, although
all uploads passed and `max`, `oom`, and `oom_kill` stayed at zero. On PR head
`9d960759718f21e34998f4cf33524e1742c2401f`, the prior
44 MiB gate had peaks of 35.87, 36.16, and 40.22 MiB; each run reported
`max=0`, `oom=0`, and `oom_kill=0` ([CI job 139612009143](https://github.com/teagramhq/teagram-server/actions/runs/45730687633/job/139612009143)).

The full-stack cold start killed a Postgres backend during the teagramd schema
check at the former 49 MiB cap, and again at 56 MiB. The cause was the check
query itself: its 18 `information_schema.columns` lookups made the planner
allocate 17 MiB (backend peak RSS 48 MiB on a freshly migrated database). The
check now reads `pg_attribute`, which plans in under 1 MiB (backend peak RSS
19 MiB) and returns the same result. At that time the configured Postgres cap
was restored to 49 MiB; that historical fix predates the reseed measurements
below.
Headroom is measured against unreclaimable memory, not `memory.peak`: the peak
counts reclaimable page cache. In a historical full-stack first start with a
56 MiB Postgres cap, page cache brought `memory.peak` to 58,720,256 bytes (the
cap) with `oom_kill=0`; that run does not establish current 68 MiB reseed
headroom. On 2026-12-02, PostgreSQL killed a `CountChannelHistory` backend at
the 49 MiB cap. The calibration run on PR head `1a4d700` sampled 54.531 MiB
unreclaimable during initial seed and 57.625 MiB during reseed, with
`oom_kill=0`, under a temporary 128 MiB Postgres cap ([CI run
47002490561](https://github.com/teagramhq/teagram-server/actions/runs/47002490561)).
The 60 MiB production-cap run recorded two Postgres OOM kills during initial
seed; the 64 MiB rerun killed a `SearchPublicChannels` backend during reseed
and reported `memory.peak=67112960` bytes and `oom_kill=1` ([CI runs
47012054386](https://github.com/teagramhq/teagram-server/actions/runs/47012054386),
[47019041594](https://github.com/teagramhq/teagram-server/actions/runs/47019041594)).
Before this change, the long-running Lima Compose caps totaled 193 MiB, including a
49 MiB Postgres cap. Raising Postgres from 49 to 68 MiB adds 19 MiB. Lowering
teagramd from 48 to 47 MiB, Squid from 40 to 31 MiB, and cloudflared from 30 to
28 MiB releases 12 MiB; the other 7 MiB comes from previously unallocated
budget, bringing the long-running total to 200 MiB. The final-cap reseed passed
with `oom_kill=0`.
`migrate` has a separate 128 MiB one-shot cap and is excluded from that sum.
The Lima host had 365 MiB available with the stack stopped, leaving at least
165 MiB after reserving the full 200 MiB budget. The read-only
`verify-runtime.sh` check requires at least 100 MiB available after startup and
confirms every running demo container reports `OOMKilled=false`. It requires
`TUNNEL_TOKEN` and a successful connector `/ready` probe by default. Only the
pre-cutover checkpoint may pass `--allow-held-aside` with an explicitly empty
`TUNNEL_TOKEN`; a missing token assignment remains an error.
The verifier's unreclaimable memory and headroom fields are end-of-start
samples, not startup-window maxima.
OpenRC records the stack supervisor start time and
resets `/var/lib/teagram-demo/lima/runtime/oom-events.log` before launch. The
supervisor starts `record-oom-events.sh` before Compose. The recorder converts
the stack's RFC 3339 start time to Docker's Unix-seconds event cursor and opens a
stream for container and network events. Since Docker returns HTTP headers
before registering the event subscriber, the recorder creates a uniquely named
internal network and waits for that network's create event on the stream. It
removes the network and durably writes a token-scoped `READY` record only after
receiving the sentinel; container OOM events are then filtered by Compose
project and appended durably. The contract test exercises early HTTP headers and
a stalled stream, and also runs this handshake against the CI Docker daemon. A
monitor exit adds a gap entry, so the verifier fails closed if observation was
interrupted. The verifier requires the log and monitor identity to match the
current stack start. Its 180-second deadline bounds every Docker readiness query
and final inspection. This avoids dependence on Docker's bounded event history
and still catches a recovered OOM-killed container after Docker clears its
current `OOMKilled` state.

The `test: compose` job starts the pinned full stack with digest-pinned Lima images and records each service's first-start cgroup peak, unreclaimable memory, limit and headroom, plus the migration values. It uses the current CI-built `teagramd:local` image and probes `http://edge:8080/healthz` through the Lima edge config, covering the discovery route needed by a first deploy. It leaves cloudflared out: that container exits when it cannot reach Cloudflare, so CI cannot hold it connected. Its memory evidence is the Lima sample above, and `verify-runtime.sh` on Lima checks the connector's `/ready` endpoint from the host after deploy. The check does not launch a second `cloudflared` process in the connector's cgroup. The job fails on any OOM kill or less than 2 MiB of headroom for a long-running service or migration, and uploads the raw report.

The `test: compose` job checks first start and migration, then seeds and
reseeds the running stack. Each reseed run records and gates two checkpoints:
`sample=seed-server` before recreating teagramd and `sample=restored-server`
afterward. Both use the same unreclaimable-memory headroom calculation and
fail on any `oom_kill` or less than 2 MiB of headroom. The table records both
checkpoints measured at PR head `fcea355e`.

Each seed phase is also gated while it runs. The report's `seed-postgres-headroom`
line gives the phase's highest sampled unreclaimable memory, and the phase fails
with `FAIL PostgreSQL memory headroom` below 14,000,000 bytes of headroom, on a
new `oom_kill`, or when a sample cannot be read in full. teagramd connects with `default_query_exec_mode=cache_describe`
because cached server-side plans on its three pooled connections filled the cap
during the reseed; do not drop that parameter without new seed measurements.

The one-hour idle-soak path also gates the `seed-server` and `restored-server`
checkpoints after the initial seed, before it begins the hour-long wait. It then
records and gates the `after-idle-3600s` sample.

The `0b510382` Compose attempt started `demo-seed` at 23:20:15Z and produced no
seed result before the job failed at 23:29:40Z. That run did not capture enough
seed or container state to identify its exact stall cause. In run
[47076314455](https://github.com/teagramhq/teagram-server/actions/runs/47076314455),
the 49 MiB diagnostic stopped PostgreSQL during seed with exit 137 and
`OOMKilled=true`; cgroup `max` rose from 302 to 347 while `oom=0` and
`oom_kill=0`. This reproduces a container OOM during seed under the constrained
cap and supports cap pressure as a failure mechanism, though it cannot prove
the exact termination cause of the earlier stall. Healthy initial and reseed
calls completed in 49 and 45 seconds in
[run 47024405346](https://github.com/teagramhq/teagram-server/actions/runs/47024405346).

The latest 49 MiB diagnostic in
[run 47122361930](https://github.com/teagramhq/teagram-server/actions/runs/47122361930)
recorded the PostgreSQL container exiting 137 with `OOMKilled=true` during the
initial seed. In that phase, `memory.events:max` rose from 293 to 345 while
`oom=0` and `oom_kill=0`. This reproduces a container OOM during seed at 49 MiB
and supports cap pressure as a failure mechanism, though the older 0b510382 run
still lacks enough state to prove its exact stall cause. The per-PR diagnostic
step was removed after this evidence was recorded.

## Blobs

`prepare-blobs.sh` reserves the full 4 GiB backing image at
`/var/lib/teagram-demo/blobs.img`, formats it ext4 with no reserved blocks, and
mounts it at `/srv/teagram-demo-blobs` through `/etc/fstab`. It checks that at
least 100 MiB remains available on the backing filesystem before and after
reservation. The demo's
`/srv/teagram-demo-blobs/data` directory (owner 65532, mode 0700) is a bind
mount, so a write past 4 GiB fails inside the demo with ENOSPC. The rest of the
root disk keeps at least 100 MiB free. The script formats only an image it
created during that invocation. An existing image must be identified as ext4;
unknown images and `blkid` errors are rejected without formatting. It also
refuses to mount over a non-empty directory. The host needs GNU coreutils and
`fallocate` from util-linux, in addition to e2fsprogs and util-linux `blkid`.

## Checking

```sh
TEAGRAM_DEMO_LIMA_ENV_FILE=/var/lib/teagram-demo/lima.env \
  deploy/teagram-demo/lima/check.sh
```

The check needs `docker`, `jq`, `python3`, GNU `stat`, `mountpoint` and
`findmnt` from util-linux, and `flock` from Alpine's `flock` package with `-w`
and `-E` support. It fails if the blob cap is not mounted read-write, so it is
expected to reject until `prepare-blobs.sh` has run. Compose parser diagnostics
are withheld because malformed dotenv values can appear in its error text.

## Deploy entry and rollout

At cutover, derive the public half of the existing `DEMO_DEPLOY_SSH_KEY` and
pass it to the root installer as `TEAGRAM_DEMO_DEPLOY_PUBLIC_KEY`. The installer
configures the separate OpenRC managed sshd on `100.117.107.78:2223` for root
logins with `PermitRootLogin forced-commands-only`. It authorizes that key only
in `/etc/ssh/authorized_keys/teagram-demo-deploy-root`, with
`restrict,command="/usr/local/sbin/teagram-demo-deploy"`. The root wrapper reads
`SSH_ORIGINAL_COMMAND`, checks the fixed command contract, and then reaches the
root-owned checkout. The installer removes the old `teagram-deploy` account,
its managed sudoers rule, authorized-key file, and unprivileged entrypoint. It
does not install or remove the sudo package; after verifying the new login, the
Steward removes the sudo package. Lima's regular sshd
configuration and listener on port 22 are verified unchanged.

The deploy workflow reads host, port, known hosts, and login user from the
`demo` environment variables. Let any already queued demo deployment finish,
then run the installer and pass the root key login and command-contract checks.
After those checks, set `DEMO_DEPLOY_USER=root` in the `demo` environment. Set
the host, port, and pinned host key to Lima at cutover. QA invite remains pinned
to charlie.

To roll back before removing sudo, restore the previous trusted main checkout
and rerun its `install-deploy-entry.sh` with the same public key. It reinstalls
the `teagram-deploy` account, sudo rule, and old listener configuration. The
demo deploy key must then be tested as `teagram-deploy` on port 2223. Remove the
sudo package only after the root forced-command login and command contract have
been verified.

Before stopping the current service, the deploy checks the Lima setup, verifies
the active image is locally available for rollback, checks the live `/healthz`,
and writes a verified PostgreSQL dump under `.state/teagram-demo/backups/`.
It pulls the digest-pinned image, stops and removes the old server container,
runs migrations, starts the new image, and waits up to 60 seconds for `/healthz`
on loopback port 8080. The loopback probe supplies
`CF-Connecting-IP: 127.0.0.1` so the edge can pass the required single client
address header to teagramd. If the new image fails, it removes the candidate,
restores the previous image and checks it. The database is not restored during
rollback; schema changes must remain compatible with the previous image, and
the verified dump remains available for recovery. If rollback health fails,
the deploy reports both revisions and exits non-zero without further database
operations.

After a successful deploy or rollback, Docker images for this server are kept
by image ID: the running release and the two previous successful releases.
Other repositories and images referenced by any container are left alone.
This retention policy also applies to charlie's `teagram-dev` deployments.

## Public WebSocket client address

The Lima edge proxies `/apiws` directly to teagramd's public WebSocket listener
on `teagramd:2446`; it forwards one `CF-Connecting-IP` header for WebSocket and
health requests. Public WebSocket requests keep Cloudflare's client address;
loopback health probes use `127.0.0.1`. The edge preserves the existing origin,
CSP, and tailnet-origin refusal rules. teagramd uses
`TG_CLIENT_ADDR_TRUST=cf-connecting-ip` with the mandatory
`TG_CLIENT_ADDR_CF_PROXY_CIDRS=198.18.130.2/32`. Edge owns that fixed address on
the backend network, and no other service may claim it. Requests from any
other peer cannot choose a rate-limit address with this header; teagramd uses
their socket peer address instead. Missing, duplicate, malformed, or
comma-joined header values from edge receive HTTP 400. The health-check
identity is only used for readiness probes, not user attribution. The server
has no host-published port, and cloudflared reaches only edge.

Host root and users able to connect to the host-loopback binding can still send
a chosen header through `127.0.0.1:8080`; the server sees that request as coming
from edge. This accepted residual risk is limited to host-side access, which is
part of Lima's trusted computing base.

## Egress isolation

Prepare and preflight the first start before enabling the stack at boot:

```sh
deploy/teagram-demo/init-demo.sh --prepare-lima-runtime && \
  TEAGRAM_DEMO_LIMA_ENV_FILE=/var/lib/teagram-demo/lima.env \
  deploy/teagram-demo/lima/check.sh && \
  deploy/teagram-demo/lima/install-egress-isolation.sh && \
  rc-service teagram-demo-stack start && \
  deploy/teagram-demo/lima/verify-runtime.sh --allow-held-aside && \
  deploy/teagram-demo/lima/install-egress-isolation.sh check
```

The first-start sequence assumes the imported identity, Lima environment and
secrets, and blob mount are already prepared. `--prepare-lima-runtime` records
the local blob-mode authority from the resolved Lima Compose config before the
stack starts. When `mode.json` already exists, it validates it without changing
the authority or journal. A journal without `mode.json` still refuses
preparation. The command does not re-import the identity or change Docker
volumes. Run the read-only check before enabling the stack; it rejects a
misconfigured Compose service set, client-address trust boundary, or runtime
limit.

The installer manages the `TEAGRAM_DEMO_EGRESS` chain and one source hook per
demo subnet at the start of `FORWARD` and in `DOCKER-USER`, plus a separate
`TEAGRAM_DEMO_INPUT` chain for traffic addressed to Lima. The source-scoped
`FORWARD` hooks run before host rules that could terminate demo packets, while
preserving the order of those host rules for all traffic. The egress chain
allows traffic between demo networks, drops RFC1918, carrier-grade NAT,
link-local and multicast destinations, then returns all other traffic to
Docker. teagramd joins the internal backend and the existing filtered egress
network, and sends public requests directly without Squid. teagramd, edge and
cloudflared use explicit public DNS upstreams so forwarding DNS does not depend
on Lima's private DHCP or MagicDNS resolver. This accepts public egress to any
destination: a compromised teagramd can send data directly to public hosts.
Any future user-supplied URL fetch needs a separate SSRF review.
The INPUT chain allows established replies first, then blocks those
destinations and each bridge gateway address without a subnet return. Docker's
embedded DNS is queried at `127.0.0.11`; no direct DNS exception to the bridge
gateways is needed. Compose pins each bridge gateway, and `check.sh` verifies
the rendered IPAM gateways against the firewall policy. Other containers and
host-originated traffic do not match the demo source ranges.

If any Docker demo networks are absent, apply reports their names and defers
IPv6 updates without removing an existing IPv6 chain; `check` rejects until all
three networks exist. The stack service creates the networks without starting
containers, reapplies IPv4 and IPv6 rules, then starts the stack.

OpenRC enables `teagram-demo-egress` after Docker and Tailscale, then a
supervised `teagram-demo-stack` service after the firewall service. Every
Compose service has `restart: "no"`, so dockerd cannot start demo containers
before OpenRC has installed isolation. The stack supervisor creates the
networks, applies the rules, and then starts Compose. Before Compose creates
containers, the supervisor removes stopped containers with the `teagram-demo`
project label without removing named volumes, so a failed start cannot leave
old network attachments blocking a later create. On each Docker-ready cycle,
it checks firewall hook order and reapplies rules if they drift. Every
  ten seconds it checks the four long-running services and restarts only missing
services one at a time in dependency order, waiting up to 120 seconds for each
  service to become healthy or start. Recovery starts `teagramd` before starting
  edge, and disables dependency startup so the one-shot `migrate` service stays
  stopped. A first boot without an active release uses
project Compose startup to run the bootstrap migration; respawns with an active
release use migration-free recovery. It reapplies the rules before recovery. It
retries while dockerd is unavailable and shares the deploy lock, so it does not
start an old release during a rollout. Firewall apply, repair and removal take
a separate 30-second lock at `/run/teagram-demo-egress.lock`; callers already
holding the deploy lock acquire it second, and it is the leaf in that order.
OpenRC respawns the supervisor if it exits. Its output is sent to syslog with the
`teagram-demo-stack` tag. Start and stop the stack with
`rc-service teagram-demo-stack start|stop`; invoking Compose directly bypasses
the ordering guarantee. The read-only `check` mode reports missing, duplicate,
misordered or drifted hooks and chain rules without changing them or taking a
lock.

A tailscaled restart can briefly put its forwarding accept ahead of the demo
hooks. The supervisor repairs that drift on its next Docker-ready cycle; see
the threat model for this residual tailnet egress window.

On Lima, run the probe as root after the Compose stack is up:

```sh
python3 deploy/teagram-demo/probe_tailnet_isolation.py
```

The probe first confirms the tailnet peer, Lima's private default-route
gateway, and each demo bridge gateway answer from the host namespace, then
enters the running `teagramd` container's network namespace. It requires
timeouts to RFC1918, CGNAT and tailnet, `169.254.169.254`, the bridge gateways,
and Lima's private addresses; it adds Lima's IPv6 tailnet address only when
Docker reports IPv6 enabled on the `teagram-demo_egress` network. It then
requires Docker embedded DNS and a verified HTTPS response from `example.com`.
It also posts Cloudflare's published always-pass test credentials to Siteverify
from teagramd's network namespace, without reading the production secret. Run
this probe after first start, after firewall, DNS, or egress changes, and when
diagnosing Siteverify connectivity. Lima deploy success checks only the
loopback `/healthz` endpoint; it does not test the outbound Siteverify path or
the public Turnstile challenge. The full `init-demo.sh` flow separately runs
`seed-demo.sh --verify-turnstile --endpoint haproxy:2443`. Lima's
`--prepare-lima-runtime` mode and `deploy-main.sh` do not run that challenge
check, so run it manually after changes when public challenge behavior also
needs verification. The existing `--charlie` mode keeps teagram-dev's
host-network checks for its Turnstile rollout.

To roll the firewall change back, run as root:

```sh
rc-service teagram-demo-stack stop
rc-update del teagram-demo-stack default
rc-update del teagram-demo-egress default
deploy/teagram-demo/lima/install-egress-isolation.sh remove
```

## Cutover notes

- After importing the existing Charlie identity and preparing the Lima
  environment, secrets, and blob mount, leave `TUNNEL_TOKEN=` empty in
  `cloudflared.env` and run this first-start sequence. The tunnel profile stays
  disabled, so Lima can receive its web release while Charlie continues serving
  the public demo:

  ```sh
  deploy/teagram-demo/init-demo.sh --prepare-lima-runtime && \
    TEAGRAM_DEMO_LIMA_ENV_FILE=/var/lib/teagram-demo/lima.env \
    deploy/teagram-demo/lima/check.sh && \
    deploy/teagram-demo/lima/install-egress-isolation.sh && \
    rc-service teagram-demo-stack start && \
    deploy/teagram-demo/lima/verify-runtime.sh --allow-held-aside
  ```

  The runtime preparation records the initial local blob-mode authority from
  rendered Compose when the authority directory is empty. It validates and
  preserves an existing authority and refuses a journal without `mode.json`.
  It reads the active server selection and does not touch the imported identity
  or persistent volumes.

- Set the `demo` environment's `DEMO_DEPLOY_HOST` to `100.117.107.78`,
  `DEMO_DEPLOY_PORT` to `2223`, `DEMO_DEPLOY_USER` to `root`, and
  `DEMO_DEPLOY_KNOWN_HOSTS` to Lima's verified pinned host-key entry. Keep
  `QA_INVITE_DEPLOY_*` and the Charlie dev deploy variables pinned to Charlie.
  Dispatch `Deploy demo.` and wait for the Lima deployment to install the web
  release and bootstrap config while Charlie still serves the public demo.
- After that deploy succeeds, stop and disable Charlie's connector before
  changing the shared tunnel origin. Keep Charlie's root-only token available
  for rollback. Cloudflare sends traffic to all connected replicas, and
  remotely-managed replicas use the same routes and configuration, so the
  origin change affects every live connector
  ([Cloudflare replica configuration](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/configure-tunnels/tunnel-availability/deploy-replicas/)).
  Set the `demo.teagram.io` origin to `http://edge:8080`, then install the
  token in Lima's root-only `cloudflared.env`. The supervisor enables the
  `tunnel` profile and checks `/ready` from Lima without starting another
  `cloudflared` process.
- Run `verify-runtime.sh` without options to require the nonempty token and a
  ready connector, then verify the public route from Lima:
  `curl --fail --show-error --silent --max-time 15 https://demo.teagram.io/healthz >/dev/null`.
- If verification fails, clear `TUNNEL_TOKEN` in Lima's `cloudflared.env` and
  stop Lima's running `cloudflared` container. Restore the Cloudflare origin
  to Charlie's `http://127.0.0.1:8080`, then start and enable Charlie's
  connector with the retained token. Verify the public `/healthz` route
  before ending the rollback. Keep the token out of logs and comments.
- The deploy image runs only after `check.sh` succeeds. No second teagramd is
  started beside the active server.
