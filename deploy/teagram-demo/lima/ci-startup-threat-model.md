# CI startup probe threat model

## Scope and trust boundary

The `test: compose` job starts a disposable Lima-shaped Compose stack on an
ephemeral GitHub-hosted runner, without cloudflared. Nothing in it is reachable
from outside the runner: the edge publishes only on the runner's loopback, and
the probe reaches it from a Compose network. The job opens no tunnel and calls
no Cloudflare service. The connected tunnel is gated after deploy by
`verify-runtime.sh` on lima.

## Assets and threats

The stack holds a fresh database, a disposable server identity, temporary blob
and key volumes, and per-run random database, auth-key, and Turnstile secrets.
It has no production data, account credentials, or Cloudflare token (the tunnel
env file is an empty placeholder that Compose reads but never uses). The server
image is built from the pull request revision. A defect in a container could
still reach other services on its Compose networks or consume runner resources.

## Controls

- The fixture creates a new database and volumes per run, generates its secrets
  locally, and seeds no accounts.
- Compose applies the production memory and process limits, the job and probe
  have timeouts, and the shell trap removes the stack and its volumes on success
  and failure.
- Every rendered service, including the one-shot migration and the reseed
  helper, pins both soft and hard `nofile` to 1048576. The probe checks the
  rendered configuration and inspects runtime containers; the report records
  both values. cloudflared is omitted because CI has no connected tunnel, while
  its rendered Compose limits are still checked.
- The probe sends one forwarded client IP through edge and checks teagramd's
  attribution log. It also sends a forged header from another backend peer and
  verifies that teagramd ignores it, and checks HTTP 400 for missing or duplicate
  headers at edge.

## Residual risk

CI does not measure cloudflared. Its memory evidence is the production sample in
the README and the post-deploy `verify-runtime.sh` check.
