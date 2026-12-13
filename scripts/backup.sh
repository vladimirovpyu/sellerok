#!/usr/bin/env bash
#
# backup.sh — резервное копирование базы PostgreSQL Sellerok.
#
# Снимает дамп через docker exec (без публикации порта БД наружу),
# сжимает его и удаляет копии старше RETENTION_DAYS дней.
#
# Использование:
#   ./scripts/backup.sh
#   ./scripts/backup.sh --dir /mnt/backups --retention 30
#
# Переменные окружения (все необязательны, кроме секретов БД):
#   BACKUP_DIR        каталог для копий (по умолчанию ./backups)
#   RETENTION_DAYS    срок хранения в днях (по умолчанию 7)
#   COMPOSE_FILE      compose-файл (по умолчанию docker-compose.prod.yml)
#   ENV_FILE          файл с секретами (по умолчанию .env.prod)
#   POSTGRES_USER     пользователь БД (читается из ENV_FILE, если не задан)
#   POSTGRES_DB       имя базы (читается из ENV_FILE, если не задан)
#
# Пример записи в cron (ежедневно в 03:30):
#   30 3 * * * cd /opt/sellerok && ./scripts/backup.sh >> /var/log/sellerok-backup.log 2>&1
#
# ВАЖНО: дампы содержат данные кабинета, включая зашифрованные API-ключи.
# Сами ключи без ENCRYPTION_KEY бесполезны, но ENCRYPTION_KEY нельзя хранить
# в том же месте, что и дампы.

# Строгий режим: падать на ошибках, неопределённых переменных и ошибках в пайпах.
set -euo pipefail

# --- Значения по умолчанию -------------------------------------------------
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

BACKUP_DIR="${BACKUP_DIR:-${PROJECT_DIR}/backups}"
RETENTION_DAYS="${RETENTION_DAYS:-7}"
COMPOSE_FILE="${COMPOSE_FILE:-docker-compose.prod.yml}"
ENV_FILE="${ENV_FILE:-.env.prod}"
SERVICE_NAME="postgres"
# Порт не нужен: дамп снимается внутри контейнера через docker exec.
# shellcheck disable=SC2016

# --- Разбор аргументов -----------------------------------------------------
while [[ $# -gt 0 ]]; do
	case "$1" in
		--dir)
			BACKUP_DIR="$2"
			shift 2
			;;
		--retention)
			RETENTION_DAYS="$2"
			shift 2
			;;
		--compose-file)
			COMPOSE_FILE="$2"
			shift 2
			;;
		--env-file)
			ENV_FILE="$2"
			shift 2
			;;
		-h|--help)
			sed -n '2,40p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
			exit 0
			;;
		*)
			echo "ERROR: неизвестный аргумент: $1" >&2
			echo "Подсказка: $0 --help" >&2
			exit 2
			;;
	esac
done

# --- Логирование -----------------------------------------------------------
log() {
	printf '%s [backup] %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*"
}

fail() {
	printf '%s [backup] ERROR: %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*" >&2
	exit 1
}

# --- Проверка окружения ----------------------------------------------------
cd "${PROJECT_DIR}"

command -v docker >/dev/null 2>&1 || fail "docker не найден в PATH"

if [[ ! -f "${COMPOSE_FILE}" ]]; then
	fail "не найден compose-файл: ${PROJECT_DIR}/${COMPOSE_FILE}"
fi

# Читаем POSTGRES_USER/POSTGRES_DB из env-файла, если они не заданы извне.
# Значения нужны только для подключения внутри контейнера.
if [[ -z "${POSTGRES_USER:-}" || -z "${POSTGRES_DB:-}" ]]; then
	if [[ -f "${ENV_FILE}" ]]; then
		# Читаем только нужные ключи, не экспортируя файл целиком: в нём есть
		# значения со специальными символами, которые сломали бы `source`.
		# shellcheck disable=SC1090
		env_user="$(grep -E '^POSTGRES_USER=' "${ENV_FILE}" | tail -n1 | cut -d= -f2- || true)"
		env_db="$(grep -E '^POSTGRES_DB=' "${ENV_FILE}" | tail -n1 | cut -d= -f2- || true)"
		POSTGRES_USER="${POSTGRES_USER:-${env_user:-sellerok}}"
		POSTGRES_DB="${POSTGRES_DB:-${env_db:-sellerok}}"
	else
		log "WARN: ${ENV_FILE} не найден, использую значения по умолчанию"
		POSTGRES_USER="${POSTGRES_USER:-sellerok}"
		POSTGRES_DB="${POSTGRES_DB:-sellerok}"
	fi
fi

mkdir -p "${BACKUP_DIR}"

