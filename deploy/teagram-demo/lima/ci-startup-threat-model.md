# CI startup probe threat model

## Scope and trust boundary

The `test: compose` job starts a disposable Lima-shaped Compose stack on an
ephemeral GitHub-hosted runner. It runs the pinned production Cloudflared image
with the production `ready` healthcheck, but gives it a per-run synthetic token
and places the edge network in internal mode. Cloudflared remains running but
cannot establish an outbound tunnel, so its expected `unhealthy` state is
checked and its real process memory is recorded. A separate pinned nginx proxy
accepts requests only on the internal Compose network and proxies `/ready` and
`/healthz` to `edge:8080/healthz`. Its healthcheck and the external probe both
traverse that route, so an unreachable edge does not pass readiness. The job
does not provision a public Quick Tunnel or depend on Cloudflare hostname DNS.

## Assets and threats

The stack contains a fresh database, disposable server identity, temporary blob
and key volumes, and per-run random database, auth-key, and Turnstile secrets.
It has no production data, account credentials, or production Cloudflare token;
the synthetic token is random and unusable outside the isolated fixture. The
server image is built from the pull request revision and runs on a Docker-enabled
runner. A compromised edge or application container could still reach other
services on its attached Compose networks, consume runner resources, or exploit
a defect against the temporary stack. Open raw registration could let a caller
create accounts and grow the disposable database.

## Controls

- The rendered Compose configuration sets `TG_REGISTRATION=closed`,
  `TG_PUBLIC_REGISTRATION=closed`, and
  `TG_ADVERTISE_DEMO_GUEST_SIGN_UP=false`. The startup check fails if any of
  those effective values drift.
- The fixture creates a new database and volumes for each run, generates its
  secrets locally, uses no account seed data, and provides only a random,
  unusable Cloudflare token to the network-isolated connector.
- The internal edge network has no external route. The CI connector proxy has no
  published host port; its ready endpoint proxies to the edge health endpoint,
  and the startup probe requests `/healthz` through the proxy rather than
  probing the edge directly.
- The CI-only proxy has a separate 7 MiB cap. Runtime memory evidence includes
  the real Cloudflared cgroup and the proxy cgroup as distinct services.
- Compose applies per-service memory and process limits. The job and probe have
  timeouts, and the shell trap removes the stack and its volumes on success and
  failure.

## Residual risk

The CI proxy proves the local edge path without public ingress. The separate
Cloudflared container runs its actual production image and ready check but stays
disconnected by design; the report records its memory while it is disconnected,
not while a production tunnel is carrying traffic. The production Compose
manifest still requires Cloudflared to report an active tunnel before the demo
stack is considered healthy.
