# Demo image publishing threat model

## Scope and assets

This model covers the `publish-demo-image` job, its GitHub `TS_OAUTH_CLIENT_ID`
and `TS_OAUTH_SECRET`, the temporary Tailscale node tagged `ci-deploy`, and
pushes to `registry.tailaa4918.ts.net/teagram-server/teagram-server-demo`. The
assets are those credentials, the integrity of the built image and its digest
artifact, the registry contents, and the tailnet hosts reachable under the
`ci-deploy` policy. It does not cover compromise of GitHub or Tailscale
administration, the registry host, or a malicious change accepted on `main`.

## Trust boundaries and controls

The publisher runs only on a push to `main` after its required CI jobs succeed;
it does not run for pull requests. It uses the `demo` GitHub environment, which
provides its Tailscale OAuth credentials, on a GitHub-hosted runner and the
pinned Tailscale action. The action creates an ephemeral node and removes it
after the run. The job has `contents: read` and `actions: write` for checkout,
cache, and artifact handling; it does not have `packages: write`, a deploy SSH
key, or a Kubernetes credential. The image is built and loaded locally before
the Tailscale action runs. Dockerfile `RUN` instructions use BuildKit's default
network; the build does not request the `network.host` entitlement, and the
workflow removes the BuildKit builder before joining the tailnet. Only then
does the Docker Engine push the already-built image. A local probe confirmed
that a `RUN` instruction can reach the registry's tailnet IP when the host is
joined and BuildKit uses host networking, so this ordering is part of the
control: no build step executes while the `ci-deploy` node exists.
The workflow's `ping` input verifies registry reachability; it does not limit
the node's ACL.

The registry is reachable only from the tailnet and requires no registry login.
Tailnet reachability is therefore the push authorization boundary. The
`ci-deploy` tag and OAuth client are shared with the existing demo, dev,
QA-invite, and QA-bot workflows. A compromised node can reach every endpoint
permitted to that tag, not only the registry hostname. Tailscale ACLs are not
managed in this repository. Their current grants must remain limited to the
registry and the intended destinations and ports used by those workflows; the
Kubernetes deployment threat model also records a legacy API route associated
with this tag during migration.

The publisher records the digest printed by the Docker Engine push that sends
the image. Deployments use that digest artifact rather than resolving the SHA
tag, so changing a mutable tag cannot silently change an already selected
release. This does not protect against a compromised publisher producing a
malicious image and a matching digest artifact.

## Threats and residual risk

A compromised main workflow, build input, runner, or OAuth client could use
the `ci-deploy` network identity to push a malicious image and probe other
ACL-permitted endpoints. Because registry access has no separate login, the
ACL grant itself authorizes both pulls and pushes. The main-only gate, required
CI dependencies, pinned Tailscale action, minimal GitHub token permissions,
ephemeral runner and node, and digest-based deployment reduce exposure but do
not remove trust in `main`, the publisher, or the external ACL policy.

If the publisher or OAuth client is suspected compromised, disable publishing,
revoke the shared OAuth client credentials, remove its tagged nodes, and
restrict registry reachability while reviewing published digests and deployed
releases. The credentials are shared with other workflows, so restoring those
consumers is part of recovery. The tailnet ACL must be reviewed in its
administrative configuration because this repository cannot verify it.

The pinned action's node lifecycle and OAuth scope requirements are described
in the [Tailscale GitHub Action documentation](https://github.com/tailscale/github-action/blob/d1b6cd204f8dceda5b3eaad7f1f767be390056cd/README.md).
