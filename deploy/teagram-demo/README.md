# Public demo deployment

The public demo is a separate Compose deployment on a dedicated LXC host, with
its own PostgreSQL, identity, auth-key encryption, Turnstile, local blob
storage, network state, checkout, and deployment credentials. Keep its data,
volumes, identity, secrets, and deployment credentials separate from the
development and production environments. The legacy `ROLLOUT_RUNNER_*`
Turnstile helper described below is no longer the production path; the live
demo still depends on it until its replacement lands. Current production runs
on k3s with RustFS, as described in the
[deployment guide](../k8s/README.md).

The public and tailnet edge `/tmp` directories are bind mounts under
`.state/teagram-demo/tmp`, created as mode `1777` for the unprivileged Nginx
workers. The single server keeps its read-only root, persistent identity and
blob mounts, and its existing secret mounts.

The server joins the internal backend bridge and the dedicated direct-egress
bridge `198.18.132.0/29`. That bridge has IPv6 disabled and belongs only to
`teagramd`. Before a deploy stops public traffic, it installs and verifies host
INPUT drops for that whole egress subnet and the server's backend address
`198.18.130.253/32`. A root-owned systemd unit restores both rules before
Docker starts after a host reboot. This blocks the server from reaching host
services through either bridge; public outbound HTTPS remains available for
fixed Siteverify requests. The deploy probe runs inside the server's network
namespace and checks the host, LAN, private, CGNAT, link-local, tailnet and demo
bridge gateway addresses alongside public HTTPS and Siteverify.

The install script waits until the public client config exposes
`wss://demo.teagram.io/apiws` and the tracked API seeder is ready. It keeps the
edge stopped until it has closed the admin election, seeded and verified the
content, restored the demo settings, and verified the Turnstile gate.

## LXC prerequisites

The demo runs on a dedicated LXC host with its own network policy. Required
layout and policy:

- Root-owned checkout of the application on the `main` branch.
- Dedicated Debian 13 LXC guest with `limits.cpu=1`,
  `limits.cpu.priority=0`, `limits.memory=2GiB` and a 20 GiB root disk. This
  intentionally stays below the earlier 2-vCPU / 4-GiB guidance.
- Docker Engine and Compose v5.6.1. The bootstrap overlay uses
  Compose's `!override` merge tag.
- Bash, coreutils, curl, Docker CLI, Git, `grep`, jq, OpenSSL, Python 3, `flock`,
  and a running cron daemon (`crond`) on a UTC clock. The installers schedule
  both jobs in root's crontab and refuse to install without that daemon.
- A dedicated filesystem between 3 GiB and 4 GiB, mounted at
  `/srv/teagram-demo-blobs`. The aggregate upload store is a bind volume at
  `/srv/teagram-demo-blobs/data`; it must never fall back to the root disk.
- The data directory must be owned by uid/gid `65532`, mode `0700`:

  ```sh
  install -d -o 65532 -g 65532 -m 0700 /srv/teagram-demo-blobs/data
  ```

- The host firewall drops INPUT traffic sourced from `198.18.132.0/29` and
  `198.18.130.253/32`; deploy installs both exact rules and enables their
  root-owned systemd unit. The LXC is not joined to the tailnet. Do not expose
  `2443`, `2446`, Postgres or Docker.
- `teagramd` joins the internal backend network and its dedicated IPv4 egress
  bridge. It reaches public HTTPS directly, including Cloudflare's fixed
  `/turnstile/v0/siteverify` endpoint. There is no outbound domain allowlist,
  so the probe also confirms that private, CGNAT, link-local, host, bridge
  gateway and tailnet addresses remain unreachable from the server namespace.
- Run the demo's Cloudflare Tunnel connector in the demo LXC and route only
  `demo.teagram.io` to `http://127.0.0.1:8080`. The edge container publishes
  that origin on loopback only. The root serves the pinned Teagram Web private
  artifact after its first eligible master publication; before then it returns
  the plain status page with HTTP 200. `/teagram-config.json` provides the fixed
  demo server and auto-guest settings. The edge also serves the client
  discovery document and `/apiws`, returns 404 for `/admin`, and applies SPA
  fallback only to client routes. For
  `/apiws`, Nginx forwards Cloudflare's `CF-Connecting-IP` to teagramd's public
  WebSocket listener at `teagramd:2446`. The edge has fixed backend address
  `198.18.130.2`; the optional tailnet edge uses `198.18.130.5`. Teagramd trusts
  the header only from those two exact `/32` peers. The listener retains the
  public registration, origin and browser-only policy. MTProto TCP at
  `teagramd:2443` remains internal and socket-keyed. No server port is
  published on the host.
- Restrict the Cloudflare Tunnel and DNS configuration to `demo.teagram.io`.
  The public demo path does not serve the dev hostname or admin dashboard.

The public origin and discovery document advertise
`demo.teagram.io:443`; browser clients use the separate WSS endpoint. Discovery
CORS remains limited to `https://web.teagram.io`; WebSocket origin checks allow
both `https://web.teagram.io` and `https://demo.teagram.io`. The demo enables
`TG_PUBLIC_WEBSOCKET_BROWSER_ONLY=true`, so upgrades without an allowed Origin return
403 with `Teagram-Client-Policy: browser-only`. The app CSP keeps
the current web directives and restricts `connect-src` to the demo WSS origin
and Cloudflare Turnstile. Registration is open, the existing signup
limit remains five attempts per IP per hour, login-code logging is disabled,
and client uploads are enabled to support General photo posts. Uploads
remain bounded by the 500 KB per-file cap, 20 MiB per-account hourly byte
budget, and 256 MiB per-account lifetime storage cap.
Sticker and custom emoji pack imports are disabled (`TG_STICKER_IMPORT=off`);
catalogue packs remain available to install and send.

