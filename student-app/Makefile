# student-app 本地开发与验证入口（无秘密即可一键闭环）。
#
#	 make dev-up    # 生成本地占位秘密 -> 构建镜像 -> PG16 + migrate + serve 全链路启动
#	 make smoke     # HTTP 契约 + 业务读写 + /internal/smoke + SIGTERM 优雅退出
#	 make dev-down  # 销毁容器与数据卷
#
# 对外契约参考 AGENTS.md；树哈希与目标版本由 scripts/migrations-meta.sh 规范化导出。
SHELL := /bin/bash
.SHELLFLAGS := -euo pipefail -c

COMPOSE := docker compose -f compose.dev.yaml
APP_PORT ?= 18080
SMOKE_BASE_URL ?= http://127.0.0.1:$(APP_PORT)

META := $(shell ./scripts/migrations-meta.sh migrations 2>/dev/null)
MIGRATIONS_SHA256 := $(word 1,$(META))
MIGRATION_TARGET_VERSION := $(word 2,$(META))
export MIGRATIONS_SHA256
export MIGRATION_TARGET_VERSION

.DEFAULT_GOAL := help
.PHONY: help dev-up dev-down smoke test lint tree-hash image clean

help:
	@echo "student-app targets:"
	@echo "  make dev-up     本地栈一键启动（secrets 占位 + 镜像 + migrate + serve）"
	@echo "  make smoke      黑盒契约测试 + SIGTERM 优雅退出验收"
	@echo "  make dev-down   停止并销毁本地栈与数据卷"
	@echo "  make test       Go 单元测试"
	@echo "  make lint       gofmt/go vet/脚本语法/py 静态门禁"
	@echo "  make tree-hash  打印迁移树哈希与最高版本"
	@echo "Variables: APP_PORT=$(APP_PORT) MIGRATION_TARGET_VERSION=$(MIGRATION_TARGET_VERSION)"

# —— 本地栈 ——

dev-up: | check-meta
	./scripts/dev-secrets-init.sh
	$(COMPOSE) up -d --build
	@echo "waiting for /readyz on $(SMOKE_BASE_URL) ..."
	@i=0; \
	while :; do \
		if curl -fsS --max-time 2 "$(SMOKE_BASE_URL)/readyz" >/dev/null 2>&1; then \
			echo "stack ready: $(SMOKE_BASE_URL)"; \
			curl -fsS --max-time 3 "$(SMOKE_BASE_URL)/version"; \
			break; \
		fi; \
		i=$$((i+1)); \
		if [ $$i -ge 60 ]; then \
			echo "FATAL: stack not ready in 120s; last logs:" >&2; \
			$(COMPOSE) logs --tail=80 app migrate >&2 || true; \
			docker compose -f compose.dev.yaml ps >&2 || true; \
			exit 1; \
		fi; \
		sleep 2; \
	done

dev-down:
	$(COMPOSE) down -v

check-meta:
	@test -n "$(MIGRATIONS_SHA256)" && test -n "$(MIGRATION_TARGET_VERSION)" \
		|| { echo "FATAL: migrations meta unresolved"; exit 1; }

# —— 验证 ——

smoke:
	SMOKE_REQUIRED=1 \
	SMOKE_BASE_URL="$(SMOKE_BASE_URL)" \
	SMOKE_PRIORITY_MODE=present \
	go test -count=1 -timeout 300s ./tests/smoke
	./tests/smoke/graceful_shutdown.sh "$(APP_PORT)"
	@echo "restart app container for ongoing development ..."
	$(COMPOSE) up -d app

test:
	go test -count=1 ./...

lint:
	@out=$$(gofmt -l cmd internal tests 2>/dev/null); \
	if [ -n "$$out" ]; then echo "gofmt needed on:$$out" | sed 's/ /\n  /'; exit 1; fi
	go vet ./...
	@bash -n scripts/dev-secrets-init.sh scripts/migrations-meta.sh tests/smoke/graceful_shutdown.sh
	python3 -m py_compile scripts/migration-lint.py
	@python3 scripts/migration-lint.py --baseline migrations --candidate migrations | tail -1
	@hadolint Dockerfile 2>/dev/null || echo "SKIP: hadolint 未安装（CI 中强制执行）"

tree-hash:
	@echo "migrations_sha256        = $(MIGRATIONS_SHA256)"
	@echo "migration_target_version = $(MIGRATION_TARGET_VERSION)"

image: | check-meta
	docker buildx build \
		--build-arg APP_ID=student-app \
		--build-arg SOURCE_SHA=dev-local \
		--build-arg BUILD_ID=make-image \
		-t student-app:dev .

clean: dev-down
	docker image rm student-app:dev 2>/dev/null || true
