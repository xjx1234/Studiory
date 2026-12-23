BACKEND_DIR := backend
DATABASE_URL ?= postgres://postgres:password@localhost:5432/app?sslmode=disable
DB_DRIVER ?= postgres
MIGRATIONS_DIR ?= $(BACKEND_DIR)/migrations
MIGRATE_DATABASE_URL ?= $(DATABASE_URL)
ifeq ($(DB_DRIVER),mysql)
MIGRATIONS_DIR := $(BACKEND_DIR)/migrations/mysql
MIGRATE_DATABASE_URL := mysql://root:password@tcp(localhost:3306)/app?multiStatements=true
endif
VERSION ?= dev
API_OUT ?= /tmp/app-api
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X backend/internal/buildinfo.Version=$(VERSION) -X backend/internal/buildinfo.Commit=$(COMMIT) -X backend/internal/buildinfo.BuildTime=$(BUILD_TIME)

.PHONY: help init-env setup up down logs run build test cover coverage-check test-integration test-e2e scaffold-smoke kind-smoke perf-baseline lint vuln docs-check openapi-check migrate-up migrate-down schema-drift schema-gen compose-up compose-down fmt tidy seed rename new-module

help:
	@echo "Available targets:"
	@echo "  make init-env      Create backend/.env if missing (no Docker required)"
	@echo "  make setup         一键初始化本地开发环境（复制 .env + 起依赖 + 迁移）"
	@echo "  make up            Start full stack (API + PostgreSQL + Redis + auto migrate)"
	@echo "  make down          Stop full stack"
	@echo "  make logs          Tail API container logs"
	@echo "  make compose-up    Start only PostgreSQL and Redis (for local 'make run')"
	@echo "  make compose-down  Stop local services"
	@echo "  make migrate-up    Run database migrations"
	@echo "  make migrate-down  Roll back one migration"
	@echo "  make schema-drift  Check migrations vs declarative schema (needs atlas)"
	@echo "  make schema-gen NAME=<slug>  Generate next migration from declarative schema"
	@echo "  make openapi-check Verify OpenAPI spec and router contract"
	@echo "  make docs-check    Check Markdown links, anchors and local paths (Python 3.9+)"
	@echo "  make seed          Init admin user (set SEED_ADMIN_* env vars)"
	@echo "  make run           Run backend"
	@echo "  make build         Build backend"
	@echo "  make test          Run Go tests"
	@echo "  make cover         Run race tests and enforce coverage thresholds"
	@echo "  make coverage-check    Check existing backend/coverage.out (Python 3.9+)"
	@echo "  make test-integration  Run repo/app integration tests (needs Docker)"
	@echo "  make test-e2e          Run HTTP E2E tests (needs Docker)"
	@echo "  make scaffold-smoke    Verify new project onboarding with isolated PostgreSQL and Redis"
	@echo "  make kind-smoke        Verify two releases and failure handling in a disposable kind cluster"
	@echo "  make perf-baseline     Run k6 against isolated local PostgreSQL and Redis (docs/performance.md)"
	@echo "  make lint          Run golangci-lint (install: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest)"
	@echo "  make vuln          Run govulncheck (install: go install golang.org/x/vuln/cmd/govulncheck@latest)"
	@echo "  make fmt           Format Go code"
	@echo "  make tidy          Tidy Go modules"
	@echo "  make rename MODULE=<path>  Rename Go module from 'backend' to <path> (new project bootstrap)"
	@echo "  make new-module NAME=order  Generate a new vertical module (migration/schema/repo/service/http/OpenAPI/tests)"

init-env:
	@if [ ! -f $(BACKEND_DIR)/.env ]; then \
		cp $(BACKEND_DIR)/.env.example $(BACKEND_DIR)/.env || exit 1; \
		echo "✅ 已创建 $(BACKEND_DIR)/.env，请按需修改 DATABASE_URL / REDIS_URL / JWT_SECRET"; \
	else \
		echo "ℹ️  $(BACKEND_DIR)/.env 已存在，跳过复制"; \
	fi

# 顺序执行，依赖健康检查通过后再迁移。
setup: init-env
	$(MAKE) compose-up
	$(MAKE) migrate-up
	@echo "✅ 初始化完成，运行 'make run' 启动后端"