### Client-address, egress and deploy threat model

The assets are per-client rate-limit attribution, the demo host and its LAN and
tailnet, and the demo server's identity, Turnstile secret, auth-key encryption
key, database and public guest data. A forged client address can bypass or
collapse limits. A server compromise can use direct egress to exfiltrate
demo-only secrets or send traffic from the demo host's public address.

The public edge has fixed backend IP `198.18.130.2`; the optional tailnet edge
has `198.18.130.5`. Teagramd's non-empty Cloudflare source allowlist contains
only those `/32` values. It rejects missing, duplicate and malformed
`CF-Connecting-IP` values on the public WebSocket listener. Smoke coverage sends
an allowed `203.0.113.7` address through the public edge and checks the server
log attribution. A separate probe connects from another backend peer with a
forged header and verifies that teagramd ignores it and uses the socket peer.
The public edge points at `teagramd:2446`, whose separate policy keeps the
current registration setting, allowed origins and browser-only behavior.

Teagramd's dedicated `198.18.132.0/29` bridge is non-internal for public HTTPS,
IPv4-only and attached only to teagramd. The deploy installs persistent host
INPUT drops for that subnet and teagramd's backend address
`198.18.130.253/32` before it stops the existing stack. The probe runs inside
teagramd's network namespace and checks the host, LAN,
private, CGNAT, link-local, tailnet and each demo bridge gateway. It also checks
public HTTPS and Cloudflare Siteverify. The public egress policy does not
restrict destinations; it relies on the host bridge boundary and the fact that
the server makes no request to a client-supplied URL. Any future URL fetch needs
its own destination guard.

Deploy snapshots PostgreSQL and the current client config before replacing the
one server. After stopping ingress and the active server, it removes project
containers absent from the resolved Compose services and the retired server
container before reseeding; PostgreSQL remains running. It verifies the seed
endpoint at `teagramd:2443`, waits for the server health check, confirms the
Siteverify round trip, starts the edge and runs the public WebSocket smoke. If
the candidate health or smoke check fails,
the trap starts the previous pinned image with the same direct-egress bridge
and non-empty address allowlist, verifies seed and Siteverify, restores the
edge and confirms the demo serves again. Public guests can still forge Origin;
Origin is not authentication, and all demo data is public by design and removed
by the weekly wipe.

`prepare-env.sh` keeps the Turnstile site key in `.env` and writes the Siteverify
secret to `/var/lib/teagram-demo/secrets/turnstile-secret-key`. The merged demo
setup and deploy scripts provision a separate random QA bypass token at
`/var/lib/teagram-demo/secrets/turnstile-qa-bypass-token`; neither token is
printed. Both files are root-owned and group-readable only by runtime gid
65532. The Siteverify secret is mounted only into teagramd. The QA bypass is
mounted into teagramd and the isolated `demo-probe` service for the deploy-time
signup-action check; the probe never prints the token. The demo sets
`TG_TURNSTILE_HOSTNAMES=web.teagram.io,demo.teagram.io` and
`TG_ADVERTISE_DEMO_GUEST_SIGN_UP=true` so web.teagram.io advertises demo signup.
The opt-in dev tailnet overlay adds `teagram-dev.tailaa4918.ts.net` to the
Turnstile hostname allowlist so first-use guest signup works from the tailnet
page.
`TG_DEMO_GENERAL_CHAT_ENABLED=true` makes the API seed a single `General`
supergroup owned by `demo_seed_owner` and attempts to add new sign-ups as a
best-effort post-signup step. The seeder adds the precreated demo guest accounts
too, sets 10-second slow mode, and verifies the group after setup, weekly wipes,
and restarts. Guests join as ordinary members: they can send text, photos, and
bundled stickers, but cannot
change group details, pin messages, invite members, or delete another guest's
messages. Default rights also block polls, generic files, other media types,
and topic management while leaving text, photos, and stickers available.

General also enforces five messages per guest per minute and 30 per hour across
all server replicas, in addition to slow mode. Text and captions are limited to
1,000 Unicode characters. Repeating the same nonempty text or caption within 30
seconds is refused with a flood-wait response, including repeated photo bytes
and the same bundled sticker when the caption is empty. Guest creation already has a
five-attempt-per-IP-per-hour server limit; Turnstile remains enabled on public
sign-up.

General auto-join is best-effort after sign-up commits. A failed join is logged
without failing sign-up and affects only that guest, who may miss General until
the next weekly wipe resets and re-seeds the demo.

Run the owner-only moderation command from the demo LXC to remove a General
message or permanently ban an ordinary member. Both commands run with the
production Compose profile and connect directly to teagramd's internal MTProto
listener at `teagramd:2443`. Direct server endpoints are rejected:

```sh
sudo deploy/teagram-demo/moderate-general.sh delete-message MESSAGE_ID
sudo deploy/teagram-demo/moderate-general.sh ban-user GUEST_USERNAME
```

The weekly database wipe clears General history and the seed recreates the
group. No separate message-clear job runs between wipes.

`TG_UPLOADS_DISABLED=false` is persisted in `.env`; deploy preflight migrates
older prepared files to the approved value. `TG_STICKER_IMPORT=off` keeps users
from uploading new sticker packs, while bundled catalogue stickers remain
available to send. The same upload byte and storage caps apply to demo guests.
Bootstrap, weekly reseed and deploy stop the public edge listeners before
seeding. The server is recreated with production configuration, checked on its
private MTProto listener, and verified against Siteverify before the edges
start. The demo has one production server container and no host-published
server port.

### Demo upload limits

Client uploads may contain personal photos and documents. Their bytes first
occupy per-user temporary upload parts, then assembled file metadata and blob
objects; short-lived upload grants bind staged files to their owner. The demo
allows those upload RPCs so guests can send photos in General. There is no HTTP
file-upload route. Demo sticker import is off, and catalog sticker assets are
bundled rather than accepted from clients.

