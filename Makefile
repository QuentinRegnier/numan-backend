# ==============================================================================
# MAKEFILE NUMAN BACKEND — MULTI-MODULE (server/ + serverless/watermark/ + serverless/payment/)
# ==============================================================================

ENV_ARGS = --env-file k8s/infrastructure.env --env-file k8s/01-config/secrets.env
COMPOSE  = docker compose $(ENV_ARGS) -f docker-compose.dev.yml
BENCH_COMPOSE = docker compose -f docker-compose.bench.yml

.PHONY: help docs dev down logs test test-server test-watermark test-payment lint check-sql check-json check build-server build-watermark build-payment build-images clean bench-up bench-down bench-real

default: help

help: ## Display available commands
	@echo "=================================================="
	@echo "🛠️  NUMAN BACKEND - LOCAL DEV & VERIFICATION"
	@echo "=================================================="
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-18s\033[0m %s\n", $$1, $$2}'

docs: ## Regenerate Swagger documentation inside server/docs/
	@echo "📚 Generating Swagger documentation in server/docs/..."
	cd server && go run github.com/swaggo/swag/cmd/swag@latest init -g cmd/api/main.go -d . --parseDependency --parseInternal
	@echo "✅ Swagger documentation updated."

dev: docs ## Start local dev stack (API + standalone watermark + datastores)
	@echo "🚀 Starting local development infrastructure..."
	$(COMPOSE) up -d --build --remove-orphans
	@echo "✅ Numan dev stack is online."

down: ## Stop local dev containers (preserves database volumes)
	@echo "🛑 Stopping containers..."
	$(COMPOSE) down

logs: ## Follow container logs
	$(COMPOSE) logs -f

# ------------------------------------------------------------------------------
# TESTING & STATIC ANALYSIS (INDEPENDENT MODULE VERIFICATION)
# ------------------------------------------------------------------------------

test-server: ## Run unit tests inside server/ module
	@echo "🧪 Running server/ unit tests..."
	cd server && GOWORK=off go test -v ./...

test-watermark: ## Run unit tests inside standalone serverless/watermark/ module (GOWORK=off)
	@echo "🧪 Running serverless/watermark/ standalone unit tests..."
	cd serverless/watermark && GOWORK=off go test -v ./...

test-payment: ## Run unit tests inside standalone serverless/payment/ module (GOWORK=off)
	@echo "🧪 Running serverless/payment/ standalone unit tests..."
	cd serverless/payment && GOWORK=off go test -race -v ./...

test: test-server test-watermark test-payment ## Run unit tests for server/, serverless/watermark/, and serverless/payment/

lint: ## Run go vet (and staticcheck when built for Go 1.25+) on all modules
	@echo "🔍 Running go vet on server/, serverless/watermark/, and serverless/payment/..."
	cd server && GOWORK=off go vet ./...
	cd serverless/watermark && GOWORK=off go vet ./...
	cd serverless/payment && GOWORK=off go vet ./...
	@SC_BIN="$$(command -v staticcheck || echo "$$(go env GOPATH)/bin/staticcheck")"; \
	if [ -x "$$SC_BIN" ]; then \
		SC_GO=$$(go version -m "$$SC_BIN" 2>/dev/null | awk 'NR==1{print $$2}'); \
		if echo "$$SC_GO" | grep -qE '^go1\.(2[5-9]|[3-9][0-9])'; then \
			echo "🔍 Running staticcheck ($$SC_GO)..."; \
			(cd server && GOWORK=off "$$SC_BIN" ./...) && (cd serverless/watermark && GOWORK=off "$$SC_BIN" ./...) && (cd serverless/payment && GOWORK=off "$$SC_BIN" ./...); \
		else \
			echo "⚠️ staticcheck ($$SC_GO) is older than go1.25.0; reinstall to enable."; \
		fi; \
	else \
		echo "⚠️ staticcheck not found in PATH or GOPATH/bin, skipping."; \
	fi

check-sql: ## Verify alignment between server/schema.sql and Go rows.Scan()
	@python3 skills/schema-contract-validator/scripts/check_sql_scans.py

check-json: ## Ban direct "encoding/json" imports in production Go code (server/internal, server/cmd)
	@echo "🔍 Checking for banned \"encoding/json\" imports in production code..."
	@FOUND=$$(grep -rn --include='*.go' --exclude='*_test.go' '"encoding/json"' server/internal server/cmd || true); \
	if [ -n "$$FOUND" ]; then \
		echo "❌ Direct \"encoding/json\" import(s) found in production code:"; \
		echo "$$FOUND"; \
		exit 1; \
	fi
	@echo "✅ Zero \"encoding/json\" imports in production code."

check: lint check-sql check-json test ## Run static analysis, SQL/JSON contract checks, and all module tests

# ------------------------------------------------------------------------------
# INDEPENDENT IMAGE BUILDS
# ------------------------------------------------------------------------------

build-server: ## Build the main backend server Docker image (numan-api)
	docker build --target prod -t numan-api:local .

build-watermark: ## Build the standalone watermark serverless Docker image (context: serverless/watermark ONLY)
	docker build -t numan-watermark:test serverless/watermark

build-payment: ## Build the standalone payment serverless Docker image (context: serverless/payment ONLY)
	docker build -t numan-payment:test serverless/payment

build-images: build-server build-watermark build-payment ## Build server, watermark, and payment images independently

clean: down ## Stop and destroy local dev volumes (Hard Reset)
	$(COMPOSE) down -v --remove-orphans
	@echo "✅ Local dev environment reset."

# ------------------------------------------------------------------------------
# REAL DOCKER BENCHMARKS (Redis 7 + MongoDB 7 + PostgreSQL 16 with schema.sql)
# ------------------------------------------------------------------------------

bench-up: ## Start ephemeral Redis 7, MongoDB 7, and PostgreSQL 16 (with schema.sql) for real benchmarks
	@echo "🚀 Starting ephemeral benchmark datastores (Redis 7 :6389, Mongo 7 :27018, Postgres 16 :5433)..."
	$(BENCH_COMPOSE) up -d --wait
	@echo "✅ Benchmark datastores are healthy and ready."

bench-down: ## Stop and remove ephemeral benchmark containers
	@echo "🛑 Stopping ephemeral benchmark datastores..."
	$(BENCH_COMPOSE) down -v --remove-orphans
	@echo "✅ Benchmark datastores removed."

bench-real: ## Run real Docker-backed benchmarks (override PKG=... BENCH=... BENCHTIME=...)
	@echo "⚡ Running real Docker benchmarks (NUMAN_REAL_BENCH=1)..."
	cd server && NUMAN_REAL_BENCH=1 GOWORK=off go test -v -run=TestRealBenchEnv -bench=$${BENCH:-BenchmarkRealBenchEnv} -benchmem -benchtime=$${BENCHTIME:-1s} $${PKG:-./internal/infrastructure/test}
