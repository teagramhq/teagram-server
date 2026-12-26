# RPC performance harness

Measures every RPC desktop and web send at startup and in normal use against
an in-process teagramd on two fixtures: the scale account (5,000 contacts,
5,000 dialogs, a 1,000,000-message private chat, a 100,000-subscriber channel
and a 200,000-message group with photos) and a smaller account with scaled
data. The small fixture keeps at least 100 contacts for group membership, and
both fixtures stay within the server's contact limit. Both are seeded through
the store's write methods and the RPC upload path.

The fixture owner can sign in with username `perftestowner` and password
`perf-fixture-password-2026`. These fixed credentials exist only in this test
fixture.

### Fixture credential threat model

These are public test credentials, not secrets. The performance workflow makes
the PostgreSQL dumps anonymously downloadable in a public GitHub prerelease.
Anyone can download them and the manifest. A dump contains the
`perftestowner` account and the fixed password above; anyone restoring it into
an isolated test server can sign in and read or change that dump's fixture
database. The password and the release's visibility are not security
boundaries.

The fixture contains synthetic performance data only; production or user data
must never be seeded into it. The login test binds its in-process server to
loopback and must use disposable databases. This public distribution is
acceptable only because the account and its data are dedicated to performance
tests: the credentials grant access only where this fixture database is
restored. They do not grant access to production or any server without this
fixture account. Never restore these snapshots into production or a shared
service, and never reuse these credentials for another account. A release can
be removed from GitHub, but copies already downloaded, restored, cached,
archived, or mirrored cannot be recalled. If live data enters a fixture, treat
it as exposed, remove the release, rebuild the snapshot, and rotate any real
credentials it contained.

Per scenario and fixture it records p50 and p95 latency, statements per call
(including the delivery work the call triggers), rows read (from `EXPLAIN
ANALYZE` of every statement), allocated bytes and every sequential scan over a
table above 10,000 rows. The `messages.getSearchCounters dispatch wait`
scenario records server-side receive-to-dispatch waits for both the counters
request and its same-connection `help.getConfig` follow-up, plus the client
latency for `help.getConfig` while the counters query is active. Both 100x
maximum values must stay at or below 50 ms.

Before its measured samples, every scenario makes 6 unmeasured warm-up calls on
each fixture. They fill the plan cache and the buffer pool and cover the calls
that still pay for planning, so p50 and p95 describe the settled call. The
latency of the first calls on a new database connection is not measured.

`cmd/perfreport` judges the reports:

- Blocking from the first run: statement count and rows read against the base
  branch, the same statement count at 1x and 100x, rows read at 100x within 1.5x
  of 1x, no sequential scan, no statement Postgres cannot EXPLAIN, no failed
  scenario, the `contacts.getContacts` 100x p95 budget of 45 ms, and the
  `messages.getSearchCounters dispatch wait` 100x server receive-to-dispatch
  wait and client-observed `help.getConfig` latency ceilings of 50 ms.
- Reported on every run: p95 budgets (reads 20 ms, writes 50 ms, fan-out 2 s)
  and the 1x/100x p50 ratio. After 20 `main` runs, these checks block unless a
  scenario has a `timing` waiver. Independently, p50 regressions compare with
  the interleaved base or calibrated `main` history from the same fixture
  version and remain blocking even when a scenario has a timing waiver. That
  regression must exceed max(15%, 3
  standard deviations) and 2 ms. A timing failure is measured once more before
  it counts.
- `messages.getHistory jump to date` skips only the 1x/100x p50 ratio because
  its indexed query runs in low single-digit milliseconds. The harness captures
  and runs `EXPLAIN ANALYZE` on the RPC's SQL on both fixtures, so its p95
  budget, rows-read scale check, query-plan checks, and main-relative checks
  still run. Each CI measurement also removes the date index from disposable
  fixture clones and requires the same report judge to reject the resulting
  measured plan or row regression.

`required_scenarios.json` lists the scenarios the gate must see measured on
both fixtures. It is kept apart from the harness on purpose: a scenario dropped
from `scenarios()` still fails as unmeasured, and a run limited by
`TG_PERF_ONLY` fails rather than passing on a subset.

A check `main` already fails is listed in `known_violations.json` with the issue
that fixes it. A `timing` entry waives the scenario's p95 budget and 1x-to-100x
scale-ratio checks; it does not waive allocation growth or regressions against
the base branch. Base regressions cannot be listed. A sequential-scan entry
names one scan by the `table#fingerprint` the report prints (a hash of the full
statement), so any other scan in that scenario still fails.

## CI

`.github/workflows/perf.yml`. The fixture cache key includes
`fixture_test.go` and `server_test.go`. Main stores a v2 snapshot with a
`.fixture-metadata.json` provenance sidecar when that key is missing. Main
checks the cache on every run and refills it on a miss, even when the matching
public release already exists. A published release is left unchanged, while
an existing draft is resumed for publication. PRs prefer that snapshot, reuse
the legacy cache for measurement only, or seed fixtures on their branch when
neither cache is available; they then measure the base and head interleaved.
Reports carry the fixture version, and only matching versions contribute to
main's timing history. If the fixture seeder changed, the head is measured
without a base comparison.

The provenance sidecar records the commit that seeded the dump. It is cache
metadata, not a fixture asset. Each `main` run also publishes the snapshot as a
public prerelease named
`perf-fixture-<fixture version>`, where the version is the cache key suffix
(the Actions `hashFiles` value for `test/perf/fixture_test.go` and
`test/perf/server_test.go`). The release includes every file under the snapshot
directory and a `manifest.json`. Snapshot paths are
flattened into asset names by replacing `/` with `__`; a dump larger than
1,900,000,000 bytes is split into `<asset name>.part000`, `.part001`, and so
on; join numbered parts in order to reconstruct the file. The manifest has
`fixture`, `server_commit` (the seeding commit), `migration_revision`, and an
`assets` array containing each asset's `name` and `sha256`. The manifest itself
is not listed in that array. Releases stay prereleases and are never marked
latest. Consumers can download the assets anonymously from the release URL.

## Locally

Needs Docker and `atlas`. Two empty databases, migrated:

```sh
atlas migrate apply --url "$DSN_1X" --dir file://migrations
atlas migrate apply --url "$DSN_100X" --dir file://migrations
export TG_PERF_DIR=/tmp/perf TG_PERF_DSN_1X=$DSN_1X TG_PERF_DSN_100X=$DSN_100X
TG_PERF_SHRINK=50 go test -tags performance -run '^TestSeedFixtures$' -timeout 2h ./test/perf
go test -tags performance -run '^TestOwnerUsernamePasswordLogin$' -timeout 5m ./test/perf
make perf
```

`TG_PERF_SHRINK` divides the large fixture so seeding takes minutes; drop it
for the real sizes (about an hour). `TG_PERF_ONLY=<substring>` runs matching
scenarios only, `TG_PERF_SQL=1` logs each scenario's statements and
`TG_PERF_LOG=1` the server's log.