`messages.sendMultiMedia` accepts owner-bound grants created by
`messages.uploadMedia`; it carries no file bytes. Temporary parts and grants
keep their existing TTL; completed file reads still enforce file-location and
owner checks, and `upload.getFile` remains available for authorized media.
The API seeder uses the internal backend network. Bootstrap and weekly wipe
stop the public edges while the server is seeded and verified. The backend
network has no external route or published server port. LXC root and containers
already attached to that backend are trusted.

For an authorized browser QA run, a test harness can set the demo QA token in
the web client origin's local storage under the key
`__teagram_turnstile_qa_bypass_token` before starting guest signup. The client
uses that test-only path without rendering the widget; there is no user-facing
setting or UI. Without the token, normal Turnstile verification remains in
place. The bypass applies only to `auth.signUp`; it does not skip the demo's
signup IP limit or registration checks. Keep token values out of terminal
transcripts, CI output, browser recordings, and issue comments.

The demo is budgeted for 2 GiB: teagramd uses `GOMAXPROCS=1`,
`GOMEMLIMIT=320MiB` and a 448 MiB container cap. PostgreSQL is capped at 320 MiB with
128 MiB shared buffers, 4 MiB work memory and 64 MiB maintenance work memory in
the demo-specific `postgresql.conf`; the dev stack keeps its own larger profile.
The seed and probe containers are capped at 256 MiB. If a host-side image pull
or the API seed cannot complete within the LXC limit, report it here rather
than increasing the host allocation. The demo LXC never builds the server
image.
Successful main CI publishes
`registry.tailaa4918.ts.net/teagram-server/teagram-server-demo` from a hosted
runner joined to the tailnet, tagged with the tested commit SHA. The registry
requires no login. The SHA tag is only for registry organization: deploys use
the image digest recorded as an artifact on the successful main CI run, never a
tag lookup. The CI publisher's OAuth credentials, `ci-deploy` tailnet access,
registry write authority, and residual risks are documented in the
[demo image publishing threat model](image-publishing-threat-model.md).

For the first cutover from GHCR, leave Lima's bootstrap reference unchanged.
The deployment preflight validates the trusted tailnet candidate digest
without editing `lima.env`. Before pulling it, the rollout records the verified
running GHCR digest as Lima's active release, so a failed candidate pull leaves
reboot selection on the cached GHCR image. Keep that image on the host until
the rollout commits; rollback does not fetch it from GHCR.

## First install

Do not begin until the Dev deploy for the selected `main` commit succeeds and
that commit's `client-config` includes the approved WebSocket endpoint.

On a trusted workstation, download the digest artifact from that commit's
successful CI push run and copy its value for the host command below:

```sh
gh run download "$CI_RUN_ID" -R teagramhq/teagram-server \
  --name "demo-image-digest-$MAIN_SHA" --dir ./demo-image
cat ./demo-image/demo-image-digest.txt
```

Run as root on the demo LXC, passing that value as `IMAGE_DIGEST`:

```sh
cd /opt/teagram-demo
# Only on a new host with no prepared .env or Turnstile secret:
deploy/teagram-demo/prepare-env.sh
install -d -o 65532 -g 65532 -m 0700 /srv/teagram-demo-blobs/data
# Copy the sha256 digest from the demo-image-digest-<main-SHA> artifact of that
# commit's successful CI push run, then enter it here:
read -r -p 'Trusted CI image digest: ' IMAGE_DIGEST
deploy/teagram-demo/init-demo.sh "$IMAGE_DIGEST"
unset IMAGE_DIGEST
```

The prepared charlie host already has its `.env` and Siteverify secret, so do
not rerun `prepare-env.sh` there. The next merged init or deploy script creates
the QA bypass token once if it is absent. Existing `.env` files may omit
`TG_ADVERTISE_DEMO_GUEST_SIGN_UP` and `TG_DEMO_GENERAL_CHAT_ENABLED`; Compose
supplies the approved `true` defaults and validates the resolved values without
rewriting the secrets.

`prepare-env.sh` prompts for the demo-specific Turnstile site and secret keys,
then creates root-owned `.env` mode 0600 with the site key, the secret-file
path and two different random 64-hex runtime secrets. Both the Siteverify
secret and the generated QA bypass token are stored outside the checkout in
root-owned files with group 65532 and mode 0440, inside a root-owned mode 0700
directory. Compose file secrets are bind-mounted and ignore uid/gid/mode
remapping, so each file's runtime group must match the non-root server uid/gid
65532. The root-only parent directory keeps the host paths inaccessible to
other host users; only the server containers are granted the secret mounts.
`demo_require_env` creates the QA token once when absent, preserves it across
deploys and weekly resets, and validates its ownership and format. It safely
upgrades a prepared root:root 0600 Siteverify secret to the runtime-readable
mode before validation. The setup refuses to replace existing secrets. Keep
`POSTGRES_PASSWORD` and `TG_AUTHKEY_ENC_KEY` unchanged during deploys and weekly
resets. Never display `.env`, the Siteverify secret, or the QA token in logs or
terminal transcripts.

`init-demo.sh` validates that the blob path is on the dedicated size-limited
filesystem, that the volumes and blob directory are fresh, and that Compose
renders the exposure and storage contract. It pulls only the digest supplied
from the selected main CI run, verifies the OCI revision label and pulled
repository digest, and stores that digest with the selected server slot in a
root-only release file.
Compose uses that immutable digest for the API seed, server and maintenance
containers. It creates the RSA identity once, generates the discovery
document, runs migrations, and uses the existing
`blob-mode-state.py initialize-local` publisher to record the durable local
blob authority. It then creates the ordinary seed owner, fills and verifies
the demo through the internal client API, restores production settings, checks
Turnstile, and only then starts the edge listeners. It checks the loopback
discovery route, CORS, WebSocket handshake and admin 404. A failed partial
install keeps the public edge down; inspect the authority and containers
before retrying.

