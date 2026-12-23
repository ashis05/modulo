# Modulo developer commands. Run from the repo root.
#
#   make dev    local Postgres, migrations, then Vite (:3000) + Hono (:3001)
#   make gen    regenerate sqlc, tygo and drizzle output
#   make check  lint, typecheck, gofmt, vet
#   make test   panel unit tests and Go tests
#   make test-int  panel and agent integration tests against throwaway databases

SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c

PANEL := pnpm --dir panel
GO_MODULES := ./agent/... ./contracts/...

# Local dev database (dev/compose.yml). CI overrides DATABASE_URL.
DATABASE_URL ?= postgres://modulo:modulo@127.0.0.1:5432/modulo?sslmode=disable
export DATABASE_URL
# Throwaway database for `make gen`, rebuilt from the migrations every time.
GEN_DATABASE_URL ?= postgres://modulo:modulo@127.0.0.1:5432/modulo_gen?sslmode=disable
# Throwaway database for `make test-int`: same server as DATABASE_URL, with
# the database name swapped for modulo_test (in CI, the service container).
TEST_DATABASE_URL ?= $(shell echo '$(DATABASE_URL)' | sed -E 's#/[^/?]*(\?|$$)#/modulo_test\1#')

# Throwaway database for `make test-e2e` (the real agent binary connects to it).
TEST_E2E_DATABASE_URL ?= $(shell echo '$(DATABASE_URL)' | sed -E 's#/[^/?]*(\?|$$)#/modulo_e2e_test\1#')

# Local S3 (dev/compose.yml) for the backup integration tests. CI starts
# a MinIO container with the same digest and sets these itself.
TEST_S3_ENDPOINT ?= http://127.0.0.1:9000
TEST_S3_ACCESS_KEY ?= modulominio
TEST_S3_SECRET_KEY ?= modulominio-dev-secret
export TEST_S3_ENDPOINT TEST_S3_ACCESS_KEY TEST_S3_SECRET_KEY

# Pinned tools from tools/go.mod, built into bin/ (git-ignored). They're
# built outside the workspace so their dependencies stay out of the agent.
BIN := $(CURDIR)/bin
GOOSE := $(BIN)/goose -dir db/migrations postgres "$(DATABASE_URL)"

$(BIN)/goose $(BIN)/sqlc $(BIN)/tygo: tools/go.mod tools/go.sum
	cd tools && GOWORK=off go build -o $(BIN)/ \
		github.com/pressly/goose/v3/cmd/goose \
		github.com/sqlc-dev/sqlc/cmd/sqlc \
		github.com/gzuidhof/tygo

tools: $(BIN)/goose $(BIN)/sqlc $(BIN)/tygo

.PHONY: probe test-e2e tools dev db-up db-down db-reset migrate migrate-down migrate-status gen check test test-int test-int-go fmt build release ci-local

dev: db-up migrate
	$(PANEL) dev

# Local Postgres and the test S3 and Garage (dev/compose.yml).
db-up:
	docker compose -f dev/compose.yml up -d --wait

db-down:
	docker compose -f dev/compose.yml down

# Wipe the local database and start again (deletes the dev volume).
db-reset:
	docker compose -f dev/compose.yml down -v
	$(MAKE) db-up migrate

# goose migrations.
migrate: $(BIN)/goose
	$(GOOSE) up

migrate-down: $(BIN)/goose
	$(GOOSE) down

migrate-status: $(BIN)/goose
	$(GOOSE) status

# Code generation. Builds a fresh throwaway database from the migrations and
# generates from that, so the output doesn't depend on the dev database's
# history. CI checks the output is committed.
gen: $(BIN)/sqlc $(BIN)/tygo $(BIN)/goose
	$(BIN)/sqlc generate
	cd contracts && GOWORK=off $(BIN)/tygo generate
	$(PANEL) exec tsx scripts/gen-db.ts create "$(GEN_DATABASE_URL)"
	$(BIN)/goose -dir db/migrations postgres "$(GEN_DATABASE_URL)" up >/dev/null
	rm -rf panel/src/server/db/generated
	DATABASE_URL="$(GEN_DATABASE_URL)" $(PANEL) exec drizzle-kit pull
	$(PANEL) exec tsx scripts/gen-db.ts fks "$(GEN_DATABASE_URL)" "$(CURDIR)/bin/gen-fks.json"
	$(PANEL) exec tsx scripts/gen-db.ts drop "$(GEN_DATABASE_URL)"
	@# Keep only the schema. pull also writes a randomly named migration and
	@# snapshot, which we don't use (goose owns migrations).
	cd panel/src/server/db/generated && rm -rf meta *.sql
	@# Fix output that doesn't compile (bytea, the apps/deployments cycle).
	mkdir -p bin
	GEN_FKS="$(CURDIR)/bin/gen-fks.json" panel/scripts/post-gen.sh
	@# Timestamps as Date objects, not strings: Better Auth compares them.
	sed -i -E '/timestamp\(/ s/mode: ["\x27]string["\x27]/mode: "date"/' panel/src/server/db/generated/schema.ts
	cd agent && go mod tidy

