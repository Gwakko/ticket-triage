# Targets run Go tooling inside the go-tools container (see compose.yaml).
COMPOSE  ?= docker compose
GO_TOOLS  = $(COMPOSE) run --rm go-tools

.DEFAULT_GOAL := help
.PHONY: help up down logs env migrate migrate-roundtrip gen gen-check lint test-unit test-int test-api \
        eval eval-live eval-compare ec-check eval-guard ci

help:
	@echo "targets: up down logs migrate migrate-roundtrip gen gen-check lint test-unit test-int test-api"
	@echo "         eval eval-live eval-compare ec-check eval-guard ci"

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

# Not implemented yet.
migrate migrate-roundtrip gen gen-check lint test-int test-api eval-compare ci:
	@echo "not implemented yet: $@"; exit 1

# Stages that arrive later: succeed with a message until then.
eval eval-live ec-check eval-guard:
	@echo "$@: not available until its milestone, skipping"