## Deploy path

The `Deploy.` workflow runs the dev server deploy and publishes a small
handoff artifact containing the exact tested SHA and CI run ID. On success,
the separate `Deploy demo.` workflow deploys that exact SHA to the public demo
and reports its own result. The demo deploy is disabled unless the `demo` GitHub
environment variable `TEAGRAM_DEMO_DEPLOY_ENABLED` is set to `true`.

The reusable dev deploy reads `TEAGRAM_DEV_TAILNET_ENABLED` from the same
GitHub environment. Unset or `false` keeps the existing configuration; `true`
adds a separate Nginx listener on `127.0.0.1:8081` and allows
`https://teagram-dev.tailaa4918.ts.net` only on the dev server. The public
demo workflow does not read this variable. The listener uses a dedicated
bridge without outbound masquerading and reaches teagramd's public WebSocket
listener through the private backend network. Its trusted forwarded-IP hop is
the dedicated bridge gateway `198.18.134.1`, verified by the Compose policy test. After the dev deploy is
verified, the host's `tailscale serve` can be pointed at that loopback port.
The tailnet edge serves its own Web bootstrap config and discovery document so
the Web client finds `/apiws` on the tailnet host. The deploy persists the chosen
tailnet setting under `.state/teagram-demo`; weekly maintenance uses it when it
recreates a server container without a deploy environment variable.

When the dev deploy is unavailable, `Deploy demo.` also accepts a manual
dispatch with an issue key. It deploys only the current `main` SHA after that
SHA has a successful `CI` push run; the normal demo preflight, database backup,
health checks and rollback still apply.

### Direct demo deployment threat model