check:
	$(PANEL) lint
	$(PANEL) typecheck
	@out="$$(gofmt -l agent contracts)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	go vet $(GO_MODULES)

test:
	$(PANEL) test
	go test $(GO_MODULES)

# Integration tests: the real Hono app against a real Postgres. Builds the
# modulo_test database from the migrations and drops it afterwards, pass or
# fail. Needs Postgres up (make db-up locally, which also starts the test S3; a
# service container in CI).
# Build and push the release images from this machine (docs/RELEASING.md).
release:
	scripts/release-local.sh

# Roughly what ci.yml runs, minus the parts that need services (see docs/RELEASING.md).
ci-local: check test
	@echo "ci-local: ran check and test. Skipped: make test-int (needs make db-up), the gen-current drift check (run make gen and git diff), and the dbq/S3/age fixtures."

test-int: $(BIN)/goose test-int-go test-e2e
	@trap '$(PANEL) exec tsx scripts/test-db.ts drop "$(TEST_DATABASE_URL)"' EXIT; \
	$(PANEL) exec tsx scripts/test-db.ts create "$(TEST_DATABASE_URL)" && \
	$(BIN)/goose -dir db/migrations postgres "$(TEST_DATABASE_URL)" up >/dev/null && \
	TEST_DATABASE_URL="$(TEST_DATABASE_URL)" NODE_ENV=test $(PANEL) test:int

# End to end: the panel's API code and the real agent binary against a throwaway
# database (modulo_e2e_test), with fake Loki and Prometheus servers and real Docker
# containers named modulo-e2e-*. Needs Postgres and Docker.
test-e2e: $(BIN)/goose
	go build -o $(BIN)/modulo-agent ./agent/cmd/modulo-agent
	@trap '$(PANEL) exec tsx scripts/test-db.ts drop "$(TEST_E2E_DATABASE_URL)"' EXIT; \
	$(PANEL) exec tsx scripts/test-db.ts create "$(TEST_E2E_DATABASE_URL)" && \
	$(BIN)/goose -dir db/migrations postgres "$(TEST_E2E_DATABASE_URL)" up >/dev/null && \
	TEST_E2E_DATABASE_URL="$(TEST_E2E_DATABASE_URL)" E2E_AGENT_BIN="$(BIN)/modulo-agent" NODE_ENV=test $(PANEL) test:e2e

# Isolation probe: runs scripts/isolation-probe/probe.sh inside a
# container built by the agent's own option builder, on throwaway project networks.
# Needs Docker. Extra targets go in PROBE_* variables, see the script's header.
probe:
	go test -tags probe -count=1 -v -timeout 10m -run TestIsolationProbe ./agent/internal/dockerx

# Agent integration tests (build tag "integration"): each test creates and
# drops its own modulo_agent_test_<random> database on the server in
# DATABASE_URL, so it never touches the dev database. Needs Postgres up.
#
# The dockerx package runs on its own, after everything else: its disk-usage
# test calls `docker system df`, which times out while other packages build
# images in parallel. Every package still runs exactly once. Both parts always
# run, and a failure in either one fails the target.
test-int-go:
	pkgs="$$(go list -tags integration ./agent/... | grep -vx 'github.com/ashis05/modulo/agent/internal/dockerx')"; \
	test -n "$$pkgs"; \
	rc=0; \
	go test -tags integration -race -count=1 -timeout 30m $$pkgs || rc=1; \
	go test -tags integration -race -count=1 -timeout 30m ./agent/internal/dockerx || rc=1; \
	exit $$rc

fmt:
	$(PANEL) format
	gofmt -w agent contracts

build:
	$(PANEL) build
	go build -o bin/modulo-agent ./agent/cmd/modulo-agent
