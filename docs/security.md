# Threat model: admin login and pending password admission

## Assets and boundaries

The controls covered here protect the availability of the admin login and the
capacity available to clients completing `auth.checkPassword`. The raw admin
token is a secret; the server is configured with its hash, and Postgres stores
the shared admission state. Admin login attempts are keyed from the HTTP
connection's `RemoteAddr`,
normalized to an IPv4 `/32` or IPv6 `/64`. Forwarded headers are not trusted.
Pending-login admission begins when a client reaches
`SESSION_PASSWORD_NEEDED`; each admitted connection occupies one fleet-wide
slot until disconnect or the absolute connection lifetime ends.

## Abuse cases and controls

| Abuse case | Control and remaining risk |
|---|---|
| Guessing the admin token | `POST /admin/login` charges a shared Postgres counter before parsing the body, checking Origin/CSRF, or comparing the token. The first five attempts per network in 30 seconds are immediate. Each later attempt waits two seconds, then still reaches normal validation; this is throttling, not a lockout. Attackers using multiple network buckets get independent budgets. Keep the token high-entropy and restrict admin network access. |
| Draining the admin login budget | Malformed or cross-origin POSTs also consume the source network's budget because admission precedes request validation. Requests from clients behind one reverse proxy share its socket peer address and can delay each other's logins. Restrict proxy access to the admin listener; the handler does not infer client identity from forwarded headers. |
| Holding password-required connections | Postgres leases cap pending password logins at 1024 by default across replicas. A client that reaches `SESSION_PASSWORD_NEEDED` can occupy a slot, so a coordinated attacker may temporarily deny other pending logins, but cannot exceed the cap. Each connection closes at the ten-minute pending-login lifetime; disconnect releases its lease sooner. Setting `TG_MAX_PENDING_LOGIN_CONNS=0` disables this bound. |
| Losing a replica during admission | Lease expiry reclaims abandoned rows after the owner disappears. The lease TTL is one second longer than the ten-minute connection lifetime, so a failed release can temporarily consume a slot but cannot persist indefinitely. |

## Database failures

Postgres is required for both shared controls. An unavailable database or a
missing migration is not treated as an unlimited budget and does not fall back
to per-process state. An admin login rate-limit error is logged and returns a
generic HTTP 500 before the handler reads the submitted credentials. A pending
login lease acquisition error is logged and the connection is closed before it
can continue through the password-required state. These failures reduce
availability while preserving the admission bounds. If a lease release fails,
the row remains until its expiry and may temporarily reduce available capacity.

The admin limiter uses the existing `rate_limits` schema. Pending login
admission requires the `server_limit_leases` migration on the shared database.

## PostgreSQL query diagnostics

The PostgreSQL 18 configuration enables `log_min_duration_statement = 250ms`
and loads `pg_stat_statements`. Treat both surfaces as sensitive operational
data because they can expose SQL text and workload metadata.

For the recurring review queries, cadence, and action thresholds, see the
[PostgreSQL statistics review](postgres-stats-review.md).

### Sensitive data exposure

