# CI startup probe threat model

## Scope and trust boundary

The `test: compose` job starts a disposable Lima-shaped Compose stack on an
ephemeral GitHub-hosted runner. Its `cloudflared` Compose slot is overridden by
a pinned, CI-controlled nginx connector fixture. The fixture accepts requests
only on the isolated Compose network and proxies `/ready` and `/healthz` to
`edge:8080/healthz`. Its healthcheck and the external probe both traverse that
route, so a running fixture with an unreachable edge does not pass readiness.
The probe does not provision a public Quick Tunnel or depend on Cloudflare
hostname DNS.

## Assets and threats

The stack contains a fresh database, disposable server identity, temporary blob
and key volumes, and per-run random database, auth-key, and Turnstile secrets.
It has no production data, account credentials, or Cloudflare tunnel token. The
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
  secrets locally, uses no account seed data, and does not provide a named
  Cloudflare tunnel credential.
- The connector proxy has no published host port. Its ready endpoint proxies
  to the edge health endpoint, and the startup probe requests `/healthz` through
  the connector service rather than probing the edge directly.
- Compose applies per-service memory and process limits. The job and probe have
  timeouts, and the shell trap removes the stack and its volumes on success and
  failure.

## Residual risk

The connector fixture proves the local edge path and keeps this required check
independent of third-party provisioning and DNS. It does not measure Cloudflare
connector startup memory; the fixture uses the production connector slot's
30 MiB memory cap, but its reported usage is nginx usage. The production
Compose manifest still pins Cloudflared and checks its active-tunnel readiness.
Do not use the CI fixture as evidence of the Cloudflare process's memory use.
