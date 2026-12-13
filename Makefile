# Sellerok — базовые команды разработки.
# Полный список: make help
.DEFAULT_GOAL := help

# Переменные можно переопределить: make up POSTGRES_HOST_PORT=5440
POSTGRES_USER     ?= sellerok
POSTGRES_PASSWORD ?= secret
POSTGRES_DB       ?= sellerok
POSTGRES_HOST_PORT ?= 5433
APP_HOST_PORT     ?= 8080

COMPOSE ?= docker compose
APP_SERVICE ?= app
MIGRATIONS_DIR := migrations/core

.PHONY: help
help: ## Показать список доступных команд
	@grep -hE '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) \
		| awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

.PHONY: up
up: ## Поднять инфраструктуру и приложение (сборка + миграции)
	$(COMPOSE) up -d --build
	@echo "API:      http://localhost:$(APP_HOST_PORT)/healthz"
	@echo "Postgres: localhost:$(POSTGRES_HOST_PORT)"

.PHONY: down
down: ## Остановить и удалить контейнеры (данные в volume сохраняются)
	$(COMPOSE) down

.PHONY: down-volumes
down-volumes: ## Остановить контейнеры И удалить volume с данными БД
	$(COMPOSE) down -v

.PHONY: build
build: ## Пересобрать образы без запуска
	$(COMPOSE) build

.PHONY: migrate-up
migrate-up: ## Применить все неприменённые миграции
	$(COMPOSE) run --rm migrate up

.PHONY: migrate-down
migrate-down: ## Откатить последнюю применённую миграцию
	$(COMPOSE) run --rm migrate down

.PHONY: migrate-status
migrate-status: ## Показать статус миграций
	$(COMPOSE) run --rm migrate status

.PHONY: migrate-create
migrate-create: ## Создать новую миграцию: make migrate-create NAME=add_table
	@test -n "$(NAME)" || { echo "ERROR: укажите NAME, например: make migrate-create NAME=add_table"; exit 1; }
	@# create пишет файл в каталог миграций образа, поэтому монтируем его на хост.
	$(COMPOSE) run --rm --no-deps \
		-v $(PWD)/$(MIGRATIONS_DIR):/migrations/core \
		migrate create $(NAME) sql

.PHONY: logs
logs: ## Показать логи всех сервисов (слежение)
	$(COMPOSE) logs -f --tail=100

.PHONY: logs-app
logs-app: ## Показать логи только приложения
	$(COMPOSE) logs -f --tail=100 $(APP_SERVICE)

.PHONY: ps
ps: ## Показать статус контейнеров
	$(COMPOSE) ps

.PHONY: psql
psql: ## Открыть psql в контейнере с базой
	$(COMPOSE) exec postgres psql -U $(POSTGRES_USER) -d $(POSTGRES_DB)

.PHONY: health
health: ## Проверить эндпоинт /healthz
	@curl -fsS http://localhost:$(APP_HOST_PORT)/healthz && echo

.PHONY: tidy
tidy: ## Привести go.mod/go.sum в порядок
	go mod tidy

.PHONY: build-go
build-go: ## Собрать Go-бинарник локально
	go build -o bin/api ./cmd/api

.PHONY: vet
vet: ## Запустить go vet и проверку форматирования
	go vet ./...
	@test -z "$$(gofmt -l cmd internal)" || { echo "ERROR: код не отформатирован:"; gofmt -l cmd internal; exit 1; }