Slow-query logs include the SQL text of each completed statement that takes at
least 250 ms. The configuration does not set `log_parameter_max_length`; its
PostgreSQL 18 default is `-1`, so bind values can be logged in full for these
statement-duration messages. The default
`log_parameter_max_length_on_error = 0` omits bind values from error messages,
but error logs can still include SQL text. Literal values embedded in SQL are
not redacted. Query text can contain user content, account identifiers, or
other sensitive values, so log entries must not be treated as anonymized.
See [PostgreSQL 18 logging settings](https://www.postgresql.org/docs/18/runtime-config-logging.html).

`pg_stat_statements` retains representative query text, query identifiers,
database and role identifiers, and execution counters. It normally replaces
literal constants with placeholders, but PostgreSQL documents cases where
constants can remain visible, including high entry churn. Statistics are saved
across restarts by default and this repository configures no age-based reset.
Treat the view and its query-text file as sensitive as well. See the
[PostgreSQL 18 `pg_stat_statements` documentation](https://www.postgresql.org/docs/18/pgstatstatements.html).

### Log access and retention

The production PostgreSQL StatefulSet publishes no external service port.
PostgreSQL writes to standard error, which is available through Kubernetes pod
logs. The repository does not configure cluster log forwarding, retention, or
at-rest encryption, so those controls belong to the cluster logging and access
policy. Cluster users able to read the pod logs can access the sensitive query
text described above. See the [k3s deployment guide](../deploy/k8s/README.md)
for the current production topology.

Use `kubectl logs --namespace teagram statefulset/postgres` to read the
PostgreSQL pod logs. Restrict cluster API access to trusted operators.
Forwarded log destinations inherit the same sensitive-data classification and
need access and retention controls of their own.

### Statistics-reader boundary

The `pg_stat_statements` migration revokes `SELECT` on
`public.pg_stat_statements` and `public.pg_stat_statements_info`, and `EXECUTE`
on their read functions, from `PUBLIC`. It grants those same privileges to the
predefined `pg_read_all_stats` role. PostgreSQL allows members of that role, as
well as superusers, to see query text and query identifiers for statements
executed by other database roles. Only explicitly trusted database readers
should be made members of `pg_read_all_stats`; it is not a statistics-only view
of redacted queries. The migration does not grant membership to application
or probe roles, and the migration test verifies that `browser_acceptance_probe`
cannot read these objects.

The production runtime receives `TG_POSTGRES_DSN` from the external
`postgres-credentials` Secret. This repository does not provision a separate
least-privilege application role, so the runtime credential is inside the
trusted reader boundary: compromise of it can expose query statistics and the
database contents the application already accesses. The `pg_read_all_stats`
grants do not contain that risk or provide isolation from the application.

# Threat model: profile-photo clear and request replay

## Assets and boundaries

The clear RPC acts on the authenticated account's current profile-photo
selection. It accepts the empty-photo input, not a caller-selected owner or
file ID. The handler passes the authenticated owner to the store, which scopes
the current-state, gallery, upload-receipt, and clear-receipt operations to
that owner. A clear removes the profile/gallery reference and advances the
profile revision; it does not erase file bytes or unrelated message, chat, or
channel references. File reclamation and erasure of those other references are
separate operations.

PostgreSQL is the shared boundary for serialization across server replicas and
for durable retry identity. A clear receipt stores the owner and
`(auth_key_id, session_id, msg_id)` tuple, a random operation key, and optional
historical file and revision IDs. It contains no photo bytes. The transport
tuple stays in the local receipt table; recovery uses the separate opaque
operation key. Receipts older than 90 days no longer match a replay and are
pruned for that owner on a later clear. Treat the database, backups, and query
diagnostics as sensitive because the receipt IDs can be joined to account and
photo metadata.

## Abuse cases and controls

| Abuse case | Control and remaining risk |
|---|---|
| An account tries to clear another account's photo | The RPC derives its owner from the authenticated MTProto request and accepts no target ID. Store queries and the current-photo/gallery relationship are owner-scoped. A stolen session can still clear its own account's current photo. |
| A completed clear is replayed after a new photo is selected | The store checks the durable receipt for the same owner, auth key, session, and message ID before reading the current selection. Clear, receipt, and rate charge commit in one transaction under the per-owner advisory lock. A match does not resolve or delete the newer selection. After 90 days the receipt no longer deduplicates; MTProto's separate message-ID age check remains the wire-level bound for old requests. |
| Concurrent retries repeat the clear or consume extra rate budget | The shared per-owner lock serializes replicas. Only the first request with a new tuple clears and charges `update_profile`; same-tuple retries return through the receipt path without another charge. Each fresh tuple is rate-limited. Same-tuple retries still use database and lock capacity, and lock contention can return `FLOOD_WAIT_1` after the one-second wait. |
| A database error leaves a photo cleared but no receipt, or charges without clearing | The clear, receipt insert, and rate-limit update share one transaction, so a failed transaction rolls back all three. Database unavailability can reduce availability; the handler returns a generic internal error for storage failures. |
| Operators mistake profile clear for complete personal-data erasure | The operation removes the current gallery reference, not the underlying file bytes or references outside the profile gallery. Those have separate retention and erasure controls and must be considered for a full erasure request. |

# Threat model: published input policies and username authentication

## Assets and boundaries

The protected assets are account identity, username ownership, authentication
code state, and the binding between an authenticated key and its account. An
unauthenticated client can request `help.getAppConfig` before sign-in. That
response publishes the accepted username syntax and other client-facing input
bounds. Username values also arrive from untrusted clients through
`auth.sendCode`, `auth.signIn`, and `auth.signUp`; client-side checks do not
establish trust.

## Abuse cases and controls

| Abuse case | Control and remaining risk |
|---|---|
| A client ignores the advertised username rules or sends a crafted username | The server validates usernames in each auth entry point using the same minimum length, maximum length, and pattern constants that `help.getAppConfig` publishes. Auth handlers normalize accepted usernames to lowercase. Reserved-name checks remain server-side. A client can still submit arbitrary requests, but malformed values do not skip server validation. |
| A caller probes usernames or floods code and sign-up requests | `auth.sendCode` and active-mode `auth.signUp` apply per-IP rate limits before identifier-dependent lookup or admission. Registration mode, invite checks, and configured Turnstile verification gate account creation. These controls bound abuse volume; the existing sign-in flow can return different states for existing and new usernames, so it is not an account-privacy boundary. |
| A caller reads app config to obtain authentication data | `help.getAppConfig` is intentionally available before sign-in and exposes policy values and registration mode. It contains no login codes, credentials, or account records. The rules make valid client behavior predictable but do not grant authentication or account creation. |

The published username policy is advisory to clients; the server remains the
enforcement boundary. This change does not alter login-code verification,
password verification, session binding, or account admission semantics.

# Threat model: signup Turnstile verifier

## Scope and trust boundary

This model covers the optional server-side Turnstile check on `auth.signUp`.
The protected assets are account creation under the configured registration
policy, the Cloudflare Siteverify secret, and the demo QA bypass token. Signup
RPCs and their challenge tokens are attacker-controlled; the site key is
public. The server process, its startup configuration and secret mounts, the
deployment operators, and Cloudflare's Siteverify endpoint over HTTPS are
trusted. A successful challenge is an anti-automation signal, not proof of
identity or authorization. Registration mode, invite validation, and signup
rate limits remain independent server-side controls.

## Construction and configuration

`cmd/teagramd` creates the verifier from the `TurnstileConfig` loaded and
validated at startup. The gate is disabled when credentials are unset. When
enabled, configuration requires the public `TG_TURNSTILE_SITE_KEY` and exactly
one Siteverify secret source: `TG_TURNSTILE_SECRET_KEY_FILE` (preferred) or
`TG_TURNSTILE_SECRET_KEY`. The secret stays server-side and remains in process
memory while the verifier is in use. `NewTurnstileVerifierWithConfig` takes
explicit values; the runtime relies on callers supplying validated startup
configuration, since the constructor itself does not enforce the deployment
policy. Any other in-process caller is therefore inside the trusted
configuration boundary.

`TG_TURNSTILE_HOSTNAMES` is a comma-separated list of exact DNS hostnames,
defaulting to `web.teagram.io`. The demo allows `web.teagram.io` and
`demo.teagram.io`. The verifier normalizes case and a trailing dot, then
requires Siteverify success, the expected action, and an exact hostname match.
This check uses Cloudflare's response, not a client-supplied `Host`, `Origin`,
or RPC field; wildcards are not supported. Operators must keep the list limited
to hostnames that should be allowed to submit signup challenges. Local and CI
test mode accepts only Cloudflare's official test key pairs and refuses to
start when a public `*.teagram.io` deployment hostname is advertised.

With proxy-v2 client-address trust, the verifier may send the connection
address reported by the allowlisted proxy to Siteverify. Direct socket peers
and client-provided forwarding headers do not become this value. The verifier
posts to the fixed HTTPS Siteverify endpoint, disables redirects, bounds the
token and response sizes, limits concurrent checks, and fails closed on
provider errors, malformed responses, action mismatches, or host mismatches.
After verification, signup still passes through registration, IP-rate-limit,
session-state, username, and invite checks.

## Demo QA bypass

`TG_TURNSTILE_QA_BYPASS_TOKEN_FILE` is an operator-provisioned static token
loaded at startup. Configuration permits it only when the advertised stack
includes `demo.teagram.io` and no production Teagram hostname; it must contain
32 to 256 allowed characters and must differ from the Siteverify secret. The
demo mounts this file into `teagramd` and the isolated, one-off `demo-probe`
service used during deploy verification. The probe uses it only as a signup
action token for `auth.sendCode`; it does not print or export the token. A
constant-time exact match bypasses Siteverify only for the `signup` action. It
is not one-use: anyone who obtains it can reuse it while it remains configured.
Use of it still requires the normal registration policy, signup IP limit, and
account-admission checks. It is not a production credential or a recovery path.

## Abuse cases and residual risk

| Abuse case | Control and remaining risk |
|---|---|
| A caller removes or forges the challenge UI or submits a fabricated token | The server verifies the token with Siteverify and checks its action and exact response hostname. This does not establish the caller's identity; distributed callers can still obtain valid challenges. |
| An operator uses test credentials on a public stack | Test mode accepts only Cloudflare's official test key pairs and rejects advertised public Teagram deployment hostnames. Test mode does not open registration or disable signup limits. |
| The hostname allowlist includes an unintended site | Only exact configured hostnames match, but every configured hostname broadens the accepted Siteverify response set. DNS syntax validation cannot decide which domains the operator intended. |
| The demo QA token leaks | A holder can skip the challenge repeatedly on the demo stack until the token is rotated and the server restarted. Registration rules and the signup IP limit still apply; distributed sources can multiply per-IP budgets. |
| Cloudflare Siteverify is unavailable or the verifier is saturated | Verification fails closed; callers cannot complete signup until the provider or local capacity recovers. This preserves the gate at an availability cost. |
| Turnstile is left unconfigured | Signup has no Turnstile check by design. The configured registration policy, invite checks, and rate limits remain the admission controls. |

The host, deployment configuration, and secret-file access are part of the
trusted boundary. Compromise of them can expose the Siteverify credential or
demo bypass token; Turnstile does not protect against a compromised server or
operator.

# Threat model: v1 fragment invite links

## Assets and trust boundary

This model covers v1 links for joining a channel and redeeming a user-issued
registration invite, plus the paths that revoke those invites. Operator-issued
registration invites are separate bearer secrets returned by the server CLI,
not v1 URLs. The protected assets are channel membership, invite-backed
account admission, and the ability to revoke an outstanding invite. A v1
`#~` fragment carries the channel or user-issued invite secret as a bearer
credential; it is not proof of the recipient's identity and is not safe to
publish.

The server process, its database, the deployment operator, the configured
public DNS/TLS endpoint, and the landing application are trusted. The operator
sets `TG_PUBLIC_LINK_PREFIX` to the HTTPS origin where the trusted landing app
runs. Startup validates its URL syntax, but cannot establish domain ownership.
The v1 target's optional host is separately set by `TG_FRAGMENT_LINK_HOST`;
when omitted it selects `server.teagram.io`. That host routes the target to a
Teagram server and is not the landing origin. Link generation uses these
validated configuration values, not request `Host` or `Origin` headers.

The v1 code is an encoding, not a signature or encryption. The landing origin
is not cryptographically bound to it. Browsers omit a fragment from the initial
HTTP request, but JavaScript served by the landing origin can read it. A person
who changes the origin and opens the resulting URL can disclose the fragment
to that origin. Operators and clients must therefore use only the configured,
trusted landing origin, and must keep complete links out of public posts,
logs, analytics, and other untrusted storage.

## Redemption and revocation

An attacker may submit arbitrary link values or redeem a complete link they
obtained from a recipient, copied URL, or exposed client state. A live channel
invite grants the ability to request channel admission; a registration invite
grants the ability to attempt invite-mode signup. Channel admission checks the
stored invite state. Registration redemption checks the stored state, expiry,
and current registration policy. Knowing a link does not grant channel
administration, user identity, or any other account authorization.

For channel revocation, `messages.revokeExportedChatInvite` requires an
authenticated, unbanned channel member with role 1 or higher. A v1 fragment
must decode as a channel-invite target whose embedded server host matches this
server's configured `TG_FRAGMENT_LINK_HOST`; the bare fragment is accepted.
A full v1 URL is accepted only as an HTTPS root URL without credentials or a
query, but its outer hostname is not an authorization check. The server does
not fetch that URL. Legacy path-form links are converted only for the current
or configured previous public prefixes, plus the historical `t.me` form.
Unknown hashes do not reveal whether an invite exists.

User-issued registration invites are revoked by invite ID through an
authenticated request, and the store permits the issuing account to revoke
only its own invite. Operator-issued registration invites are revoked through
the operator's `teagramd invite revoke` command. A link holder cannot revoke an
invite merely by possessing its bearer secret. Redemption and revocation race
according to the server's transactional invite state; once revocation commits,
later redemption is refused.

## Abuse cases and residual risk

| Abuse case | Control and remaining risk |
|---|---|
| A recipient forwards or publishes an invite link | Possession is intentional bearer access. Anyone who obtains the full fragment can try to redeem it until its server-side state becomes unusable or an authorized owner revokes it. |
| An attacker crafts a fragment or substitutes another server host | The codec rejects malformed and non-canonical fields; channel revocation also requires the embedded host to match this server. Server-side invite lookup and state checks remain authoritative. The codec itself does not authenticate a link. |
| A link is opened on an attacker-controlled landing origin | The origin is not bound into the v1 code, and its JavaScript can read the fragment. Use the configured trusted origin; the server cannot protect a secret after a recipient opens it on an untrusted site. |
| A non-admin attempts to revoke a channel invite | The server checks authenticated membership, role, and ban state before changing invite state. Unknown hashes and unauthorized channel access do not disclose invite existence. |
| A user attempts to revoke another account's registration invite | The store binds user-issued invite revocation to the authenticated inviter. Operator-issued invites require the operator command and access to the server's trusted runtime. |

# Threat model: private message-search postings

## Assets and boundaries

`message_search_postings.lexeme` and
`message_search_posting_counts.lexeme` store normalized plaintext terms derived
from private message bodies, alongside owner, dialog, and message identifiers
or per-dialog frequencies. They are not hashes or anonymized representations:
common and distinctive terms can reveal message content, and counts reveal how
often a term occurs in a dialog. Treat both tables, their indexes, database
backups, and database access as sensitive at least as the source `messages`
rows. The `message_search_unready_dialogs` table contains owner and dialog
identifiers, but no message text or lexemes. The search query itself is
sensitive too: slow-statement diagnostics can retain bound search text under
the existing [PostgreSQL diagnostic policy](#postgresql-query-diagnostics).

`messages.search` passes the authenticated MTProto owner ID to the store. Both
search paths constrain the owner and dialog; the postings path joins back to
the same owner-local message row and rechecks the complete query, deletion
state, and expiry before returning source message rows. No RPC returns posting
lexemes. The migration adds no row-level security or per-owner database grants;
tenant isolation is enforced in application SQL. The production runtime uses
the shared database credential supplied by `postgres-credentials`, so a
database operator or compromised runtime credential can read lexemes across
owners, as it can read source messages.

## Abuse cases and controls

| Abuse case | Control and remaining risk |
|---|---|
| A caller selects another owner's or another dialog's terms | The RPC derives the owner from the authenticated request; the store query scopes by owner and dialog, joins on the same owner, and rechecks the source message's full text vector and visibility. This is application-layer isolation, so a query or store authorization defect could cross that boundary. |
| A database reader infers private text from the postings | Lexemes are stored in plaintext form and can be dictionary-matched. This migration adds no separate encryption or reader role. Restrict database and backup access under the same controls as message content; do not treat postings as de-identified data. |
| An edit, delete, or expiry leaves searchable terms behind | The database trigger replaces postings in the same transaction as a text or dialog change, and removes them on soft delete. Hard deletion of a source message cascades to its postings. Search excludes expired messages immediately; the existing five-minute bounded history sweep marks expired copies deleted, which removes their postings transactionally. If that worker is delayed or failing, physical removal can lag while the search filter still hides the message. |

## Retention, erasure, and rollback

There is no separate posting lifetime. Live postings follow the corresponding
message copy: edits replace them, soft deletion removes them, and hard deletion
cascades to them. Per-dialog counts are updated in the same transaction and
removed when a lexeme has no remaining posting in that dialog. A soft-deleted
message body remains in its tombstone row in `messages`; removing its postings
is not full erasure of that source body. Expired copies are also soft-deleted
by the periodic history sweep. The server does not set a general expiry for
message history, so messages without a TTL remain until the existing
message-delete path changes them. User deletions do not scrub already-created
database backups; backup retention remains an operator control, as described in
[self-hosting](self-hosting.md#back-up-and-restore).

An application-only rollback leaves the additive triggers active. Older code
ignores the postings and counts, but new message writes continue populating
them and the rollback does not erase existing lexemes. Stopping that
collection or erasing the live derived rows requires a separately planned
schema operation; dropping the postings table does not erase source messages or
backup copies. See the
[migration behavior](migrations.md#ordered-message-search-postings) for the
additive schema details.

## SQLite FTS5 indexes

The SQLite search migration creates FTS5 indexes over message bodies, channel
post bodies, user first and last names, and channel titles. FTS5 stores
searchable terms and row identifiers in shadow tables. Those terms are not
anonymized: common or distinctive words and names can reveal the source text.
Treat the indexes, source tables, database copies, and backups as sensitive at
least as the indexed content.

The shadow tables live inside the same SQLite database file as the source
tables. SQLite opens that file through the Adiantum VFS with the database key;
the migration creates no separate search-index file. This protects a copied
database only while the key remains unavailable. A process or operator with
database access and the key can read the index and source rows, including data
across owners; SQLite has no per-owner database grants for these tables.

Global search also keeps one row per distinct normalized plaintext token for
each message in `_sqlite_message_search_postings` and each channel post in
`_sqlite_channel_message_search_postings`. Their B-tree indexes scope candidate
lookups by owner or channel before matching query terms. These tables are in the
same encrypted database and carry the same confidentiality and access risks as
the FTS5 shadow tables. Text edits replace their tokens transactionally and
hard deletes cascade to them; soft deletion and expiry hide rows from search
but leave their tokens stored, as with FTS5.

Search queries join FTS candidates back to source rows and apply the relevant
owner, contact, channel-visibility, membership, history-floor, deletion, and
expiry filters. The index is not an authorization boundary: a query or store
defect could expose a term or source row across those scopes. Changes to source
text, names, or titles and physical source deletes update the corresponding
FTS terms transactionally. Soft deletion and expiry hide messages from search
but do not remove their terms from the FTS index; those terms remain until the
source row is physically deleted or its indexed text is replaced. Database
and backup retention still apply after deletion.

# Threat model: private message content in SQLite

## Assets and boundaries

SQLite message writes persist message text and serialized entities in
`messages` and `channel_messages`, alongside owner or channel, peer, sender,
and message identifiers. Private chats have a copy per owner, so a body can be
present in two rows. Entity data can also reveal mentions and referenced
objects. Normal chat messages are not end-to-end encrypted: the server handles
their readable content. Secret-chat payloads remain client-encrypted.

The Adiantum VFS encrypts the SQLite database with the store's configured
32-byte master key. `Store.Open` also uses that key to encrypt auth-key values.
The database is shared across owners and SQLite has no per-owner grants;
application handlers and queries enforce ownership and channel visibility.
The message-write queries run inside the authenticated send path, which builds
the owner-specific rows. The write query itself is not an authorization
boundary.

## Abuse cases and controls

| Abuse case | Control and remaining risk |
|---|---|
| Someone obtains a copy of the SQLite database | Adiantum protects database content while the key is unavailable. A reader who also obtains the key can decrypt message text, entities, and auth-key values. Restrict access to the key and database copies to trusted operators. |
| A caller reads or writes another owner's message | Ownership is enforced in application code, not by SQLite grants. The authenticated send path selects the owner rows, and read paths apply their authorization and visibility checks. A query or handler defect could cross that boundary. |
| A privileged operator or compromised process reads live data | The running service has the key and handles normal message text in readable form. At-rest encryption does not protect data from that process or an operator with both database and key access. |
| Deleted content remains available | This path keeps existing message retention behavior: soft-deleted source rows may retain their body, and deletion does not remove copies already in backups. See the [private message-search postings model](#threat-model-private-message-search-postings) for source-row and backup retention details. |

This change adds no separate message lifetime, per-owner database role, or
message-content encryption scheme. Protect the database, its backups, the
configured key, and the running service as parts of the same sensitive data
boundary.

# Threat model: WebSocket failure diagnostics

## Assets and boundaries

The `/apiws` serve-failure and matching transport-close records can include an
`auth_key_id` after the server has read an auth-key identifier, but they do not
include `peer_addr`. The identifier is a stable pseudonymous session reference;
an operator with access to auth-key records can map it to a stored session and
its account. These records omit auth-key bytes, request payloads, tokens, and
account IDs. Database lookup errors expose a PostgreSQL SQLSTATE and an
allowlisted category, or a safe network failure summary. Arbitrary database
messages, detail, and hint fields are omitted.

Separately, auth-key lookup misses and exchange lookup misses produce sampled
`server rejected MTProto auth key` records. These include `reason`,
`auth_key_id`, `peer_addr`, `event_time`, and `suppressed`. The peer address is
personal network data; these rejection records do not include auth-key bytes,
request payloads, tokens, or account IDs.

## Abuse cases and controls

| Abuse case | Control and remaining risk |
|---|---|
| A reader correlates a WebSocket failure with its transport close or later failures | The shared auth-key ID can match WebSocket failure and close records and can be associated with a session or account by a reader with auth-key record access. Those records omit `peer_addr`, so they do not reveal the source network address. Restrict access and treat the identifier and timing as sensitive personal data. |
| A reader correlates rejected auth-key attempts with their source network | The separate sampled `server rejected MTProto auth key` record for lookup misses and exchange lookup misses includes both `auth_key_id` and `peer_addr`, as well as `reason`, `event_time`, and `suppressed`. Treat the peer address as personal network data and restrict access to trusted responders. |
| A log reader obtains session or request secrets | WebSocket failure, close, and auth-key rejection records omit auth-key bytes, request payloads, and tokens. Auth-key lookup errors expose only a PostgreSQL SQLSTATE and allowlisted category or a safe network failure summary, not arbitrary database messages, wrapped error text, detail, or hint. |

## Log access and retention

These records are written to the production `teagramd` pod logs. Cluster users
with log access can read them; the repository does not define log retention or
at-rest encryption for the cluster. Restrict access to trusted responders and
apply separate access and retention controls to forwarded copies. See the
[k3s deployment guide](../deploy/k8s/README.md) for the current production
topology.

# Threat model: TCP and WebSocket connection timeout diagnostics

## Assets and boundaries

Admitted TCP connections and WebSocket (`/apiws`) connections whose upgrade
succeeds receive a server-generated timestamp-and-counter connection ID. Open
records carry the ID, and close and timeout records carry the ID and
`opened_at`, so a socket remains identifiable when its open record was sampled
out. TCP open records are emitted only after any required PROXY header is
parsed and global and per-network pre-auth admission succeeds. WebSocket open
records are emitted only after the HTTP upgrade succeeds; the socket has
already passed address establishment and pre-auth admission by then. HTTP
requests that fail before the upgrade completes and sockets refused before
admission have no open record. Because unauthenticated clients can connect and
close repeatedly, open records for both transports are sampled to one per
10-second server window and report the number suppressed. Authenticated
idle-timeout records carry the MTProto auth-key ID and session ID when known,
the last frame received time, the expired read deadline and its source, and the
close time. The connection ID is not an authentication token. The auth-key ID
is a stable pseudonymous identifier; an operator with access to auth-key records
can map it to a stored session and account. These fields reveal connection
timing and, across reconnects, activity associated with the same auth key. The
lifecycle and timeout records covered here do not include auth-key bytes, RPC
payloads, or raw peer IP addresses.

## Abuse cases and controls

| Abuse case | Control and remaining risk |
|---|---|
| A log reader correlates one socket's lifetime | The connection ID joins sampled open records with close and timeout records. TCP failures while resolving the client address or reading the PROXY header before admission have no open record and, when sampled, are reported as `transport negotiation error`; WebSocket requests that fail before a successful upgrade also have no open record. Global and per-network pre-auth cap refusals have no open record, but use their own sampled `connection refused at the pre-auth cap` and `connection refused at the per-network pre-auth cap` records, respectively. `opened_at` keeps close records identifiable when the open line was suppressed and gives a server-side lifetime reference. It is generated by the server and is not accepted as a credential. |
| A log reader correlates reconnects or identifies an account | The auth-key ID and session ID make authenticated timeout records linkable; a reader with database access can map the stable auth-key ID to an account. Treat the identifiers and timing as sensitive personal data and restrict log access to trusted responders. |
| An unauthenticated peer floods the log with short-lived connections | Open records are sampled independently from close records and report `suppressed`, bounding the synchronous open-log writes per server. This does not bound connection attempts or other log classes; retained logs follow the cluster logging and retention policy. |
| A log reader obtains authentication secrets, request contents, or a source IP from these records | The TCP and WebSocket lifecycle and timeout records omit auth-key bytes, request payloads, and raw peer IP addresses. Other log record types have their own fields and threat models. |

## Log access and retention

Cluster users with pod-log access can read these records. The repository does
not define production log retention or at-rest encryption; restrict cluster
log access to trusted responders and apply separate controls to forwarded
copies. See the [k3s deployment guide](../deploy/k8s/README.md) for the current
production topology.

# Threat model: empty ephemeral welcome-message RPC (MAIN-4842)

## Assets and boundaries

`ephemeral.getWelcomeMessages` accepts a caller-supplied peer and hash. This
implementation stores no welcome messages and always returns
`ephemeral.welcomeMessages` with hash `0` and an empty `messages` vector. The
handler decodes requests through `decodeLaunchGetterRequest`, which rejects a
request with no authenticated user as `AUTH_KEY_UNREGISTERED` before decoding
its body. It does not read or write storage, check peer membership, or use the
peer or hash in its response. The other `ephemeral.*` methods remain
unregistered.

The RPC exposes no peer-specific or user-generated data. A signed-in caller
can name any peer, including one they cannot access, but the constant response
reveals neither whether that peer exists nor whether welcome messages are
configured. MTProto authentication and assignment of the authenticated user
ID are upstream of this handler and are outside this method-level model.

## Abuse cases and controls

| Abuse case | Control and remaining risk |
|---|---|
| An unauthenticated or provisional session invokes the method | The shared authenticated-getter path rejects unauthorized sessions with `AUTH_KEY_UNREGISTERED`; the dispatcher test covers unauthenticated and provisional sessions. |
| A signed-in caller probes another peer for welcome-message content or existence | The handler ignores the peer and hash after decoding, performs no storage lookup, and returns the same empty result for every request. It cannot enumerate stored content because this implementation stores and returns none. |
| An authenticated caller repeats requests to consume resources | This handler adds no method-specific throttle. Calls still consume ordinary request processing and response bandwidth, but do not trigger database work or accumulate state. |

Adding stored or peer-specific welcome messages changes this boundary. Before
returning such data, the handler must authorize access to the requested peer
and tests must show that an authenticated caller cannot read or enumerate
welcome messages for a peer they cannot access.
