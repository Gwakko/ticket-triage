# Targets run Go tooling inside the go-tools container (see compose.yaml).
COMPOSE  ?= docker compose
GO_TOOLS  = $(COMPOSE) run --rm go-tools

.DEFAULT_GOAL := help
.PHONY: help up down logs env migrate migrate-roundtrip gen gen-check lint test-unit test-int test-api \
        eval eval-live eval-compare ec-check ec-report eval-guard ci

help:
	@echo "targets: up down logs migrate migrate-roundtrip gen gen-check lint test-unit test-int test-api"
	@echo "         eval eval-live eval-compare ec-check ec-report eval-guard ci"

env:
	@test -f .env || { cp .env.example .env; echo "created .env from .env.example"; }

up: env
	$(COMPOSE) up -d --build --wait

down:
	$(COMPOSE) down

logs:
	$(COMPOSE) logs -f --tail=100

test-unit: env
	$(GO_TOOLS) go test -race -short ./...

migrate: env
	$(COMPOSE) run --rm --build migrate up

migrate-roundtrip: env
	$(COMPOSE) run --rm --build migrate roundtrip

test-int: env
	$(GO_TOOLS) go test -race -tags=integration ./...

GEN_OUT = internal/adapter/httpapi/gen/api.gen.go

SQLC_DIR = internal/adapter/postgres

gen: env
	$(GO_TOOLS) go tool oapi-codegen -config api/oapi-codegen.yaml -o $(GEN_OUT) api/openapi.yaml
	$(GO_TOOLS) go tool sqlc generate -f $(SQLC_DIR)/sqlc.yaml

# Fails when the generated code differs from what api/openapi.yaml and the sqlc queries produce.
gen-check: env
	$(GO_TOOLS) sh -ec 'go tool oapi-codegen -config api/oapi-codegen.yaml -o /tmp/api.gen.go api/openapi.yaml; \
		diff -u $(GEN_OUT) /tmp/api.gen.go || { echo "generated code is stale: run make gen"; exit 1; }; \
		d=$$(mktemp -d); mkdir -p $$d/$(SQLC_DIR); cp -r migrations $$d/; \
		cp -r $(SQLC_DIR)/queries $(SQLC_DIR)/sqlc.yaml $$d/$(SQLC_DIR)/; \
		go tool sqlc generate -f $$d/$(SQLC_DIR)/sqlc.yaml; \
		diff -ru $(SQLC_DIR)/sqlcgen $$d/$(SQLC_DIR)/sqlcgen || { echo "sqlc code is stale: run make gen"; exit 1; }'

lint: env
	$(GO_TOOLS) golangci-lint run ./...

# Fails when any EC of docs/spec/05_edge_cases.md lacks a test marker on one of its levels, or a marker names an unknown EC.
ec-check: env
	$(GO_TOOLS) go run ./tools/eccheck

# Writes the EC status table into the generated block of docs/reports/M8.3.md; never fails on coverage.
ec-report: env
	$(GO_TOOLS) go run ./tools/eccheck -soft -into docs/reports/M8.3.md

# The eval set is delivered by stage E0. Without eval/ there is nothing to guard yet.
eval-guard: env
	@if [ -d eval ]; then $(GO_TOOLS) go run ./tools/evalguard; \
	else echo "eval-guard: eval/ does not exist yet, skipping"; fi

# T-A tests: HTTP through httptest against a real PostgreSQL (build tag integration, package httpapi).
test-api: env
	$(GO_TOOLS) go test -race -tags=integration ./internal/adapter/httpapi/...

# The eval harness (06 section 6). Two fake runs: the baseline and the fallback run (check G8).
eval: env
	$(GO_TOOLS) go run ./cmd/eval -set all -routing config/routing.fake.json,config/routing.fake-fallback.json

# Live run: spends real money and needs the API key from the environment (never run by CI).
eval-live: env
	$(GO_TOOLS) go run ./cmd/eval -set all -routing config/routing.json -confirm-spend

# Several routing configurations on one set: make eval-compare ROUTINGS=a.json,b.json SET=dev
ROUTINGS ?= config/routing.fake.json,config/routing.fake-fallback.json
SET ?= dev
eval-compare: env
	$(GO_TOOLS) go run ./cmd/eval -set $(SET) -routing $(ROUTINGS)

# The same checks as .github/workflows/ci.yml: static checks, tests, eval, EC coverage.
ci: lint gen-check test-unit test-int eval-guard eval ec-check
