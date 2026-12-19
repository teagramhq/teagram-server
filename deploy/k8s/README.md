## Alpha cluster and deployment access

The `teagram-k3s` cluster was provisioned on alpha by MAIN-3278. The former
application `teagram` LXC has been deleted after its database dump and key
archive were copied to the external backup drive. Do not rerun the old
Compose-to-k3s cutover or configure application routes on an LXC host.

`Deploy.` is owned by MAIN-3281 (#1126). GitHub Actions joins the tailnet with
the `k3s-prod` OAuth client tagged only `tag:k3s-deploy`. Its namespace-scoped
`KUBECONFIG` targets `https://teagram.tailaa4918.ts.net:6443`; the in-cluster
Tailscale device forwards raw TCP to `kubernetes.default.svc:443`, so TLS ends
at kube-apiserver. The cluster CA is pinned in the kubeconfig, so a server
presenting another certificate fails TLS verification before Kubernetes gets
the bearer token. The workflow requires the repository variable
`K3S_TAILNET_API_READY` to be `true`. The one-time cutover and first `Deploy.`
succeeded in MAIN-3829; keep the variable enabled for normal releases.

Admin access is `sudo incus exec teagram-k3s -- k3s kubectl` on alpha. The
bootstrap never exports a cluster-admin kubeconfig. Normal releases use only
the namespace-scoped deployment credential. Other `kubectl` examples below
are for authorized administrators, never the agent host.

The alpha bootstrap also installs the `teagram-agent` ServiceAccount, Role,
RoleBinding, and pod-delete admission policy. These objects are
inert because no token is minted for `teagram-agent`.
No agent holds a Kubernetes API token.

`bootstrap-alpha.sh` provisions only the k3s host and namespace access. It does
not read application values or keys from the deleted `teagram` LXC and does
not create workload ConfigMaps or Secrets. Restore those resources from the
external secret and configuration store listed below before applying `prod/`.
The bootstrap does not configure alpha Tailscale Serve, Incus API or SSH proxy
devices, or an SSH operations menu.

On a migration from the previous alpha API endpoint, the bootstrap preserves
the old tailnet IPv4 SAN, adds the cluster device DNS SAN, rotates the k3s
dynamic listener certificate served on port 6443, and verifies that certificate
against the cluster CA and endpoint DNS before updating the namespace-scoped
deploy kubeconfig. It backs up the old k3s service unit at
`/etc/systemd/system/k3s.service.pre-main-3607`. To roll back, restore that
unit, run `systemctl daemon-reload`, and restart k3s; the certificate may keep
the added DNS SAN. Run these commands on alpha:

```sh
sudo incus exec teagram-k3s -- install -o root -g root -m 0600 \
  /etc/systemd/system/k3s.service.pre-main-3607 \
  /etc/systemd/system/k3s.service
sudo incus exec teagram-k3s -- systemctl daemon-reload
sudo incus exec teagram-k3s -- systemctl restart k3s
```

To roll back only agent access after bootstrap, run this whole block in one
shell. It deletes the ServiceAccount first, then removes its RoleBinding and
admission protection:

```sh
set -euo pipefail
sudo incus exec teagram-k3s -- k3s kubectl delete serviceaccount teagram-agent \
  --namespace teagram --ignore-not-found
sudo incus exec teagram-k3s -- k3s kubectl delete rolebinding teagram-agent \
  --namespace teagram --ignore-not-found
sudo incus exec teagram-k3s -- k3s kubectl delete \
  validatingadmissionpolicybinding teagram-agent-pod-delete --ignore-not-found
sudo incus exec teagram-k3s -- k3s kubectl delete \
  validatingadmissionpolicy teagram-agent-pod-delete --ignore-not-found
sudo incus exec teagram-k3s -- k3s kubectl delete role teagram-agent \
  --namespace teagram --ignore-not-found
```

This removes the unused agent access objects without changing workloads or
their data. Reverting the code and rerunning the bootstrap restores those
objects without minting an agent token.

The deploy job cannot update its own Role. When its allowed resource kinds
change, reapply `deployer-access.yaml` from the reviewed checkout on alpha
before the next release; the workflow checks the permissions required for
backup and rollback before creating any resources:

```sh
sudo incus exec teagram-k3s -- k3s kubectl apply --filename=- \
  < deploy/k8s/deployer-access.yaml
```
## Kustomize layouts

`base/` contains the single-replica teagramd, PostgreSQL, and RustFS workloads,
the RustFS initialization and Atlas migration Jobs, the link landing and
selector services, the Cloudflare Tunnel connector, the in-cluster Tailscale
proxy, and the default-deny teagramd ingress policy. `prod/` pins application
images by digest. `ci/` supplies disposable runtime settings, replaces
cloudflared with a local probe pod, and disables the real Tailscale proxy so
CI never registers a production tailnet device. `bootstrap/` contains a
separate, explicitly applied first-install Job for the server RSA identity; it
is not included in the production workload overlay.

Read the [Kubernetes server-identity threat model](identity-threat-model.md)
before bootstrapping, backing up, restoring, or replacing that identity.
The [alpha cutover threat model](cutover-threat-model.md) is retained as
historical context only; the Compose cutover and its listeners are retired.
Read the [deploy credential threat model](deploy-token-threat-model.md) before
storing, using, or rotating the production kubeconfig. The bootstrap enforces
the Pod Security `baseline` profile on `teagram` and verifies it rejects a
privileged `hostPath` pod.
The [agent access threat model](agent-access-threat-model.md) is historical only.
Its token minting and agent-host API instructions are obsolete and must not be
followed; agents do not mint or use `teagram-agent` tokens.
Read the [public user-invites threat model](public-user-invites-threat-model.md)
before changing the public invite-registration policy or investigating invite
abuse.

The migration Job name includes the first 16 characters of its image digest,
so each pinned release gets a new Job instead of attempting to mutate an
immutable completed Job. `prod/kustomization.yaml` pins the required migration
version with its image digests. The base `migration-version` may remain at an
earlier migration while a new migration is being developed; CI checks that it
names a migration that exists, rather than requiring every migration PR to edit
`deploy/k8s/`. The production validator checks that the required version matches
the newest migration in the pinned migration image and that this image contains
every migration, with identical contents, present in the pinned teagramd image.
The CI workflow sets its disposable overlay to the newest migration before
rendering and applying it, so teagramd waits until that migration has run.

After a migration merges and CI publishes the corresponding images, update the
production teagramd, migration and mc-init image digests, required migration
version, migration Job name, and `prod/source-revision` together. The production
pin check must pass before applying that overlay. The retired Compose cutover
does not select images or modify the live database.

`teagramd-erasure-journal` is a standalone PVC in `base/`, referenced by the
teagramd pod template. It does not change the StatefulSet's immutable
`volumeClaimTemplates`, so `key-data`, `legacy-blobs`, and `blob-mode` remain
untouched. The normal `Deploy.` server dry run and apply create the claim with
the deployer's existing PVC permissions; `rollout undo` restores only the
StatefulSet revision and leaves the journal PVC in place.

The production overlay expects these namespace-scoped resources to be restored
from the external secret and configuration management before it is applied.
The bootstrap deliberately leaves them untouched:

| Resource | Required keys or values |
| --- | --- |
| `teagramd-runtime` ConfigMap | `TG_PUBLIC_LINK_PREFIX`, `TG_ADVERTISE_ADDR`, `TG_MEDIA_KEY_CURRENT`; optional `TG_PREVIOUS_PUBLIC_LINK_PREFIXES` |
| `link-edge-runtime` ConfigMap | `TG_INVITE_WEB_SIGNUP_URL`; optional `TG_INVITE_DESKTOP_URL` |
| `postgres-credentials` Secret | `POSTGRES_PASSWORD`, `TG_POSTGRES_DSN` |
| `rustfs-credentials` Secret | `RUSTFS_ACCESS_KEY`, `RUSTFS_SECRET_KEY` |
| `teagramd-blob-credentials` Secret | `TG_BLOB_S3_ACCESS_KEY_ID`, `TG_BLOB_S3_SECRET_ACCESS_KEY` |
| `teagramd-media-keys` Secret | Current key file `1.key` and any retained key versions |
| `teagramd-admin` Secret | `TG_ADMIN_TOKEN_HASH`; optional `TG_ADMIN_ORIGIN` |
| `teagramd-turnstile` Secret | `secret-key`, mounted read-only at `/run/secrets/teagramd-turnstile/secret-key` with mode `0440` |
| `cloudflared-token` Secret | `token` |
| `tailscale-auth` Secret | `authkey`; one-use auth key supplied through the external secret store |
| `teagram-tailscale-state` Secret | Persistent node state created once by the access installer |
| Agent access | No agent holds a Kubernetes API token. The retained `teagram-agent` objects are inert because no token is minted; agents use the `teagram-ops` forced-command menu. |
| GitHub `k3s-prod` environment secrets | `KUBECONFIG`, `K3S_TS_OAUTH_CLIENT_ID`, and `K3S_TS_OAUTH_SECRET`; the OAuth client can register only `tag:k3s-deploy` devices. Do not copy these secrets to `production` or `demo`. |
| GitHub Actions repository variable | `K3S_TAILNET_API_READY`; keep `true` after the tagged API route, pinned kubeconfig, and first-run prerequisites were verified. Unsetting it skips production deployment. |

All images used by the production overlays are publicly pullable. Bootstrap
does not read Docker credentials or create a registry Secret. Public utility
images are pinned from their configured registries.

### Public link prefix update

The runtime ConfigMap is external to the production overlay. After a tested
server release supports `TG_PREVIOUS_PUBLIC_LINK_PREFIXES`, update its public
link origin on alpha with the reviewed helper:

```sh
sudo deploy/k8s/update-public-link-prefix.sh --dry-run
sudo deploy/k8s/update-public-link-prefix.sh --apply
```

The helper verifies the k3s instance marker, the single-replica workload's
reviewed ConfigMap references, and the expected current values.
Only `--dry-run` and `--apply` require a ready workload.
`--rollback` does not require readiness.
It can restore the prefix if a failed rollout leaves the workload unready,
provided the reviewed references and prefix values still match. The helper
waits until the StatefulSet observes the rollback revision, deletes
`teagramd-0` only when it is unready on a stale revision, then waits for its
replacement; StatefulSet-managed PVCs are retained. It server-side validates
the patch, changes only
`TG_PUBLIC_LINK_PREFIX` and `TG_PREVIOUS_PUBLIC_LINK_PREFIXES`, then restarts
teagramd and waits for it to become ready. The old tailnet prefix stays listed
so admins can revoke channel invites issued before the update. This
single-replica restart briefly disconnects clients; no database data changes.
If the rollout does not verify, inspect the live state and run
`sudo deploy/k8s/update-public-link-prefix.sh --rollback` to restore the
tailnet prefix while keeping `https://web.teagram.io/` listed for revoking
channel invites issued during the attempted rollout. The helper refuses to
overwrite runtime values outside the reviewed before and after states.

## PostgreSQL backups

The production overlay enables a daily 03:17 UTC PostgreSQL custom-format dump.
`Deploy.` first applies the `backup-bootstrap/` overlay, runs and verifies a
fresh dump, and only then applies the production release. The bootstrap overlay
keeps the nightly CronJob active so a failed deployment cannot leave scheduled
backups disabled. Both paths write to the `postgres-backups` 20 GiB PVC and
keep the newest seven verified dumps. Each Job runs `pg_restore --list` before
publishing a dump by an atomic rename; its log records the path, byte count,
and SHA-256 without credentials.

The backup PVC is local to the k3s node, unencrypted, and has no off-cluster
copy. It is a release recovery point, not protection against loss of the host
or its disk. The deploy job checks the pre-deploy Job result and stops before
changing application workloads if the dump does not verify. Nightly status is
visible through the CronJob's `lastSuccessfulTime`, retained Job records, pod
logs, and Kubernetes warning events:

```sh
kubectl get cronjob postgres-backup --namespace teagram \
  --output 'custom-columns=NAME:.metadata.name,SUSPENDED:.spec.suspend,LAST-SCHEDULE:.status.lastScheduleTime,LAST-SUCCESS:.status.lastSuccessfulTime'
kubectl get jobs --namespace teagram \
  --selector=app.kubernetes.io/name=postgres-backup --sort-by=.status.startTime
kubectl get events --namespace teagram --sort-by=.lastTimestamp
kubectl logs --namespace teagram job/<failed-backup-job> --all-containers=true
```

## Restoring a PostgreSQL dump

Pause automatic deployments before restoring a dump: disable `Deploy.` and
drain its existing runs before scaling teagramd down. Disabling the workflow
prevents new runs, but it does not cancel queued or active runs. List runs
including the disabled workflow, cancel each queued, requested, waiting,
pending, or action-required run, and let active runs finish. Repeat the listing
until no queued, requested, waiting, pending, action-required, or in-progress
run remains; otherwise a queued `Deploy.` can reapply `replicas: 1` during
`pg_restore`.

```sh
gh workflow disable deploy.yml --repo teagramhq/teagram-server
gh run list --repo teagramhq/teagram-server --workflow deploy.yml --all --limit 200 --json databaseId,status
```

Cancel every queued, requested, waiting, pending, or action-required run with
`gh run cancel <run-id>`. Do not scale down until all existing runs have
completed or been cancelled. Keep `Deploy.` disabled through the database
restore, verification, and teagramd rollout. The append-only journal is a
separate `teagramd-erasure-journal` PVC; never restore, replace, or delete it
during a database restore or application rollback. It is not mounted by backup
Jobs. `Deploy.` rolls back the StatefulSet revision without deleting this PVC.

```sh
kubectl scale statefulset/teagramd --replicas=0 --namespace teagram
kubectl wait --for=delete pod/teagramd-0 --namespace teagram --timeout=180s
# Restore the selected dump with pg_restore using the established procedure.
# Verify the restored database before starting teagramd.
kubectl scale statefulset/teagramd --replicas=1 --namespace teagram
kubectl rollout status statefulset/teagramd --namespace teagram --timeout=300s
# Resume automatic deployments only after the restore verification and rollout succeed.
gh workflow enable deploy.yml --repo teagramhq/teagram-server
```

## QA bot operations

The main-only `QA bot operations.` workflow supports `create`, `rotate`,
`revoke`, `status`, and `probe` for `teagram_qa_test_bot` only. The `k3s-prod`
job uses the deploy kubeconfig, verifies the running server image and its main
CI attestation, and runs a fixed-name Job. It shares the `Deploy.` concurrency
group through delivery. Both workflows use `queue: max` so neither replaces a
pending deploy; when the 100-run queue is full, a new run is cancelled. Before
backup it checks that the server rollout is settled; queued deploys wait until
the QA workflow releases the shared group. A rejected check makes no bot
changes; dispatch again after the rollout settles. It also refuses an
operation while a previous bot Job still exists. A mutation first creates a
verified PostgreSQL backup. A non-root init container copies the
server's read-only auth-key file into a group-readable, memory-backed volume:
the bot CLI requires UID 0, but receives no filesystem override capability.
Only ciphertext encrypted to the pinned
QA age recipient leaves that Job; it is transferred as a one-day artifact to
the `demo` environment's restricted QA writer, which checks `getMe` before
atomically installing the mode-0600 token on QA. No plaintext is emitted to
pod or Actions logs. `probe` verifies the same file through tailnet port 2447
and reports the live image's source SHA.

After this change is merged, install the reviewed
`deploy/qa-invite/qa-account-writer.sh` on the QA box at
`/home/qa/.local/bin/qa-account-writer` with mode 0700, retaining a verified
copy of the prior writer for rollback. Also install a static Linux amd64 `age`
binary at `/home/qa/.local/bin/age`, owner `qa`, mode 0700. Build it from the
module version pinned in `go.mod` without changing the checkout:

```sh
install -d -m 0700 plans/qa-bot-tools
cp go.mod plans/qa-bot-tools/age.mod
cp go.sum plans/qa-bot-tools/age.sum
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -mod=mod \
  -modfile=plans/qa-bot-tools/age.mod -o plans/qa-bot-tools/age filippo.io/age/cmd/age
```

Stage both files through the existing `teagram-qa` SSH access, then back up and
compare the current writer before replacing it by atomic rename:

```sh
scp plans/qa-bot-tools/age teagram-qa:.local/bin/.qa-bot-age.new
scp deploy/qa-invite/qa-account-writer.sh teagram-qa:.local/bin/.qa-account-writer.new
ssh teagram-qa 'set -eu
  dir="$HOME/.local/bin"
  backup=$(mktemp "$dir/qa-account-writer.before.XXXXXXXX")
  cp -p "$dir/qa-account-writer" "$backup"
  cmp -s "$dir/qa-account-writer" "$backup"
  if test -e "$dir/age"; then
    age_backup=$(mktemp "$dir/age.before.XXXXXXXX")
    cp -p "$dir/age" "$age_backup"
    cmp -s "$dir/age" "$age_backup"
    printf "age_backup=%s\n" "$age_backup"
  fi
  chmod 0700 "$dir/.qa-bot-age.new" "$dir/.qa-account-writer.new"
  mv -f "$dir/.qa-bot-age.new" "$dir/age"
  mv -f "$dir/.qa-account-writer.new" "$dir/qa-account-writer"
  printf "writer_backup=%s\n" "$backup"'
```

The existing `demo` environment's `QA_ACCOUNTS_*` settings and restricted key
are reused; the preflight decrypts `qa-bot-recipient-check.age` with the QA
identity before any bot mutation. Keep the identity at
`/home/qa/.config/age/keys.txt`, mode 0600.

Before a mutation, record a verified PostgreSQL backup and its restore path on
the issue. Dispatch from main with, for example,
`gh workflow run qa-bot.yml -f action=create -f issue=MAIN-123`. The workflow
also verifies a fresh pre-operation backup and records its path in the run log.
`create` does not issue a replacement token for an existing active bot and
reports that no token was delivered. It fails for a revoked bot; use `rotate`
to issue a replacement. If delivery fails after the producer succeeds, rerun
the failed delivery job within the artifact's one-day retention period; it uses
the original producer's ciphertext. Otherwise the issued token may still be
active: inspect `status`, then `rotate` after the fixed-name Job is removed by
its six-minute TTL. The workflow reports only recognized, sanitized operation
failures. If cleanup revocation failed, reconcile the pinned bot and revoke it
before issuing another token. Do not restore a whole database dump over new
production writes merely to recover a bot token. To roll back delivery,
copy the reported writer backup to `.qa-account-writer.restore` on QA and run
`mv -f ~/.local/bin/.qa-account-writer.restore ~/.local/bin/qa-account-writer`;
this takes seconds. Revert the workflow change through the normal review path.
Rotate the pinned bot if a replacement credential is needed.

## Expiring channel-post summary initialization

After the production rollout is ready and smoke checks pass, `Deploy.` runs
`teagramd maintenance initialize-channel-post-expiring-summaries` in a
restricted, short-lived Job using the tested teagramd image. Each Job reads
`TG_POSTGRES_DSN` from `postgres-credentials` and mounts the server key PVC
read-only so the maintenance command can load its required auth-key key. The
runner starts another batch until the command reports `0 remaining`; a failed,
unreadable, or non-progressing batch fails the deployment and triggers workload
rollback. Completed batches are safe to resume, as described in
`docs/migrations.md`.

`test: k8s-deploy` creates a disposable account, takes a dump, recreates the
throwaway database from that dump, and signs in with the restored account. Do
not restore a production dump into the live database as a deploy step; schema
recovery requires the matching database snapshot and the recovery procedure.

Supply the Turnstile secret externally as `teagramd-turnstile`; its value is
never stored in the repository. Teagramd reads the mounted `secret-key` file
through `TG_TURNSTILE_SECRET_KEY_FILE`.

Keep the Postgres password in `TG_POSTGRES_DSN` identical to
`POSTGRES_PASSWORD`. Do not commit the Secret objects or credentials. The alpha
bootstrap creates the `teagram` namespace; the overlays intentionally do not
include a Namespace object so the namespace-scoped deploy account can apply
them. The server's RSA identity and auth-key encryption key live on the
`key-data` PVC;
back up and restore that volume together with Postgres when moving an existing
installation. `legacy-blobs` is mounted read-only and retained for recovery.
RustFS data lives on its own PVC.

Apply the production overlay only after the external resources exist:

```sh
kubectl apply -k deploy/k8s/prod
```

On a first installation only, provision the persistent claim and explicitly
bootstrap the server identity before expecting teagramd to become ready. The
normal teagramd process refuses to start when its RSA key is absent; it never
creates a replacement identity. Wait for the PVC, stop the StatefulSet pod so
the ReadWriteOnce claim is not mounted by both workloads, run the dedicated
Job, then restore the replica:

```sh
kubectl wait --for=create pvc/key-data-teagramd-0 \
  --namespace teagram --timeout=180s
kubectl wait --for=jsonpath='{.status.phase}'=Bound pvc/key-data-teagramd-0 \
  --namespace teagram --timeout=180s
kubectl scale statefulset/teagramd --replicas=0 --namespace teagram
kubectl wait --for=delete pod/teagramd-0 --namespace teagram --timeout=180s
kubectl delete -k deploy/k8s/bootstrap --ignore-not-found=true
kubectl apply -k deploy/k8s/bootstrap
if ! kubectl wait --for=condition=complete job/teagramd-identity-bootstrap \
  --namespace teagram --timeout=300s; then
  kubectl logs job/teagramd-identity-bootstrap --namespace teagram \
    --all-containers=true --prefix=true || true
  kubectl describe job/teagramd-identity-bootstrap --namespace teagram || true
  exit 1
fi
kubectl logs job/teagramd-identity-bootstrap --namespace teagram
kubectl delete -k deploy/k8s/bootstrap
kubectl scale statefulset/teagramd --replicas=1 --namespace teagram
kubectl rollout status statefulset/teagramd --namespace teagram --timeout=180s
```

The bootstrap Job uses the same pinned teagramd image digest as `prod/` and
refuses to overwrite an existing key. It establishes the permanent server
identity, so run it only during a new installation before accepting client
accounts. If an established installation is missing its key, restore the
backed-up `key-data` volume instead; do not run the bootstrap Job to repair it.

The first deployment applies the Atlas Job before teagramd can become ready.
On later releases, applying a new image digest creates a new migration Job and
the updated teagramd pod stays in its init phase until the required migration
version has been applied. Before a production change, snapshot PostgreSQL and
the persistent volumes. An application rollback restores the prior image
digests and reapplies the overlay; schema rollback requires restoring the
matching database snapshot because the Job does not run down migrations.
`Deploy.` records the prior revisions of `tailscale-proxy`, PostgreSQL,
RustFS, teagramd, the link edge Deployments, and cloudflared. It waits for the
proxy rollout, checks that its sole Ready pod uses the rendered digest and
current StatefulSet revision, then runs the tailnet route smoke checks. If
apply, a Job, rollout, or smoke fails, its release runner issues
`kubectl rollout undo` for each changed controller and waits for the previous
revision to become ready in reverse order, restoring the proxy last. The
deployer retries transient Kubernetes API failures during apply, Job polling,
and rollback so a proxy restart does not interrupt the remaining recovery steps.
Every `rollback=failed` marker includes the controller's baseline revision and
replica count for alpha-local recovery. After a StatefulSet rollback, the
runner deletes only Pods whose `controller-revision-hash` differs from the
restored revision; Kubernetes can otherwise leave an unready Pod on the failed
template and stall the rollback. If the route does not return within the retry
deadline, use alpha's local Incus/K3s access as described under Proxy
verification and recovery. If an Atlas migration already completed, use the
matching pre-deploy dump on the `postgres-backups` PVC before resuming
application traffic.

Before applying, `Deploy.` checks the digest-named migration and RustFS Jobs.
If one is still present with `Failed=True` from an earlier attempt, it prints
that Job's logs, sets its TTL to zero, and waits for the TTL controller to
remove it so the same SHA can recreate the Job. Newly failed Jobs are detected
within the polling interval and their logs are included in the failed run.

The Cloudflare Tunnel's remotely managed catch-all route for `web.teagram.io`
targets `http://teagram-web:80`, the k3s failover for the GitHub Pages site.
The tailnet web hostname, `https://teagram.tailaa4918.ts.net/`, goes through
the in-cluster Tailscale proxy to `http://linkselector:8081`. The selector
sends teagramd links to `http://linklanding:8082` and ordinary web traffic to
the `teagram-web` Service on port 80. Route `server.teagram.io` `/apiws` and
discovery paths directly to `http://teagramd:2446`; it advertises
`server.teagram.io:443` and allows the `https://web.teagram.io` origin. Add a
Cloudflare Tunnel route for `server.teagram.io` with path regex `^/bot[^/]+/` to
`http://teagramd:2449`; the full path is forwarded unchanged. The public Bot
API and WebSocket listeners accept `CF-Connecting-IP` only when the socket
peer is in the K3s pod range. NetworkPolicy admits their ports only from
cloudflared pod identity, so the address allowlist and pod selector together
define the trusted forwarder.
`teagramd` remains ClusterIP-only, and the public listener does not expose
MTProto port 2443.

## In-cluster ingress paths

| Path | Route | Listener |
| --- | --- | --- |
| Public web failover, `web.teagram.io` | cloudflared to `teagram-web:80` | k3s copy of the GitHub Pages site |
| Public desktop, `server.teagram.io` | cloudflared to `teagramd:2446` for `/apiws` and both discovery aliases | public WebSocket listener |
| Public Bot API | cloudflared to `teagramd:2449` | public Bot API listener |
| Tailnet web, `https://teagram.tailaa4918.ts.net/` | in-cluster Tailscale proxy to `linkselector:8081` | linkselector |
| Tailnet desktop and discovery | Tailscale proxy to `teagramd:2444` | tailnet WebSocket listener |
| Tailnet admin | Tailscale proxy to `teagramd:2445` | admin listener |
| Tailnet MTProto | Tailscale userspace forwarding to the proxy pod's loopback `socat` listener on 2443, then `teagramd:2443` | Half-close-preserving MTProto listener |
| Tailnet Kubernetes API | raw TCP 6443 through the cluster Tailscale device to `kubernetes.default.svc:443` | kube-apiserver terminates TLS; only `tag:k3s-deploy` may connect |
| Tailnet Bot API | TCP 2447 through Tailscale proxy with required PROXY v1 to `teagramd:2447` | direct tailnet Bot API listener |

Tailscale Serve's TCP forward closes both sockets on the first EOF. Tailnet
Bot API clients must keep the write side open until they receive the HTTP
response.

The `server.teagram.io` Bot API route is part of the Tunnel's public path set;
Funnel stays disabled. Both Tunnel and Tailscale Serve target Kubernetes
Service names only, with no dependency on the deleted application LXC.

`teagramd-networkpolicy` selects teagramd pods and defaults ingress to deny.
It admits ports 2443, 2444, 2445, and 2447 only from the Tailscale proxy pod
identity, and ports 2446 and 2449 only from cloudflared. It does not trust pod
CIDRs or request headers. Linkselector and other application pods have a
separate source identity and are refused by both listener groups; CI probes
check the tailnet-labelled, linkselector-labelled, and untrusted sources.
Public traffic cannot assert tailnet identity because cloudflared has no access
to tailnet-only ports and caller input cannot change the in-cluster source pod
identity. The proxy also has default-deny egress with only the teagramd and
linkselector Service ports, cluster DNS, the k3s API, TCP 443 to public IPv4
addresses, and UDP to public IPv4 addresses. UDP has no port restriction so
peers can use their advertised WireGuard port or a NAT-mapped port.
That rule excludes `10.0.0.0/8`, `172.16.0.0/12`, and `192.168.0.0/16` to keep
other private networks closed, `100.64.0.0/10` to keep tailnet addresses
closed, `169.254.0.0/16` to keep link-local destinations closed, and
`127.0.0.0/8` to keep loopback closed. A separate rule permits only UDP 41641
to `192.168.64.0/24` for LAN peers; it does not open other LAN or private
destinations. The API Service at `kubernetes.default.svc:443` is translated to
the node endpoint at port `6443`. The one-time access installer reads ready
addresses from the `kubernetes` Endpoints object and creates a separate `/32`
egress rule for each API endpoint on TCP 6443. Its dry-run shows the exact
policy, and rerunning it refreshes the allowlist if an endpoint address
changes. Rollback removes this policy after confirming the proxy is stopped.
CI builds the same policy from its disposable cluster's API endpoints and
verifies access from the proxy-labelled probe pod.
The external egress rule still excludes private, tailnet, and link-local IPv4
ranges, so the proxy cannot open connections to PostgreSQL, RustFS, or other
application pods. MAIN-3598 exempts tailnet
traffic from teagramd rate and connection limits; public per-client limits use
the real client address supplied through `CF-Connecting-IP` by cloudflared
only.

The CI overlay uses the same direct public and tailnet Bot API listeners as
production. Its ingress probes verify separate public client budgets, ignore
forwarded addresses from an untrusted source, and check unauthenticated `getMe`
on both paths.

The `Deploy.` runner joins with a new OAuth client whose only tag is
`tag:k3s-deploy`; its `KUBECONFIG` reaches
`teagram.tailaa4918.ts.net:6443`. The in-cluster Tailscale device serves that
port as raw TCP to `kubernetes.default.svc:443`. Kubernetes TLS is end-to-end,
and the kubeconfig pins the cluster CA. The app proxy never terminates API TLS.
The deploy job is gated by `K3S_TAILNET_API_READY`; the route was verified and
the first run dispatched manually in MAIN-3829. The Cloudflare metrics
endpoint and Tailscale proxy metrics service expose scrape targets inside the
cluster; container logs go to stdout and stderr for the cluster log collector.
Alert on a non-Ready Tailscale proxy or an increase in its restart count.

## Tailscale identity and one-time installation

The single-replica `tailscale-proxy` StatefulSet uses the pinned
`ghcr.io/tailscale/tailscale:v1.106.4` image. It runs userspace networking
without host networking, added capabilities, subnet routes, exit-node
advertising, Tailscale SSH, or Funnel. `TS_HOSTNAME=teagram` and the
pre-created `teagram-tailscale-state` Secret preserve the node identity across
pod restarts and node reboots. If state is lost, the one-use auth key cannot
register a replacement device.

Before the first install, the tailnet administrator must:

1. Enable MagicDNS and HTTPS certificates.
2. Before the in-cluster proxy starts, delete the old `teagram` device left by
   the removed application LXC, if it still appears in the tailnet admin
   console. Confirm that device is gone so the new proxy can register as
   `teagram` instead of receiving a suffixed name.
3. Create a one-use, non-ephemeral, pre-approved auth key tagged only
   `tag:teagram`, with a one-day expiry. Auth keys have no OAuth scopes; no
   OAuth client is needed. Store it as external Secret `teagram/tailscale-auth`,
   key `authkey`.
4. Add this tag owner and grant to the tailnet policy, replacing
   `autogroup:member` with the chosen human user/group identities if that group
   includes non-human devices:

   ```json
   {
     "tagOwners": {
       "tag:teagram": ["autogroup:admin"],
       "tag:k3s-deploy": ["autogroup:admin"]
     },
     "grants": [
       {
         "src": ["autogroup:member"],
         "dst": ["tag:teagram"],
         "ip": ["tcp:443", "tcp:2443", "tcp:2447"]
       },
       {
         "src": ["tag:k3s-deploy"],
         "dst": ["tag:teagram"],
         "ip": ["tcp:6443"]
       }
     ]
   }
   ```

   Keep the member grant limited to TCP 443, 2443, and 2447. The single API
   grant is only from `tag:k3s-deploy` to `tag:teagram:6443`.
   Do not grant `tag:ci-deploy` or any other source access to 6443. The proxy
   metrics listener on 9002 has no Tailscale grant.

5. Remove wildcard source grants. Do not add `tag:teagram` as a grant source,
   an `autoApprovers` entry, a Funnel `nodeAttrs` rule, or a node share.
6. After storing the key in the external Secret, run the reviewed installer
   on alpha. It uses `incus exec ... k3s kubectl` and needs no admin kubeconfig:

   ```sh
   sudo deploy/k8s/install-tailnet-proxy-access.sh --dry-run
   sudo deploy/k8s/install-tailnet-proxy-access.sh --apply
   ```

The installer creates the proxy ServiceAccount, a Role limited to `get`,
`update`, and `patch` on only `teagram-tailscale-state`, and the deployer's
namespace-scoped NetworkPolicy Role (`get`, `list`, `watch`, `create`, and
`patch`; no `delete`). It creates the empty state Secret only when absent and
never replaces existing state. It also creates or refreshes the proxy's
API-only egress policy from the current `kubernetes` Endpoints addresses;
rerun it if the cluster API endpoint changes. `tailscale-auth` remains
externally managed.
The deploy ServiceAccount keeps this NetworkPolicy Role and RoleBinding so
future `Deploy.` runs can update ingress policies. The proxy access rollback
removes its API egress policy, state Role/RoleBinding, and ServiceAccount. The
deploy ServiceAccount receives no Secret, ServiceAccount, Role, or RoleBinding access
outside its namespaced NetworkPolicy rule.

The proxy health and metrics endpoints listen on port 9002. The metrics Service
has Prometheus scrape annotations; collect container logs with
`kubectl logs statefulset/tailscale-proxy --namespace teagram`. Alert when the
proxy is not Ready or either the `tailscale` or `mtproto-forwarder` container's
restart count increases. Do not add a liveness probe: transient tailnet
connectivity must not force re-registration.

## Teagramd logs

teagramd's container logs are shipped to the shared `grafana-finwire` Loki at
`http://100.95.160.70:3100`. That Loki is reachable only on the tailnet, has no
tenant header and no token, and keeps logs for 30 days. It also serves other
projects. A Fluent Bit DaemonSet in namespace `teagram-log-collector` ships the
logs. It is not part of `Deploy.` and holds no Kubernetes API token or RBAC.

The collector reads only `/var/log/pods/teagram_teagramd-<ordinal>_*/teagramd/*.log`,
which is the main container of the teagramd StatefulSet pod. Init containers and
other pods and namespaces are not read. It drops records whose message is
`login code issued`, and it labels streams only with `cluster`, `namespace`,
`pod` and `container`, taken from the file path. Logs are throttled to 200 lines
per second, and the disk buffer is capped at 512 MiB. Overload drops teagram
lines and never fills the node disk or uses up other projects' ingestion.

Two more losses are accepted. `Skip_Long_Lines On` drops any single teagramd
record over 32 KiB rather than splitting it. `Retry_Limit 10` discards a buffered
chunk once a Loki outage outlasts its retries, so a long outage loses those lines.
Neither is visible in Loki, so an empty window does not prove that nothing was
logged. The collector reads only the single-replica pod `teagramd-<ordinal>`.

The Loki is shared, so anyone with tailnet reach to `100.95.160.70:3100`, or
access to the `grafana-finwire` Grafana, can read teagramd's phone numbers and
client IPs for 30 days. Anyone on that network can also push forged lines with
these labels. Treat the Loki as diagnostic evidence, not an audit log.

Install, dry-run first, on alpha through the Steward:

```sh
sudo deploy/k8s/install-teagram-log-collector.sh --dry-run
sudo deploy/k8s/install-teagram-log-collector.sh --apply
```

The dry-run fails if the k3s node cannot reach `100.95.160.70:3100`. The fix is
a tailnet grant from `teagram-k3s` to `100.95.160.70` on TCP 3100, requested from
the Steward. `--apply` creates the namespace, the configuration ConfigMap and the
DaemonSet, then waits for the rollout. The DaemonSet carries a checksum of the
reviewed config, so a config change rolls every collector pod. `Deploy.` never
applies these manifests.

Rollback, on alpha:

```sh
sudo deploy/k8s/install-teagram-log-collector.sh --rollback
```

It deletes the namespace and the buffer directory `/var/lib/teagram-log-collector`
on the node. Lines already in the Loki stay there until their 30-day retention
ends. Nothing else is changed.

Query a time window, for example around a `Deploy.` rollout, in the
`grafana-finwire` Grafana Loki datasource:

```logql
{cluster="teagram-k3s", namespace="teagram", pod="teagramd-0", container="teagramd"} |= "text to find"
```

Agents without Grafana access can query the Loki API from a tailnet host. Its
`start` and `end` take nanosecond Unix timestamps, and `limit` must cover the window:

```sh
curl --get --silent "http://100.95.160.70:3100/loki/api/v1/query_range" \
  --data-urlencode 'query={cluster="teagram-k3s",namespace="teagram",pod="teagramd-0",container="teagramd"}' \
  --data-urlencode "start=$(date -u -d '2 hours ago' +%s)000000000" \
  --data-urlencode "end=$(date -u +%s)000000000" \
  --data-urlencode "limit=5000"
```

Verification after `--apply`: a teagramd line written now appears in the Loki
within one minute, and a line written before a `Deploy.` rollout is still found
by its time window and the `teagramd` labels after the rollout. The daemonset
status, `kubectl get daemonset teagram-log-collector --namespace teagram-log-collector`,
is the only health signal here. The collector serves no HTTP metrics, so
alerting on silence is not yet in place.

## One-time API cutover and cleanup

Agents on the `multica-daemon` tailnet node reach the cluster only through
`ssh teagram-ops`, the forced-command menu. Its accepted forms are `status`,
`logs <pod>`, `restart <teagramd|postgres|rustfs|linklanding|linkselector|cloudflared>` and
`rollout history <teagramd|postgres|rustfs|linklanding|linkselector|cloudflared>`;
it accepts nothing else. For example, `ssh teagram-ops logs teagramd-0` uses a
concrete pod name, while `ssh teagram-ops restart teagramd` and
`ssh teagram-ops rollout history teagramd` name the required workload. Preserve
the menu's forced-command `authorized_keys` line. Agents do not run `kubectl` on
their host.

Only after teagram-web `Deploy.` succeeds on the tailnet API route may the
alpha Serve TCP 6443 route and Incus `api` device be removed. Leave both in
place until then.

### Completed server cutover (historical)

The server API cutover and first `Deploy.` succeeded in MAIN-3829. The
procedure below is historical and preserves the original commands and rollback
path. Do not rerun these steps or unset `K3S_TAILNET_API_READY` on a healthy
route. The manifest was applied and the proxy configuration reloaded without a
restart; the restart commands below were not run during the cutover.

Keep `K3S_TAILNET_API_READY` unset until the API route and first-run
prerequisites below are verified. Add the single `tcp:6443` policy grant above
and create the OAuth client whose only permitted tag is `tag:k3s-deploy`.
Store its client ID and secret only in GitHub's `k3s-prod` environment. Merge
this change with the readiness variable unset so Deploy. remains gated.

Before bootstrap, preserve the previous deploy kubeconfig in a root-only file
without printing it. Keep that copy until the new API route and the first
manual `Deploy.` both succeed:

```sh
sudo install -o root -g root -m 0600 \
  /root/teagram-k3s-deploy.kubeconfig \
  /root/teagram-k3s-deploy.kubeconfig.pre-main-3607
```

Then run the alpha bootstrap `--dry-run`, review its SAN and dynamic listener
certificate-rotation plan, and run `--apply`. Replace the `KUBECONFIG`
environment secret with the resulting namespace-scoped kubeconfig.

Apply the reviewed proxy manifest from the repository checkout on alpha and
restart the proxy so it loads the raw API route:

```sh
sudo incus exec teagram-k3s -- k3s kubectl apply --namespace teagram \
  --filename=- \
  < deploy/k8s/base/tailscale-proxy.yaml
sudo incus exec teagram-k3s -- k3s kubectl rollout restart \
  statefulset/tailscale-proxy --namespace teagram
sudo incus exec teagram-k3s -- k3s kubectl rollout status \
  statefulset/tailscale-proxy --namespace teagram --timeout=180s
```

Confirm a non-allowed tailnet source cannot connect. Keep the old alpha Serve
route and Incus API device throughout this first pass. If the checks fail,
leave `K3S_TAILNET_API_READY` unset, restore the previous k3s unit and kubeconfig
from their root-only backups, and reapply the previous proxy manifest.

Then set `K3S_TAILNET_API_READY=true` and
manually dispatch the first `Deploy.` with the issue key. Its tailnet ping and
CA-pinned kubeconfig checks verify the runner path before it changes workloads.
If either check fails, reset the variable, restore the previous k3s unit and
kubeconfig from their root-only backups, reapply the previous proxy manifest,
and keep application workloads running while the route is repaired. Future
successful main CI runs can deploy automatically. Remove the old kubeconfig
backup after the first `Deploy.` succeeds.

### Proxy verification and recovery

After the proxy is Ready, verify the tailnet HTTPS routes, an unauthenticated
Bot API request returns `401`, and a 48-byte `telegramd-key-v1` request to
`teagram.tailaa4918.ts.net:2443` followed by a write half-close returns a
`telegramd-key-r1` response. In the tailnet admin console, confirm that the
new in-cluster device is named `teagram` and that
`teagram.tailaa4918.ts.net` resolves to that device. CI runs the same discovery
probe through the same `socat` loopback forwarder configured in the proxy pod,
and fails when it returns zero bytes. Both socat forwarders use a 30-second
closing wait so a delayed discovery response is not cut off after the client's
half-close. Tailscale Serve does not handle TCP 2443: the userspace netstack
forwards it to the pod loopback listener, which preserves the client's write
half-close while waiting for the server response. CI keeps the real Tailscale
daemon scaled to zero, so it verifies the forwarder and half-close exchange
without registering a tailnet device.

If the production Deploy runner reports `rollback=failed` or
`rollback=unavailable`, do not redispatch. Stop and give the Deploy run link to
the Steward. The Steward can use alpha's local K3s API; this path does not
depend on Tailscale. At the start of rollback the runner prints one
`rollback=baseline` line for every controller, with its numeric `revision`,
stable `revision_name`, and `replicas`. Use those lines even if the runner is
terminated before it can print a `rollback=failed` line. Copy the block below
once per baseline line, using its `resource`, `revision_name`, and `replicas`;
the numeric revision is informational because Kubernetes can renumber history
after an undo. Restore the other controllers first and
`statefulset/tailscale-proxy` last, matching the runner's rollback order. Do
not guess a value when a marker says `unknown`.

```sh
set -euo pipefail
# Fill these from one rollback=baseline marker before running this block.
RESOURCE=''
REVISION_NAME=''
REPLICAS=''
: "${RESOURCE:?set from the rollback=baseline marker}" || exit 1
: "${REVISION_NAME:?set from the rollback=baseline marker}" || exit 1
: "${REPLICAS:?set from the rollback=baseline marker}" || exit 1
case "$RESOURCE" in
  statefulset/tailscale-proxy|statefulset/postgres|statefulset/rustfs|\
  statefulset/teagramd|deployment/linklanding|deployment/linkselector|\
  deployment/cloudflared) ;;
  *) printf 'Unknown rollback resource: %s\n' "$RESOURCE" >&2; exit 1 ;;
esac
case "$REPLICAS" in
  ''|*[!0-9]*)
    printf 'Replicas must be a numeric marker value\n' >&2
    exit 1
    ;;
esac

case "$RESOURCE" in
  statefulset/*)
    STATEFULSET_NAME="${RESOURCE#statefulset/}"
    ROLLBACK_HASH="$REVISION_NAME"
    if ! UPDATE_REVISION="$(sudo incus exec teagram-k3s -- k3s kubectl \
      get "$RESOURCE" --namespace teagram \
      --output 'jsonpath={.status.updateRevision}')"; then
      printf 'Could not read the current revision for %s; stop recovery\n' \
        "$RESOURCE" >&2
      exit 1
    fi
    if [ "$UPDATE_REVISION" != "$ROLLBACK_HASH" ]; then
      if ! CURRENT_REVISION="$(sudo incus exec teagram-k3s -- k3s kubectl \
        get controllerrevision "$REVISION_NAME" --namespace teagram --output json | \
        jq -er --arg name "$STATEFULSET_NAME" --arg revision "$REVISION_NAME" '
          select(.metadata.name == $revision)
          | select(any(.metadata.ownerReferences[]?;
              .kind == "StatefulSet" and .name == $name))
          | .revision | select(type == "number" and . > 0) | tostring
        ')"; then
        printf 'Could not find ControllerRevision %s for %s; stop recovery\n' \
          "$REVISION_NAME" "$RESOURCE" >&2
        exit 1
      fi
      sudo incus exec teagram-k3s -- k3s kubectl rollout undo "$RESOURCE" \
        --to-revision="$CURRENT_REVISION" --namespace teagram || exit 1
    fi
    ;;
  deployment/*)
    DEPLOYMENT_NAME="${RESOURCE#deployment/}"
    if ! BASELINE_REPLICASET_JSON="$(sudo incus exec teagram-k3s -- k3s kubectl \
      get replicasets --namespace teagram --output json | \
      jq -ce --arg name "$DEPLOYMENT_NAME" --arg hash "$REVISION_NAME" '
        [.items[]?
          | select(any(.metadata.ownerReferences[]?;
              .kind == "Deployment" and .name == $name and .controller == true))
          | select(.metadata.labels["pod-template-hash"] == $hash)]
        | if length == 1 then .[0] else error("expected one baseline ReplicaSet") end
      ')"; then
      printf 'Could not find baseline ReplicaSet %s for %s; stop recovery\n' \
        "$REVISION_NAME" "$RESOURCE" >&2
      exit 1
    fi
    if ! BASELINE_TEMPLATE="$(printf '%s\n' "$BASELINE_REPLICASET_JSON" | \
      jq --compact-output --sort-keys --exit-status '
        .spec.template | select(type == "object")
        | if (.metadata.labels | type) == "object"
          then .metadata.labels |= del(.["pod-template-hash"])
          else .
          end
      ')" ||
      ! CURRENT_TEMPLATE="$(sudo incus exec teagram-k3s -- k3s kubectl \
        get "$RESOURCE" --namespace teagram --output json | \
        jq --compact-output --sort-keys --exit-status '
          .spec.template | select(type == "object")
          | if (.metadata.labels | type) == "object"
            then .metadata.labels |= del(.["pod-template-hash"])
            else .
            end
        ')"; then
      printf 'Could not compare the baseline template for %s; stop recovery\n' \
        "$RESOURCE" >&2
      exit 1
    fi
    if [ "$CURRENT_TEMPLATE" != "$BASELINE_TEMPLATE" ]; then
      if ! CURRENT_REVISION="$(printf '%s\n' "$BASELINE_REPLICASET_JSON" | \
        jq -er '
          .metadata.annotations["deployment.kubernetes.io/revision"]
          | select(strings | test("^[1-9][0-9]*$"))
        ')"; then
        printf 'Could not read the current revision for baseline ReplicaSet %s; stop recovery\n' \
          "$REVISION_NAME" >&2
        exit 1
      fi
      sudo incus exec teagram-k3s -- k3s kubectl rollout undo "$RESOURCE" \
        --to-revision="$CURRENT_REVISION" --namespace teagram || exit 1
    fi
    ;;
esac
sudo incus exec teagram-k3s -- k3s kubectl scale "$RESOURCE" \
  --replicas="$REPLICAS" --namespace teagram || exit 1

# StatefulSets need stale Pods removed only after the restored revision is active.
case "$RESOURCE" in
  statefulset/*)
    ATTEMPT=0
    while [ "$ATTEMPT" -lt 60 ]; do
      if ! UPDATE_REVISION="$(sudo incus exec teagram-k3s -- k3s kubectl \
        get "$RESOURCE" --namespace teagram \
        --output 'jsonpath={.status.updateRevision}')"; then
        printf 'Could not read the restored revision for %s; stop recovery\n' \
          "$RESOURCE" >&2
        exit 1
      fi
      [ "$UPDATE_REVISION" = "$ROLLBACK_HASH" ] && break
      sleep 1
      ATTEMPT=$((ATTEMPT + 1))
    done
    if [ "$UPDATE_REVISION" != "$ROLLBACK_HASH" ]; then
      printf 'Restored revision did not become active for %s; stop recovery\n' \
        "$RESOURCE" >&2
      exit 1
    fi
    if ! PODS_JSON="$(sudo incus exec teagram-k3s -- k3s kubectl \
      get pods --namespace teagram --output json)"; then
      printf 'Could not list Pods for %s; stop recovery\n' "$RESOURCE" >&2
      exit 1
    fi
    if ! STALE_PODS="$(printf '%s\n' "$PODS_JSON" | jq -r \
      --arg name "$STATEFULSET_NAME" --arg revision "$ROLLBACK_HASH" '
        .items[]?
        | select(any(.metadata.ownerReferences[]?;
            .kind == "StatefulSet" and .name == $name))
        | select(.metadata.labels["controller-revision-hash"] != $revision)
        | [.metadata.name // "", .metadata.uid // ""] | @tsv
      ')"; then
      printf 'Could not identify stale Pods for %s; stop recovery\n' \
        "$RESOURCE" >&2
      exit 1
    fi
    while IFS=$'\t' read -r POD POD_UID; do
      [ -n "$POD" ] || continue
      if [ -z "$POD_UID" ]; then
        printf 'Pod %s has no UID in the snapshot; stop recovery\n' "$POD" >&2
        exit 1
      fi
      DELETE_OPTIONS="$(printf \
        '{"apiVersion":"v1","kind":"DeleteOptions","preconditions":{"uid":"%s"}}' \
        "$POD_UID")"
      DELETE_PATH="/api/v1/namespaces/teagram/pods/$POD"
      if ! sudo incus exec --disable-stdin teagram-k3s -- sh -c '
        options_file=$(mktemp) || exit 1
        if ! printf "%s" "$1" > "$options_file"; then
          rm -f -- "$options_file"
          exit 1
        fi
        if k3s kubectl delete --raw="$2" --filename "$options_file"; then
          status=0
        else
          status=$?
        fi
        rm -f -- "$options_file"
        exit "$status"
      ' sh "$DELETE_OPTIONS" "$DELETE_PATH"; then
        if ! CURRENT_POD_JSON="$(sudo incus exec --disable-stdin teagram-k3s -- k3s kubectl \
          get pod "$POD" --namespace teagram --ignore-not-found=true --output json)"; then
          printf 'Could not confirm the stale Pod delete for %s; stop recovery\n' \
            "$POD" >&2
          exit 1
        fi
        if [ -n "$CURRENT_POD_JSON" ]; then
          if ! CURRENT_POD_UID="$(printf '%s\n' "$CURRENT_POD_JSON" | \
            jq -er '.metadata.uid | strings')"; then
            printf 'Could not read the current UID for Pod %s; stop recovery\n' \
              "$POD" >&2
            exit 1
          fi
          if [ "$CURRENT_POD_UID" = "$POD_UID" ]; then
            printf 'Pod delete failed; Pod %s is unchanged; stop recovery\n' "$POD" >&2
            exit 1
          fi
          if ! printf '%s\n' "$CURRENT_POD_JSON" | jq --exit-status \
            --arg name "$STATEFULSET_NAME" --arg revision "$ROLLBACK_HASH" '
              type == "object"
              and .metadata.labels["controller-revision-hash"] == $revision
              and any(.metadata.ownerReferences[]?;
                .kind == "StatefulSet" and .name == $name)
            ' >/dev/null; then
            printf 'Pod %s changed after the snapshot and is not on the restored revision; stop recovery\n' \
              "$POD" >&2
            exit 1
          fi
        fi
      fi
    done <<EOF
$STALE_PODS
EOF
    ;;
esac

sudo incus exec teagram-k3s -- k3s kubectl rollout status "$RESOURCE" \
  --namespace teagram --timeout=300s || exit 1
```

After all undo commands and readiness checks succeed, verify the API and
application tailnet routes before dispatching Deploy again.

To remove proxy access entirely, run the reviewed access rollback on alpha. It
stops the proxy and removes its API egress policy, state Role/RoleBinding, and
ServiceAccount. It is not the image rollback above. It preserves both Tailscale
Secrets and the deployer's NetworkPolicy Role/RoleBinding for recovery and
future deployments:

```sh
sudo deploy/k8s/install-tailnet-proxy-access.sh --rollback
```

There is no LXC fallback. Restore the cluster from matching PostgreSQL and PVC
backups before changing persistent data or replacing the Tailscale identity.
The archived database dump and key archive are on the external backup drive.

`test: k8s-deploy` exercises trusted and denied in-cluster sources, Kubernetes
API access, the unauthenticated Bot API response, discovery half-close, and
one-second probes during linkselector and teagramd rollouts. It requires all
linkselector replicas and a Ready pod with a new UID before that rollout probe
ends; teagramd also requires its StatefulSet generation to complete. The
disposable overlay scales the real Tailscale proxy to zero and uses no
production credential; its policy probe uses a keyless `tailscale-proxy`
ServiceAccount token for `/version` and the proxy label for source-identity
rules. CI does not claim to sample real Tailscale daemon
restarts; the first production teagramd rollout records the `tailscale` and
`mtproto-forwarder` container restartCounts before and after, and production
alerts monitor both. Its `mtproto-smoke` Job runs the 48-byte discovery
half-close probe through the same loopback forwarder used by the production
proxy. The ingress probes run from in-cluster identities; only the disposable
release rollback integration test uses short-lived `kubectl port-forward`
connections.
