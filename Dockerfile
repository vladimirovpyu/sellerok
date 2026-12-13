# syntax=docker/dockerfile:1

# =====================================================================
# 1. builder — компиляция Go-бинарников (api и migrate)
# =====================================================================
FROM golang:1.24-alpine AS builder

WORKDIR /src

# git нужен для go mod download при работе с VCS-зависимостями.
RUN apk add --no-cache ca-certificates git

# Слои с зависимостями кэшируются отдельно от исходного кода:
# изменение кода не требует повторной загрузки модулей.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
# CGO_ENABLED=0 даёт статические бинарники, пригодные для минимального образа.
# Собираются оба бинарника сразу: migrate использует goose как библиотеку,
# поэтому не требует отдельного образа с CLI и его драйверами.
RUN CGO_ENABLED=0 GOOS=linux go build \
        -trimpath \
        -ldflags="-s -w -X main.version=${VERSION}" \
        -o /out/api ./cmd/api \
    && CGO_ENABLED=0 GOOS=linux go build \
        -trimpath \
        -ldflags="-s -w" \
        -o /out/migrate ./cmd/migrate

# =====================================================================
# 2. migrate — образ-мигратор: бинарник migrate + SQL-миграции.
#    Запускается как init-задача и завершается после применения миграций.
# =====================================================================
FROM alpine:3.20 AS migrate

RUN apk add --no-cache ca-certificates tzdata

COPY --from=builder /out/migrate /usr/local/bin/migrate
COPY migrations /migrations

# MIGRATIONS_DIR указывает на каталог миграций ядра внутри образа.
ENV MIGRATIONS_DIR=/migrations/core

# Команда по умолчанию — применить все миграции; "down" откатывает последнюю.
ENTRYPOINT ["/usr/local/bin/migrate"]
CMD ["up"]

# =====================================================================
# 3. app — итоговый лёгкий образ с Go-бэкендом
# =====================================================================
FROM alpine:3.20 AS app

# ca-certificates нужны для исходящих HTTPS-запросов к API маркетплейсов.
RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -H -u 10001 -s /sbin/nologin appuser

COPY --from=builder /out/api /usr/local/bin/api

# Процесс не должен работать от root.
USER appuser

EXPOSE 8080

ENTRYPOINT ["/usr/local/bin/api"]
