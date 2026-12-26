.PHONY: tools-check check-catalog-deps sqlc generate templ css migrate-new migrate test test-unit test-unit-packages test-unit-packages-rest test-go-shard test-fleet-cap test-db test-sqlite check-sqlite-opt-outs perf docker-bridge lint lint-format lint-sql sqlfluff-install build run

# sqlc lives in a separate tools module (tools/go.mod) so its broken transitive
# dep graph (grpc test deps -> a non-existent gonum package) stays out of the
# main module. We build the pinned binary into ./bin and run it from repo root.
tools-check: bin/sqlc
	@command -v atlas >/dev/null 2>&1 || { echo "atlas not installed: see https://atlasgo.io/getting-started"; exit 1; }
	@echo "tools ok: sqlc $$(./bin/sqlc version), atlas $$(atlas version | head -1)"

check-catalog-deps:
	./tools/check-catalog-deps.sh

bin/sqlc:
	go -C tools build -o "$(CURDIR)/bin/sqlc" github.com/sqlc-dev/sqlc/cmd/sqlc

SQLPORT_SOURCES := $(filter-out %_test.go,$(wildcard tools/cmd/sqlport/*.go tools/sqlport/*.go))
SQLPORT_TARGET := $(if $(wildcard tools/go.mod),bin/sqlport)
SQLPORT_COMMAND := $(if $(SQLPORT_TARGET),"$(CURDIR)/bin/sqlport",:)

bin/sqlport: $(SQLPORT_SOURCES) tools/go.mod tools/go.sum
	go -C tools build -o "$(CURDIR)/bin/sqlport" ./cmd/sqlport

sqlc: bin/sqlc $(SQLPORT_TARGET)
	"$(CURDIR)/bin/sqlc" generate
	$(SQLPORT_COMMAND)

sqlfluff-install:
	python3.12 -m venv .venv-sqlfluff
	.venv-sqlfluff/bin/python -m pip install --require-hashes -r tools/sqlfluff-requirements.txt

lint-sql:
	@test -x .venv-sqlfluff/bin/sqlfluff || { echo "run make sqlfluff-install first" >&2; exit 1; }
	.venv-sqlfluff/bin/sqlfluff lint --config .sqlfluff internal/store/queries

templ:
	templ generate ./internal/admin/

internal/admin/ui/node_modules: internal/admin/ui/package-lock.json
	npm install --prefix internal/admin/ui
	touch internal/admin/ui/node_modules

css: internal/admin/ui/node_modules
	npx --yes @tailwindcss/cli@4.3.3 \
		-i internal/admin/ui/input.css \
		-o internal/admin/assets/dashboard.css \
		--minify

generate: sqlc templ css

# Diff the current migration dir against the desired schema into a new file.
# Usage: make migrate-new name=add_sessions
migrate-new:
	atlas migrate diff "$(name)" --env local

migrate:
	atlas migrate apply --env local

# -race is not optional here: the hard parts of this server are ordering
# (Conn.Push/writeMu, per-owner pts, store lock ordering), and a plain run
# passes a build that corrupts state under concurrent load.
#
# e2e runs in its own invocation with -count=1, and the packages below exclude
# it so it is not run twice. Go caches a test result keyed on the package's
# sources and recorded inputs, so a commit that changed only another package
# replays e2e's earlier result — the run then reports success for an
# end-to-end path that never started on that commit. That is exactly the layer
# where wiring and environment breakage shows up, so it is re-run every time;
# every other package keeps its cache.
#
# -timeout 20m: the uncached race-instrumented fixture suite can exceed 15m
# under runner load. test-go has a 35m bound; after its observed 6m29s
# preparation, that leaves about 8m30s for Go's goroutine dump and diagnostics.
E2E_PKG := github.com/teagramhq/teagram-server/test/e2e
FLEET_CAP_TEST := TestFleetSnapshotCountsExactlyAtCapAndDisablesDistinctAboveIt
STORE_TEST_PKG := github.com/teagramhq/teagram-server/internal/store
STORE_SQLITE_TEST_PKG := github.com/teagramhq/teagram-server/internal/store/sqlite

test: docker-bridge
	$(TESTENV) go test -race -timeout 20m -skip '$(FLEET_CAP_TEST)' $$(go list ./... | grep -v '^$(E2E_PKG)$$')
	$(TESTENV) go test -race -count=1 -timeout 20m $(E2E_PKG)
	$(MAKE) test-fleet-cap

# All packages except e2e. Agent runtimes share the host CPU with sibling
# workdirs; e2e takes ~300s and starves under contention, producing spurious
# timeouts that are not code bugs. Use this for fast development-loop feedback.
# `make test` (including e2e) remains the pre-PR gate. CI runs the non-e2e
# package target alongside the same uncached e2e command with JSON output for
# safe failure attribution. The exact-cap fleet writer runs after both suites
# so shared Postgres load does not consume its deadline.
test-unit: test-unit-packages
	$(MAKE) test-fleet-cap

test-unit-packages: docker-bridge
	$(TESTENV) go test -race -timeout 25m -skip '$(FLEET_CAP_TEST)' $$(go list ./... | grep -v '^$(E2E_PKG)$$')

# CI runs these two packages in name-based shards; keep every other non-E2E
# package in the shared test: go job.
test-unit-packages-rest: docker-bridge
	$(TESTENV) go test -race -count=1 -timeout 25m -skip '$(FLEET_CAP_TEST)' $$(go list ./... | grep -v -e '^$(E2E_PKG)$$' -e '^$(STORE_TEST_PKG)$$' -e '^$(STORE_SQLITE_TEST_PKG)$$')

test-go-shard: docker-bridge
	$(TESTENV) python3 .github/scripts/run_go_test_shard.py --package "$${GO_TEST_PACKAGE}" --shard-number "$${GO_TEST_SHARD_NUMBER}" --shard-count 5 --skip-pattern '$(FLEET_CAP_TEST)'

# The exactly-cap fleet writer shares pgtest's reusable Postgres across
# packages. Run it after the package pool and CI's E2E suite so unrelated
# database load does not consume its statement timeout.
test-fleet-cap: docker-bridge
	$(TESTENV) go test -race -count=1 -run '$(FLEET_CAP_TEST)' ./internal/store

# The RPC performance harness against already seeded fixtures (see
# test/perf/README.md), judged the way CI judges it, without a base branch.
perf:
	TG_PERF_REPORT="$${TG_PERF_DIR:?}/head-1.json" go test -tags performance -count=1 -timeout 30m -run '^(TestRPCPerformance|TestCallWithGetDialogsProfileRestoresEnvironment|TestGetDialogsProfilingUsesEveryMeasuredSample|TestMeasureLeavesSlowFirstCallsOutOfPercentiles)$$' -v ./test/perf
	go run ./test/perf/cmd/perfreport -head "$$TG_PERF_DIR/head-1.json" -waivers test/perf/known_violations.json -required test/perf/required_scenarios.json

# The store suite alone, for a quick check while working in internal/store.
# Deliberately not ./test/... — e2e wants the whole machine to itself and is
# minutes, not seconds; `make test` and CI cover it.
test-db: docker-bridge
	$(TESTENV) go test -race ./internal/store/...

SQLITE_TEST_PACKAGES := $(shell cat internal/pgtest/sqlite-test-packages.txt)

# Keep this suite aligned with the committed package list; CI's SQLite job calls
# the same target so it never pulls in the Postgres-only package matrix.
# internal/store/sqlite is left out: it ignores TG_DIALECT, CI's five
# `test: go (sqlite shard n/5)` jobs already run all of it, and repeating it in
# one process runs past the 10m per-package test timeout.
# -timeout 20m: a slow runner can push another package past that default too.
test-sqlite:
	packages="$$(go list $(SQLITE_TEST_PACKAGES))" && \
	packages="$$(printf '%s\n' "$$packages" | grep -v '/internal/store/sqlite$$')" && \
	TG_DIALECT=sqlite go test -race -count=1 -timeout 20m $$packages

check-sqlite-opt-outs:
	./tools/check-sqlite-opt-outs.sh $${SQLITE_OPT_OUTS_BASE:-origin/main}
	./tools/test-check-sqlite-opt-outs.sh

# Inside a container the host is shared with other test runs, and tg-test-pg is
# shared with them too — it is keyed only by name. Ryuk, testcontainers' reaper,
# SIGKILLs that container when *its own* session's last binary exits, taking
# every concurrent run down with it ("unexpected EOF", then connection refused
# against the old IP). CI disables it for the same reason. Off only in a
# container, where the sandbox is thrown away anyway; on a laptop it stays on so
# a leaked container does not outlive the run.
TESTENV := $(shell [ -f /.dockerenv ] && echo TESTCONTAINERS_RYUK_DISABLED=true)

# pgtest starts its Postgres on Docker's default bridge network. When the tests
# themselves run inside a container attached to some other user-defined network,
# the two networks are isolated and every DB test dies on a connect timeout to
# 172.17.x.x. Joining the bridge restores the route. Skipped entirely when not
# running in a container.
#
# Joining also hands the bridge's gateway the container's default route, and
# nothing puts the old one back — from the first `make test` onward every
# non-local packet leaves by a gateway the container did not boot with.
# --gw-priority=-100 joins for reachability while losing the gateway election,
# so the user-defined network keeps the default route. It needs Docker 28
# (API 1.48); an older daemon refuses the flag, and setup must not start
# failing where it used to work, so we retry plainly and say what moves.
#
# A daemon reached over a TCP DOCKER_HOST rather than a bind-mounted socket — a
# DinD sidecar — has never heard of this container, so it answers "No such
# container" and no join is possible there. None is needed either: that
# daemon's bridge subnet is not ours to route to, and pgtest already probes the
# bridge address and falls back to the published port, which testcontainers
# resolves against the daemon's host. So that one answer is a skip, and it is
# still an answer: it proves the daemon is up and talking, which is what this
# target checks for. Postgres being unreachable after that stays loud in
# pgtest's own setup, which names the host and port it gave up on.
#
# That skip is gated on the topology, not on the message, because the same
# message means something else on a local socket: /etc/hostname is not the
# container's Docker name under --hostname or pod-style networking, and there
# the join really is needed and really did not happen. So on a local socket
# (DOCKER_HOST unset or unix://) "No such container" stays loud, as does every
# other failure — a silent one here buys back the exact timeout this target
# exists to prevent, minutes later and looking like a broken test.
#
# A container already on the bridge keeps whatever priority it joined with;
# `docker network disconnect bridge <name>` once, then rerun.
docker-bridge:
	@[ -f /.dockerenv ] || exit 0; \
	name=$$(cat /etc/hostname); \
	out=$$(docker network connect --gw-priority=-100 bridge "$$name" 2>&1) && exit 0; \
	case "$$out" in \
	*"already exists in network"*) exit 0;; \
	*"No such container"*) \
	   case "$$DOCKER_HOST" in \
	   ""|unix://*) ;; \
	   *) echo "make: docker daemon at $$DOCKER_HOST does not manage this container, so there is no bridge to join; pgtest will reach Postgres on its published port. See docs/testing.md" >&2; \
	      exit 0;; \
	   esac;; \
	*"unknown flag"*|*"unknown shorthand flag"*|*"requires API version"*) \
	   echo "make: this docker daemon predates --gw-priority (Docker 28+); joining the bridge without it, which moves this container's default route to the bridge gateway. See docs/testing.md" >&2; \
	   out=$$(docker network connect bridge "$$name" 2>&1) && exit 0; \
	   case "$$out" in *"already exists in network"*) exit 0;; esac;; \
	esac; \
	echo "$$out" >&2; \
	echo "make: cannot join the docker bridge network; the Postgres tests will time out. See docs/testing.md" >&2; \
	exit 1

lint:
	golangci-lint run
	$(MAKE) lint-format

lint-format:
	@diff=$$(golangci-lint fmt --config .golangci.yml --diff); \
	  status=$$?; \
	  if [ "$$status" -ne 0 ]; then \
	    printf '%s\n' "$$diff"; \
	    exit "$$status"; \
	  fi; \
	  if [ -n "$$diff" ]; then \
	    printf '%s\n' "$$diff"; \
	    exit 1; \
	  fi

build:
	go build ./...

run:
	go run ./cmd/teagramd