# --- Проверка, что контейнер запущен ---------------------------------------
COMPOSE_CMD=(docker compose -f "${COMPOSE_FILE}")
if [[ -f "${ENV_FILE}" ]]; then
	COMPOSE_CMD+=(--env-file "${ENV_FILE}")
fi

# Ищем id контейнера сервиса postgres.
CONTAINER_ID="$("${COMPOSE_CMD[@]}" ps -q "${SERVICE_NAME}" 2>/dev/null || true)"
if [[ -z "${CONTAINER_ID}" ]]; then
	fail "контейнер сервиса '${SERVICE_NAME}' не запущен. Запустите: docker compose -f ${COMPOSE_FILE} up -d"
fi

# Проверяем готовность БД: дамп «на холодную» может завершиться ошибкой.
if ! docker exec "${CONTAINER_ID}" pg_isready -U "${POSTGRES_USER}" -d "${POSTGRES_DB}" >/dev/null 2>&1; then
	fail "PostgreSQL не готов принимать подключения"
fi

# --- Формирование имени файла ----------------------------------------------
TIMESTAMP="$(date '+%Y%m%d_%H%M%S')"
BASENAME="${POSTGRES_DB}_${TIMESTAMP}"
# Пишем во временный файл и переименовываем только после успеха: иначе
# прерванный дамп остался бы выглядеть как валидная резервная копия.
TMP_FILE="${BACKUP_DIR}/.${BASENAME}.sql.gz.part"
FINAL_FILE="${BACKUP_DIR}/${BASENAME}.sql.gz"

# Убираем возможный мусор от предыдущих запусков.
trap 'rm -f "${TMP_FILE}"' EXIT

log "начало резервного копирования базы '${POSTGRES_DB}'"
log "каталог: ${BACKUP_DIR}, срок хранения: ${RETENTION_DAYS} дн."

# --- Снятие дампа ----------------------------------------------------------
# pg_dump запускается внутри контейнера. Пароль не передаётся в аргументах
# командной строки: он уже есть в окружении сервиса (PGPASSWORD подставляется
# через env самого контейнера, заданный POSTGRES_PASSWORD).
# -Fc (custom format) не используется намеренно: обычный SQL-дамп
# восстанавливается одной командой psql и не требует pg_restore.
PGPASSWORD_VALUE="$(
	"${COMPOSE_CMD[@]}" exec -T "${SERVICE_NAME}" printenv POSTGRES_PASSWORD 2>/dev/null | tr -d '\r\n' || true
)"

if [[ -z "${PGPASSWORD_VALUE}" ]]; then
	fail "не удалось прочитать POSTGRES_PASSWORD из контейнера"
fi

if ! docker exec -e PGPASSWORD="${PGPASSWORD_VALUE}" "${CONTAINER_ID}" \
	pg_dump --username="${POSTGRES_USER}" --dbname="${POSTGRES_DB}" \
	--clean --if-exists --no-owner --no-privileges \
	| gzip -9 > "${TMP_FILE}"; then
	fail "pg_dump завершился с ошибкой"
fi

# --- Проверка результата ---------------------------------------------------
if [[ ! -s "${TMP_FILE}" ]]; then
	fail "получен пустой дамп — копия не создана"
fi

# Минимальная проверка целостности gzip: ловит обрыв записи.
if ! gzip -t "${TMP_FILE}" 2>/dev/null; then
	fail "архив повреждён (gzip -t не прошёл)"
fi

SIZE="$(du -h "${TMP_FILE}" | cut -f1)"
mv "${TMP_FILE}" "${FINAL_FILE}"
trap - EXIT

log "дамп создан: ${FINAL_FILE} (${SIZE})"

# --- Ротация старых копий --------------------------------------------------
# Ищем только файлы нашего шаблона '<db>_*.sql.gz', чтобы не удалить чужие данные.
DELETED=0
while IFS= read -r old_file; do
	[[ -z "${old_file}" ]] && continue
	rm -f -- "${old_file}"
	DELETED=$((DELETED + 1))
	log "удалена старая копия: $(basename "${old_file}")"
done < <(find "${BACKUP_DIR}" -maxdepth 1 -type f -name "${POSTGRES_DB}_*.sql.gz" -mtime "+${RETENTION_DAYS}" 2>/dev/null)

if [[ "${DELETED}" -eq 0 ]]; then
	log "старых копий для удаления нет"
else
	log "удалено копий: ${DELETED}"
fi

# --- Итог ------------------------------------------------------------------
REMAINING="$(find "${BACKUP_DIR}" -maxdepth 1 -type f -name "${POSTGRES_DB}_*.sql.gz" 2>/dev/null | wc -l | tr -d ' ')"
log "копий в каталоге: ${REMAINING}"
log "резервное копирование завершено успешно"

exit 0