# 全栈一键启动：构建 API 镜像、自动跑迁移、启动 API+PG+Redis
up:
	docker compose --profile full up -d --build

down:
	docker compose --profile full down

logs:
	docker compose logs -f api

compose-up:
	docker compose up -d --wait postgres redis

compose-down:
	docker compose down

migrate-up:
	@echo "存量库升级前先跑 docs/deploy.md「阻塞性迁移的前置检查」：scripts/check_phone_collisions.sql、scripts/check_email_collisions.sql"
	migrate -path $(MIGRATIONS_DIR) -database "$(MIGRATE_DATABASE_URL)" up

migrate-down:
	migrate -path $(MIGRATIONS_DIR) -database "$(MIGRATE_DATABASE_URL)" down 1

# 声明式 schema 漂移检查与迁移生成：口径见 backend/schema/README.md。
# 前置：目标库已迁到 HEAD（make migrate-up [DB_DRIVER=mysql]）；atlas 版本以 CI 为准。
schema-drift:
	bash scripts/atlas-drift.sh

schema-gen:
	DB_DRIVER=$(DB_DRIVER) NAME=$(NAME) bash scripts/atlas-gen.sh

docs-check:
	python3 -B -m unittest discover -s scripts -p 'test_check_docs.py'
	python3 -B scripts/check_docs.py

openapi-check:
	cd $(BACKEND_DIR) && go test -run 'Test(OpenAPI|LoadDocument)' ./internal/openapi/... ./internal/http/...

run:
	cd $(BACKEND_DIR) && go run .

build:
	cd $(BACKEND_DIR) && go build -trimpath -ldflags "$(LDFLAGS)" -o "$(API_OUT)" .

test:
	cd $(BACKEND_DIR) && go test ./...

cover:
	cd $(BACKEND_DIR) && go test -race -covermode=atomic -coverprofile=coverage.out ./...
	$(MAKE) coverage-check

coverage-check:
	python3 -B -m unittest discover -s scripts -p 'test_check_coverage.py'
	python3 -B scripts/check_coverage.py

test-integration:
	cd $(BACKEND_DIR) && go test -tags=integration -count=1 ./internal/repo/conformance/pgharness/... ./internal/repo/conformance/mysqlharness/... ./internal/repo/factory/... ./internal/app/... ./internal/dbparity/...

test-e2e:
	cd $(BACKEND_DIR) && go test -tags=integration -count=1 ./e2e/...

scaffold-smoke:
	bash scripts/scaffold-smoke.sh

kind-smoke:
	bash scripts/kind-smoke.sh

perf-baseline:
	bash scripts/perf-baseline.sh

# integration tag 下的文件对常规 golangci-lint 不可见，必须带标签再扫一遍；
# 未打标签的文件在两次运行里都会覆盖到。
lint:
	cd $(BACKEND_DIR) && golangci-lint run ./...
	cd $(BACKEND_DIR) && golangci-lint run --build-tags=integration ./...

vuln:
	cd $(BACKEND_DIR) && govulncheck ./...

fmt:
	cd $(BACKEND_DIR) && gofmt -w .

tidy:
	cd $(BACKEND_DIR) && go mod tidy

seed:
	cd $(BACKEND_DIR) && go run ./cmd/seed

# 新项目开箱第一步：把 module 名从 backend 改成你自己的项目名，
# 并同步替换所有 import 路径 / -ldflags 包路径。
# 用法：make rename MODULE=github.com/acme/myapp
rename:
	@if [ -z "$(MODULE)" ]; then \
		echo "用法: make rename MODULE=github.com/acme/myapp"; \
		exit 1; \
	fi
	@bash scripts/rename-module.sh "$(MODULE)"

# 新业务模块脚手架：生成 migration/声明式 schema/repo/bunstore/service/http/OpenAPI
# 契约与单测/集成/E2E 测试，并自动接线到 app、测试装配与 conformance 套件。
# 用法：make new-module NAME=order
new-module:
	@if [ -z "$(NAME)" ]; then \
		echo "用法: make new-module NAME=order"; \
		exit 1; \
	fi
	@bash scripts/new-module.sh "$(NAME)"