The protected assets are the public demo's release integrity and availability,
demo account and message data, and the Tailscale and SSH credentials that reach
the demo host. A GitHub user with repository write access can manually dispatch
this workflow ([GitHub documentation](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/manually-run-a-workflow)).
The required issue key is for run attribution; its format check does not grant
or restrict deployment access. The current `demo` environment allows
deployments from the selected `main` branch and has no required-reviewer rule,
so that branch policy limits which ref can access environment secrets but does
not require a second person to approve a run ([environment protection rules](https://docs.github.com/en/actions/reference/workflows-and-actions/deployments-and-environments)).

The workflow rejects a direct run whose ref is not `main`, then requires its
commit to equal the current `main` SHA and finds a successful push `CI` run for
that exact SHA. It takes the image digest from that run and only publishes the
current live web artifact after its source and content checks pass. The workflow
token has read-only repository and Actions permissions. The `demo` environment
holds the Tailscale OAuth credentials and dedicated deploy key; a deployment
also requires `TEAGRAM_DEMO_DEPLOY_ENABLED=true`. The SSH key is restricted to
`forced-command.sh` with no shell, forwarding or PTY, and the script accepts
only a main-branch server SHA with its image digest or the separately verified
web artifact release. The host deploy path takes a database backup and rolls
back the active server release on failure. These controls constrain what a
dispatch can release, but an authorized writer can deploy any current `main`
commit that passes CI. A compromised authorized account, workflow runner,
trusted main change or deployment credential could still affect the public demo
or expose demo data; this workflow does not deploy to the production server.

Before enabling it, configure the `demo` GitHub environment with:

| Name | Kind | Value |
|---|---|---|
| `DEMO_DEPLOY_HOST` | variable | `100.100.162.10` (charlie's tailnet address; SSH forwards to the LXC) |
| `DEMO_DEPLOY_PORT` | variable | `2223` |
| `DEMO_DEPLOY_KNOWN_HOSTS` | variable | Pinned SSH host key line for `[100.100.162.10]:2223` |
| `DEMO_DEPLOY_SSH_KEY` | secret | Dedicated key forced to the demo deploy command |
| `TEAGRAM_DEMO_DEPLOY_ENABLED` | variable | `true` only after host setup and first install |

Make the Tailscale OAuth client ID and secret available to the `demo`
environment as well, unless they are repository-level secrets.

The key's `authorized_keys` entry must have no shell, forwarding or PTY access:

```text
command="/opt/teagram-demo/deploy/teagram-demo/forced-command.sh",restrict ssh-ed25519 <public-key> teagram-demo-deploy
```

`forced-command.sh` accepts the full commit SHA and trusted server image digest,
then separately accepts a bounded web archive tied to the current demo
checkout. It fetches `origin/main`, rejects non-main revisions and skips stale
server deploys. `Deploy demo.` downloads the server digest from the successful
server CI run named by the handoff artifact. The read-only web resolver reads
the current `mtproto-target.json`, validates its full source SHA and artifact
digest, then requires a successful `master` publication run and an available
matching artifact from `.github/workflows/private-artifact.yml`. It reads the
manifest again after those checks and fails if the live identity changed during
resolution. There is no checked-in web pin or cross-repository write credential.
All resolver requests, including redirects, require HTTPS to `api.github.com`
or `web.teagram.io`; JSON responses are limited to 1 MiB.
At deployment time a separate secret-free job resolves the live publication,
checks out its source, and rebuilds it with `build-web-artifact.sh`, which
requires the result to reproduce the published digest. It uploads the archive
and SHA-256 sidecar to the current demo deploy run, so a publication after the
server CI run can still be deployed. The credentialed deploy job downloads
that archive, verifies its checksum and streams it to the LXC. If the live
identity changes during the rollout, the web deployment fails closed. The
forced command checks the release identity against the current live publication,
fetches the reviewed target and public key at its source commit, verifies the
key hash and Telegram fingerprint, and requires the staged manifest's endpoint
and fingerprint to match. The LXC recomputes the artifact content digest before
activation. It never installs Node or builds the web app. The web source commit
and artifact digest are stored in `.state/teagram-demo/active-release.json`. A PR workflow
cannot influence the server image digest by overwriting the package's SHA tag.
`deploy-main.sh` pulls only the supplied server digest and checks both its
repository digest and revision label before touching the database. It revalidates
the blob authority and running containers, then takes and validates a root-only
PostgreSQL dump while the existing server and public edges keep running. It
applies migrations, stops both edge listeners and the one server, seeds over
`teagramd:2443`, then starts the pinned image and waits for its health check.
It verifies seed and Siteverify, runs the egress isolation probe inside the
server's network namespace, starts the edge listeners, runs the public smoke,
and atomically records the release. A failed health or smoke check
restores the previous image under the same direct-egress bridge and non-empty
address allowlist, verifies it, and then reopens the edges. Lima retains its
separate `lima/deploy-main.sh` flow. Both deployments keep the running demo
image and the two previous successful releases; removal is by image ID, scoped
to the demo repository, and skips any image still referenced by a container.

Before a deploy, the public Nginx config is syntax-checked in a disposable
networkless container, so its fixed backend address is not allocated during
preflight. Its Compose configuration hash and directory mount are also verified.
Nginx config is mounted as a directory so a checkout can replace
`nginx-config/nginx.conf` without leaving the edge container pinned to the old
file inode. A config-only change is syntax-checked and applied with Nginx's
graceful reload; old workers drain existing requests and WebSockets.

The root-owned `.state/teagram-demo/web-publication.json` records the installed
publication run and a high-water mark. On first use, the existing release is
resolved against its successful upstream publication before a baseline is saved;
if that evidence is unavailable, deployment fails closed. A verified newer run
reserves its watermark before activation, including when activation later fails.
The adjacent `web-publication.json.guard` prevents a missing state file from
silently resetting the watermark; preserve both files together in backups.
The same installed run is a no-op, while an older run is rejected. To roll back,
first make the desired older publication live upstream, then dispatch `Deploy demo.`
on `main` with an issue key and `web_rollback_run_id` set to that publication's
exact upstream run ID. The host independently
verifies that this is an in-progress, explicitly marked manual dispatch whose
main-ref and issue validation succeeded; ordinary automatic deploys cannot request
rollback. A failed activation restores the previous web link and keeps the
watermark, so an interrupted newer publication can be retried safely.

The first deploy that changes the existing single-file mount to this directory
layout recreates the only edge container once. That migration briefly interrupts
requests and drops active WebSockets at the public demo origin. This one-time
interruption is accepted for the weekly-wiped demo. Afterward, normal Nginx
config updates reload gracefully without recreating edge. If the server rollout
fails, the previous Nginx config is restored inside the mounted directory and
gracefully reloaded.

On a failed server health check or public smoke, the new server stops and the
previous pinned image is recreated with the same direct-egress bridge and
address trust allowlist. Candidate-compatible seed and Siteverify probes check
the restored legacy image, and public smoke must pass before the edges reopen.
After a verified rollback, the forced-command wrapper preserves the requested
checkout so the mounted direct-proxy Nginx config remains available on reload
and restart, while the deployment still reports failure. The deploy preserves
the migrated database and validated dump
instead of restoring an online snapshot that could discard writes accepted
during rollout. Keep schema changes backward-compatible with the previous
server for this rollback path.
The dump and metadata remain under `.state/teagram-demo/backups/` until the
weekly wipe.

## Agent operations menu

The separate `multica-daemon@delta` root key is restricted to
`/usr/local/sbin/teagram-demo-ops`. It accepts `hostname`, `live`, `ps`,
`env-names`, `fingerprints`, `logs <RFC3339-UTC>`, and `run`. The `run` verb
fetches `origin/main` and executes only an executable
`deploy/teagram-demo/ops/<name>.sh` blob from that commit. The menu
does not accept shell commands. The charlie `DEMO_DEPLOY_SSH_KEY` remains bound
to `forced-command.sh`; demo deploys still send a tested SHA and image digest.
Lima authorizes the same key for `root` only on its separate port 2223 listener
with `PermitRootLogin forced-commands-only`. The key uses
`restrict,command="/usr/local/sbin/teagram-demo-deploy"`, and the listener's
`ForceCommand` points to that wrapper. It reads `SSH_ORIGINAL_COMMAND` and
revalidates the fixed command contract before dispatch.

After the installer commit is on `main`, stream that reviewed installer from
a trusted checkout to the demo LXC. It fetches and verifies the requested main
SHA before writing:

```sh
set -e
git show <main-sha>:deploy/teagram-demo/ops/install-teagram-demo-ops.sh |
  ssh -T teagram-demo 'sh -s -- check <main-sha>'
git show <main-sha>:deploy/teagram-demo/ops/install-teagram-demo-ops.sh |
  ssh -T teagram-demo 'sh -s -- apply <main-sha>'
```

The installer changes only the `multica-daemon@delta` line. Before replacing
it, it saves and verifies `authorized_keys` under the root-only
`/var/backups/teagram-demo-ops/` directory. Restore that saved file from a
separate root channel if the menu must be rolled back. The Gatus definitions
in `gatus.yaml` are HTTPS probes and do not use an SSH key.

### Live demo Turnstile operations

The `turnstile-signin-on` and `turnstile-signin-off` procedures still depend on
the legacy helper loaded by `deploy-main.sh` and `init-demo.sh`. This dependency
remains until its replacement lands. The procedures change only
`TG_TURNSTILE_SIGNIN_ENABLED` in the demo `.env`. They use the
`ROLLOUT_RUNNER_ADDED_ENV` path for the first assignment and the
`ROLLOUT_RUNNER_CHANGED_ENV` path for later boolean changes. Each change saves
the prior root-only `.env` under
`/var/backups/teagram-demo-turnstile-signin/`, validates the rendered Compose
settings and redeploys the active tested image through `deploy-main.sh`, which
takes a database dump and waits for server health and public smoke. Signup
keys, signup advertisement and verification remain unchanged. Use these menu
commands to disable or restore the signin challenge:

```sh
ssh -T teagram-demo 'run <main-sha> turnstile-signin-off'
ssh -T teagram-demo 'run <main-sha> turnstile-signin-on'
```

If a deployment fails, the script restores the prior `.env` snapshot and
redeploys that flag state. It never prints Turnstile key values.

The reviewed rotate-turnstile-qa-bypass-token operation snapshots the old
token under the root-only /var/backups/teagram-demo-turnstile-qa-bypass
directory, atomically installs a new random token with the existing runtime
ownership and mode, then stops the edge listeners and recreates the single
server with its current pinned image. It verifies Siteverify and public smoke
before reopening the edges. If a health, Siteverify or smoke check fails, the
operation stops the server and edges. The old container can retain the old
token because its bind mount may pin the prior file inode. If the server stop
cannot be confirmed, the operation reports that the old token may still be live
and leaves the compromised token snapshot untouched. Rerun the reviewed
operation to generate another fresh token; never restore the snapshot, because
the old value is compromised. The operation prints only the snapshot path,
token length and server readiness. Run it from its
reviewed `main` commit:

```sh
ssh -T teagram-demo 'run <main-sha> rotate-turnstile-qa-bypass-token'
```

After rotation, an authorized workspace admin must copy the new value into
QA's existing audited custom_env entry without printing it. QA should read
TEAGRAM_DEMO_TURNSTILE_QA_BYPASS_TOKEN inside its Playwright Node process and
pass it directly to page.evaluate for localStorage setup. Do not expand it in
a shell command, echo it, list the process environment or log it.

### QA bypass token threat model

The token bypasses Turnstile for demo signup, so anyone who obtains it can
create demo accounts without that challenge. It is mounted only in the
isolated probe service, which verifies signup enforcement; seed and moderation
commands do not receive it. Production owner moderation reuses the root-only
MTProto session created by the private seed flow instead of bypassing the
sign-in challenge. Treat the active token and its root-only recovery snapshot
as secrets. Demo host root can read both; the server and isolated probe
service can read the mounted token as gid 65532. An authorized workspace admin
transfers the new value into QA's audited custom_env entry, where the QA
runtime is an intentional consumer. Keep it out of shell history and
snapshots, CI output, logs and comments; QA reads it only from `process.env`
and must not log it. The secret mount and runtime variable are demo-only;
production has no bypass-token mount or configured token. Never restore the
old snapshot because the old value is compromised. The owner session is a
separate moderation credential: host root and the root-run `demo-seed`
container can read it, and it must not be copied to QA or emitted in logs.

After enabling public signin, verify signin and signup challenges from the
public web origin with
`go run ./deploy/teagram-demo/turnstile-signin-probe.go active`. The probe reads
only `TEAGRAM_DEMO_TURNSTILE_SITE_KEY`; it sends an invalid phone number and
prints the challenge family with the site key redacted. The enable/disable ops
script also requires TCP timeouts to the documented tailnet host, demo-host
LAN address and LAN router before reporting success. If the public signin probe
fails, disable signin with
`ssh -T teagram-demo 'run <main-sha> turnstile-signin-off'`. Verify the rollback
with `go run ./deploy/teagram-demo/turnstile-signin-probe.go disabled`.

Do not use `docker compose down -v`. The named `pgdata`, `tgkey`, `tgblobs` and
`erasure_journal` volumes have independent lifetimes; especially, removing
`tgkey` changes the server fingerprint and invalidates existing client
authorizations.

## Weekly reset

`wipe-weekly.sh` drops and recreates only the `teagram` database and removes
all files below the capped blob mount. It preserves the `tgkey` volume, the
encryption keys and the RSA public identity, then runs migrations and seeds
through the private API path while the public edges and server are stopped.
It creates the ordinary `demo_seed_owner` account through
`teagramd admin create-user` to close the first-admin election before seeding.
Its freshly generated password is kept in the root-only
`/var/lib/teagram-demo/secrets/seed-owner-password` file. The private seed
flow stores the owner authorization in the root-only
`/var/lib/teagram-demo/secrets/seed-owner.session` file before production
sign-in Turnstile is restored. After the seed reports all expected handles
through the API, the wipe recreates teagramd with production egress and
Turnstile settings, requires a bare sign-up probe to return
`RECAPTCHA_CHECK`, and only then starts the public edge listeners.

## Public guest account threat model

`autoGuest=true` removes signup friction on the public demo, so an anonymous
internet user can create a guest identity and use the public messaging and file
APIs. The primary abuse risks are automated account creation, spam, attempts to
consume shared CPU, connection and storage capacity, and content that users
should not treat as private. Demo accounts and their data are visible to the
server operator, are not suitable for sensitive information, and are removed
with the database and blob files during the weekly wipe.

Signup requires a valid Cloudflare Turnstile `signup` challenge before the
server charges its per-client-network limit of 5 signup attempts per hour.
Authentication code requests are limited to 10 calls per network per hour and
20 target phone numbers per network per 24 hours. Unauthenticated connections
are capped at 64 per client network and 1,024 per server process, with a
120-second lifetime. Per-account limits are 60 message sends per minute,
20 MiB uploaded per hour, and 256 MiB stored. Each file is capped at 512,000
bytes (`TG_UPLOAD_MAX_BYTES` overrides the 16 MiB base setting). Sticker
imports are disabled, and the HTTP admin paths return 404.

These are application-level abuse limits, not a global DDoS boundary. An
attacker with many source networks can distribute signup and connection load;
users behind the same carrier NAT or corporate egress can also share and exhaust
a per-network bucket. Resource limits bound the local blast radius but cannot
guarantee availability under a distributed flood. Turnstile and rate limits do
not make guest content private or retained: users should expect account, message
and file data to be inspectable by the operator and erased by the weekly reset.

## Stack data-retention threat model

MAIN-2203 covers sign-up, auto-join, seeding and scheduled activity; this
section covers the demo stack's storage and deploy backups. Demo users control
account, message and uploaded-file data. A stale copy can recover that data
after the live service has been wiped.

The retained copies are the `teagram` database in `pgdata`, uploaded files in
`tgblobs`, and deploy snapshots under `.state/teagram-demo/backups/`. Each
online PostgreSQL snapshot is an unfiltered copy of the live database and can
contain sign-up, account, authentication and message data. The dump is not
encrypted separately by the stack. Snapshots also contain rollback metadata,
including the prior client configuration. The backup root and each snapshot
directory are root-owned mode `0700`; dump and metadata files are root-owned
mode `0600`. Direct filesystem access is therefore limited to LXC root, but
the Docker daemon and privileged Incus or host administrators can also read
or copy these files. The forced CI deploy key has no shell, forwarding or PTY
and accepts only a commit SHA; it cannot browse or download the backup tree.

There is no per-deploy expiry. Successful deploys, failed rollouts and
incomplete backup attempts retain their backup directories until the next
successful weekly wipe, scheduled for Sunday 03:00 UTC with up to 15 minutes
of randomized delay. If preflight or pruning fails, the wipe aborts before
changing the database or blobs and backups remain in place. After preflight
and stopping writers, the wipe removes every entry under the backup root
before dropping the live database and clearing blobs. It never restores a
pre-wipe snapshot. This is filesystem deletion, not verified cryptographic
erasure; the stack does not establish retention for host-level snapshots or
copies outside the LXC. Do not keep such copies beyond the same weekly
erasure window. The `tgkey` volume and `.env` keys preserve server identity
and encryption; they are not user content and must not be removed or exposed.

Docker logs are size-bounded but are not cleared by the wipe, so application
and deploy logs must not contain message bodies, authentication tokens or
passwords.

### Auth-key unbind diagnostic logs

The demo enables `TG_LOG_AUTH_KEY_UNBINDS` on its server. Each event
contains the operation, reason, outcome, numeric auth-key ID and, when known,
numeric user ID. These identifiers can correlate authorization events and link
them to a demo account, so treat the entries as sensitive account data even
though they contain no auth-key bytes, tokens, passwords, phone numbers, IP
addresses or message content. The IDs are correlators, not login credentials.

LXC root and Docker daemon administrators can read the raw container logs. The
separate `multica-daemon@delta` root key is restricted to the operations menu;
its `logs` command can return at most 200 lines per running `teagramd` or
container since a requested UTC timestamp. The CI deploy key is
restricted to the deploy command and cannot invoke that log reader. Limit
host/Docker administration and the operations key to trusted demo operators.
Compose uses Docker's `json-file` driver with `max-size=10m` and `max-file=3`
per container. This is a size limit, not an age limit: quiet logs can outlive
the weekly database wipe, which does not clear Docker logs. The stack
configures no external log forwarder; any exported or forwarded copy needs the
same access controls and an explicit retention limit.

The seed script interface is:

```sh
deploy/teagram-demo/seed-demo.sh --seed \
  --endpoint teagramd:2443 \
  --owner-username demo_seed_owner \
  --owner-password-file /var/lib/teagram-demo/secrets/seed-owner-password
deploy/teagram-demo/seed-demo.sh --verify-seed \
  --endpoint teagramd:2443 \
  --owner-username demo_seed_owner \
  --owner-password-file /var/lib/teagram-demo/secrets/seed-owner-password
deploy/teagram-demo/seed-demo.sh --verify-turnstile --endpoint teagramd:2443
```

The seed endpoint is available only on the demo's internal Docker network. The
Turnstile probe uses the internal MTProto listener directly. The seed and verification
modes use the client API; they do not write account data with SQL. Ten fictional
accounts include the ordinary seed owner. Nine generated
passwords are stored in `/var/lib/teagram-demo/secrets/demo-accounts/` as a
root-owned mode 0600 JSON inventory under a root-owned mode 0700 directory.
After a weekly database wipe, the accounts receive fresh random passwords;
password values never appear in process arguments, environment variables,
logs, or this checkout. The seed owner also has a root-owned mode 0600 MTProto
session at `/var/lib/teagram-demo/secrets/seed-owner.session`. The private
seed flow creates it while the sign-in challenge is disabled; moderation
reuses it directly after production Turnstile is enabled. It is cleared
whenever the demo database is reset, and moderation fails closed if it is
missing or no longer authorized. The seed container mounts only the client
config and credential files it needs, has no database credentials, and runs
on the internal backend network with a read-only root filesystem apart from
its narrowly scoped credential mounts.

`test-seed-compose.sh` runs a second seed pass against the private Compose API
and checks that verified marker counts and search results stay stable. It also
checks that the stored wipe generation survives a server restart; the weekly
wipe passes the previous value so the test confirms a fresh database changed
it before the public edge starts.

Before reopening the public edge, the weekly wipe also runs
`test-general-moderation-compose.sh`. It prepares a temporary short-handle
session and post on the private seed endpoint, then recreates the active server
with the sign-in Turnstile value already configured in `.env` and runs both
moderation commands against the internal server endpoint. The smoke works with sign-in Turnstile
enabled or disabled because its sessions are established on the private seed
listener first. When the configured gate is enabled, the separate Turnstile
probe checks both sign-in and sign-up enforcement through the API; with the
sign-in gate disabled, it still verifies sign-up enforcement. The test verifies
the post is gone and the banned guest cannot rejoin, then removes the temporary
post and session before the edge listeners start.

## Scheduled activity

Scheduled activity is disabled until explicitly installed. From
`/opt/teagram-demo`, enable it with one command:

```sh
sudo deploy/teagram-demo/install-activity.sh
```

The root crontab runs it every ten minutes; output is appended to
`/var/log/teagram-demo/activity.log`. Each run uses
the seeded `demo_ren` account to post one fixed fictional message in the
`river` megagroup (`teagramdemoriver`). The root-owned settings file at
`/etc/default/teagram-demo-activity` can select `river`, `garden`, or
`workshop`, and set a limit from 1 to 6 posts per hour and a minimum interval
of at least five minutes. The client checks the resolved peer is one of those
seeded megagroups before sending. It does not reply or mention anyone.

The activity session and persistent rate limit live in
`/var/lib/teagram-demo-activity`, outside the weekly wipe. The runner bind-mounts
the seed's root-only account inventory read-only into the one-off activity
container for each run. It refuses to start if that file is missing, a symlink,
or not root-owned mode 0600. Images built before the activity lock protocol
label require mode 0400, so the runner makes a private copy under `/run`, mounts
that copy read-only, and removes it when the run exits. The password is not
passed in arguments, environment variables, or logs. The activity container can
reach only the internal backend network and has no database credentials.

### Activity credential threat model

The protected asset is the seeded guest account inventory at
`/var/lib/teagram-demo/secrets/demo-accounts/inventory.json`. The activity
container runs as uid 0 and can read the entire inventory, including passwords
for accounts other than `demo_ren`; the read-only bind mount prevents writes but
does not hide its contents. The host's root account and Docker daemon are
trusted. A compromised activity process or image can use those demo accounts
against the private API and can modify the mounted activity session and rate
state, but it has no database credential or published port. Dropping container
capabilities, using a read-only root filesystem, and limiting it to the
internal backend network reduce host access but do not protect mounted data
from the container itself.

The inventory remains root-owned mode 0600 on the host between runs and is
rewritten with fresh random account passwords during each weekly reseed. For an
older image, the host creates a root-only mode 0400 copy under `/run` for the
duration of the run and removes it on exit; the container sees either inventory
mount as read-only. Each activity container is one-off and removed after its
run. The activity MTProto session is stored separately in
`/var/lib/teagram-demo-activity/session.json` and remains on the host across
wipes, but the database reset invalidates that session and the next activity
run removes it before signing in with the newly seeded password. A compromise
of host root or the Docker daemon crosses this boundary and can read both the
inventory and persisted session.

The weekly wipe and activity share `/var/lib/teagram-demo-activity/wipe.lock`;
they also coordinate through the legacy `activity.lock` so manually installed
systemd wipes remain safe during migration. The current wipe holds both locks
exclusively for the reset. Each activity run holds both shared locks through
container exit and skips without waiting if either is busy. The wipe waits up to
20 minutes for an in-flight activity run; if that run is still going, the wipe
fails before it stops any public path or deletes any data. Current images use
`container-activity.lock` to prevent overlapping posts. For a legacy image, the
runner mounts that same lock file at the old `activity.lock` container path,
allowing the host to retain the shared lock that blocks an older systemd wipe.
An old wipe service that cannot create `wipe.lock` under its read-only
filesystem uses the existing `activity.lock`.

The three content broadcast channels each contain 32 posts, including text,
replies, a generated photo, a poll, and a reserved `.invalid` link. The welcome
channel has the pinned weekly-wipe note. Three public groups contain fictional
conversations and pinned messages. A sample private note between two demo
accounts carries a reaction because the server currently supports reactions on
user and basic-chat messages, not channel messages.
The fresh `demo_searcher` account verifies that every public channel and group
appears in search without joining it. Avatar and landscape JPEGs are generated
deterministically in `cmd/demo-seed/assets.go`; no remote image or external
license is involved. The temporary seed Compose overlay disables Turnstile,
uses bounded signup/code limits, and disables the message-send rate limit only
while the edge listeners are down. Production Compose settings are restored
before the edge can start.

The root crontab runs the wipe at 03:00 UTC every Sunday, and its output is
appended to `/var/log/teagram-demo/weekly-wipe.log`. Install it only after the
tracked, executable `deploy/teagram-demo/seed-demo.sh` supports `--check` and
seeds the demo through the API:

```sh
cd /opt/teagram-demo
deploy/teagram-demo/install-weekly-wipe.sh
```

The installer refuses to schedule the wipe without that seed command or without
a running cron daemon, and reinstalling keeps exactly one crontab line for it.
Check the last run in `/var/log/teagram-demo/weekly-wipe.log`; manually
triggering the wipe is a destructive reset of public demo content.
After a reviewed fix is deployed, run the wipe in the foreground; it reports
its own exit status and verification line:

```sh
ssh -T teagram-demo 'run <main-sha> weekly-wipe'
```

## Monitoring

`gatus.yaml` supplies the `teagram-demo` group checks for upstream health, the
discovery JSON, the WebSocket listener and the public admin 404, including TLS
expiry. The deploy-time probe checks direct public HTTPS and Siteverify from
teagramd's network namespace. The host firewall unit protects both demo bridge
paths across reboots. All running services use bounded container logs.
Merge these endpoints into the existing Gatus status page and attach the alert
provider already configured there. The alert provider credentials live outside
this repository, so the snippet does not invent a provider name or secret.
