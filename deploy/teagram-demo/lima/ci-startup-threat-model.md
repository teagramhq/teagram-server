# CI full-stack startup probe threat model

## Scope and trust boundary

The `test: compose` job starts a disposable Lima-shaped Compose stack on an
ephemeral GitHub-hosted runner. Its `cloudflared` container creates an
accountless Quick Tunnel to the `edge` service so the test can verify a
connected tunnel and probe `/healthz`. Treat the generated hostname as public:
Cloudflare logs it, and failure cleanup can copy those logs into the workflow
log. Anyone who learns the hostname can send requests to the edge while the
job is running.

## Assets and threats

The stack contains a fresh database, disposable server identity, temporary
blob and key volumes, and per-run random database, auth-key, and Turnstile
secrets. It has no production data, account credentials, or Cloudflare tunnel
token. The server image is built from the pull request revision and runs on a
Docker-enabled runner. Unauthenticated Internet traffic could probe exposed
HTTP, WebSocket, and MTProto endpoints, consume runner resources, or exploit an
application or container defect against the temporary stack. Open raw
registration would also let a caller create accounts and grow the disposable
database.

## Controls

- The probe's rendered Compose configuration sets `TG_REGISTRATION=closed`,
  `TG_PUBLIC_REGISTRATION=closed`, and
  `TG_ADVERTISE_DEMO_GUEST_SIGN_UP=false`. The startup check fails if any of
  those effective values drift.
- The fixture creates a new database and volumes for each run, generates its
  secrets locally, uses no account seed data, and does not provide a named
  Cloudflare tunnel credential.
- Compose applies per-service memory and process limits. The job and probe
  have timeouts, and the shell trap removes the stack and its volumes on both
  success and failure.

## Residual risk

Closing registration prevents remote account creation, but it does not make
the Quick Tunnel private. Requests can still reach the demo edge and any
unauthenticated endpoints while the job runs. This is accepted for a short
probe against empty, disposable state with no production credentials. Do not
use this tunnel pattern for production data or secrets. If the probe later
needs real data or credentials, replace the Quick Tunnel with an ingress that
has an explicit access policy before adding them.
