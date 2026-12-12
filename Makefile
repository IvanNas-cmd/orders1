SHELL := /usr/bin/env bash
.DEFAULT_GOAL := help

BINARY      := orders
BIN_DIR     := bin
PKG         := ./...
COVER_FILE  := coverage.out

GO             ?= go
GOLANGCI_LINT  ?= golangci-lint
GOLANGCI_VER   := v2.12.2
BUF            ?= buf
VACUUM         ?= vacuum
GITLEAKS       ?= gitleaks
BUF_BASE_REF   ?= main

.PHONY: help
help: ## Показать все команды
	@grep -hE '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) \
		| awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

.PHONY: check
check: tidy-check fmt-check lint lint-api lint-secrets test ## Главная команда: ровно то же, что гоняет CI

.PHONY: test
test: ## Тесты под -race с покрытием
	$(GO) test -race -covermode=atomic -coverprofile=$(COVER_FILE) $(PKG)

.PHONY: race
race: ## Пять прогонов тестов под -race: гонки любят прятаться
	$(GO) test -race -count=5 $(PKG)

.PHONY: run
run: ## Запустить сервис локально (подхватит .env, если он есть)
	@set -a; [ -f .env ] && . ./.env || true; set +a; $(GO) run ./cmd/$(BINARY)

.PHONY: up
up: ## Поднять окружение в docker compose и дождаться healthy всех сервисов
	docker compose up --build --wait

.PHONY: down
down: ## Остановить окружение в docker compose (данные Postgres сохраняются)
	docker compose down

.PHONY: down-v
down-v: ## Остановить окружение и удалить тома с данными Postgres
	docker compose down -v

.PHONY: build
build: ## Собрать бинарник в bin/
	$(GO) build -o $(BIN_DIR)/$(BINARY) ./cmd/$(BINARY)

.PHONY: proto
proto: ## Сгенерировать Go-код из protobuf файлов
	protoc -I api \
		--go_out=. --go_opt=module=github.com/gulmix/orders \
		--go-grpc_out=. --go-grpc_opt=module=github.com/gulmix/orders \
		api/orders/v1/orders.proto

.PHONY: fmt
fmt: ## Отформатировать код
	$(GO) fmt $(PKG)

.PHONY: fmt-check
fmt-check: ## Проверить форматирование, ничего не меняя
	@files=$$(gofmt -l .); \
	if [ -n "$$files" ]; then \
		echo "Не отформатировано (запустите make fmt):"; echo "$$files"; exit 1; \
	fi

.PHONY: lint
lint: ## Линтер (go vet входит в него, отдельно запускать не нужно)
	@command -v $(GOLANGCI_LINT) >/dev/null || { \
		echo "golangci-lint не найден. Установите: make tools"; exit 1; }
	@have=$$($(GOLANGCI_LINT) version --short 2>/dev/null); want=$$(echo $(GOLANGCI_VER) | tr -d 'v'); \
	if [ "$$have" != "$$want" ]; then \
		echo "Внимание: локально golangci-lint $$have, в CI $$want — результаты могут разойтись."; \
		echo "Поставить версию курса: make tools"; \
	fi
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: ## Линтер с автоисправлением
	$(GOLANGCI_LINT) run --fix

.PHONY: lint-api
lint-api: ## Проверка контрактов: buf lint, buf breaking и линтер OpenAPI (vacuum)
	@command -v $(BUF) >/dev/null || { \
		echo "buf не найден. Установите: make tools"; exit 1; }
	@command -v $(VACUUM) >/dev/null || { \
		echo "vacuum не найден. Установите: make tools"; exit 1; }
	$(BUF) lint api
	@if git cat-file -e $(BUF_BASE_REF):api/orders/v1/orders.proto 2>/dev/null; then \
		$(BUF) breaking api --against ".git#branch=$(BUF_BASE_REF),subdir=api"; \
	elif git cat-file -e origin/$(BUF_BASE_REF):api/orders/v1/orders.proto 2>/dev/null; then \
		$(BUF) breaking api --against ".git#ref=refs/remotes/origin/$(BUF_BASE_REF),subdir=api"; \
	else \
		echo "В $(BUF_BASE_REF) ещё нет api/orders/v1/orders.proto — пропуск buf breaking до первого мерджа proto в $(BUF_BASE_REF)"; \
	fi
	$(VACUUM) lint --fail-severity error api/openapi.yaml

.PHONY: lint-secrets
lint-secrets: ## Проверка репозитория и истории на утечку секретов (gitleaks)
	@command -v $(GITLEAKS) >/dev/null || { \
		echo "gitleaks не найден. Установите: make tools"; exit 1; }
	$(GITLEAKS) detect --source . --no-banner

.PHONY: tidy
tidy: ## Привести go.mod/go.sum в порядок
	$(GO) mod tidy

.PHONY: tidy-check
tidy-check: ## Проверить, что go.mod/go.sum актуальны
	@$(GO) mod tidy -diff >/dev/null || { \
		echo "go.mod/go.sum устарели — запустите make tidy"; exit 1; }

.PHONY: cover
cover: test ## Открыть отчёт о покрытии в браузере
	$(GO) tool cover -html=$(COVER_FILE)

.PHONY: tools
tools: ## Поставить golangci-lint, buf, vacuum и gitleaks
	$(GO) install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VER)
	$(GO) install github.com/bufbuild/buf/cmd/buf@v1.50.0
	$(GO) install github.com/daveshanley/vacuum@v0.16.10
	$(GO) install github.com/zricethezav/gitleaks/v8@v8.24.2

.PHONY: clean
clean: ## Удалить сборку и отчёты
	rm -rf $(BIN_DIR) $(COVER_FILE) coverage.html
