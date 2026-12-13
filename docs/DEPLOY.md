# Sellerok — деплой на чистый VPS (Ubuntu)

Пошаговая инструкция первого запуска production-окружения с автоматическим
HTTPS, изоляцией портов и резервным копированием.

---

## 0. Требования

| Параметр | Минимум | Рекомендуется |
|---|---|---|
| ОС | Ubuntu 22.04 LTS | Ubuntu 24.04 LTS |
| RAM | 1 ГБ | 2 ГБ |
| Диск | 10 ГБ | 20 ГБ |
| CPU | 1 vCPU | 2 vCPU |

Для 1 ГБ RAM уменьшите лимиты в `.env.prod`:
`POSTGRES_MEMORY_LIMIT=512M`, `APP_MEMORY_LIMIT=384M`.

---

## 1. Подготовка сервера

```bash
# Обновление системы
sudo apt-get update && sudo apt-get upgrade -y

# Установка Docker из официального репозитория
sudo apt-get install -y ca-certificates curl gnupg
sudo install -m 0755 -d /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/ubuntu/gpg \
  | sudo gpg --dearmor -o /etc/apt/keyrings/docker.gpg
sudo chmod a+r /etc/apt/keyrings/docker.gpg

echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] \
https://download.docker.com/linux/ubuntu $(. /etc/os-release && echo $VERSION_CODENAME) stable" \
  | sudo tee /etc/apt/sources.list.d/docker.list > /dev/null

sudo apt-get update
sudo apt-get install -y docker-ce docker-ce-cli containerd.io docker-compose-plugin

# Docker без sudo (потребуется перелогиниться)
sudo usermod -aG docker "$USER"
```

Проверка: `docker --version && docker compose version`.

---

## 2. Файрвол

Наружу нужны **только** 22 (SSH), 80 и 443. PostgreSQL и приложение
портов не публикуют — они доступны лишь внутри Docker-сети.

```bash
sudo ufw default deny incoming
sudo ufw default allow outgoing
sudo ufw allow 22/tcp    # SSH
sudo ufw allow 80/tcp    # HTTP (нужен для ACME и редиректа)
sudo ufw allow 443/tcp   # HTTPS
sudo ufw allow 443/udp   # HTTP/3 (опционально)
sudo ufw enable
sudo ufw status
```

> Порты 5432 и 8080 открывать **не нужно**: они не проброшены на хост.

---

## 3. DNS

Создайте A-запись домена, указывающую на IP сервера:

```
sellerok.example.com.  A  203.0.113.10
```

Проверьте **до** запуска — Caddy не сможет выпустить сертификат, пока
домен не резолвится:

```bash
dig +short sellerok.example.com
```

---

## 4. Код проекта

```bash
sudo mkdir -p /opt/sellerok && sudo chown "$USER":"$USER" /opt/sellerok
git clone <REPOSITORY_URL> /opt/sellerok
cd /opt/sellerok
```

---

## 5. Секреты

```bash
cp .env.prod.example .env.prod
chmod 600 .env.prod
```

Сгенерируйте значения:

```bash
echo "POSTGRES_PASSWORD=$(openssl rand -base64 32)"
echo "ENCRYPTION_KEY=$(openssl rand -hex 32)"
echo "JWT_SECRET=$(openssl rand -base64 48)"
```

Заполните `.env.prod`:

```bash
nano .env.prod
```

Обязательные поля:

| Переменная | Значение |
|---|---|
| `DOMAIN` | ваш домен, например `sellerok.example.com` |
| `ACME_EMAIL` | email для уведомлений Let's Encrypt |
| `POSTGRES_PASSWORD` | результат `openssl rand -base64 32` |
| `ENCRYPTION_KEY` | результат `openssl rand -hex 32` (**ровно 64 hex-символа**) |
| `JWT_SECRET` | результат `openssl rand -base64 48` (минимум 32 байта) |

> **Сохраните `ENCRYPTION_KEY` в менеджере секретов отдельно от дампов БД.**
> Без него сохранённые API-ключи маркетплейсов восстановить невозможно.

---

## 6. Запуск

```bash
cd /opt/sellerok
docker compose -f docker-compose.prod.yml --env-file .env.prod up -d --build
```

Проверка статуса (все сервисы должны быть `healthy`, `migrate` — `Exited (0)`):

```bash
docker compose -f docker-compose.prod.yml --env-file .env.prod ps
```

Смотрите логи, если что-то не поднялось:

```bash
docker compose -f docker-compose.prod.yml --env-file .env.prod logs -f caddy
docker compose -f docker-compose.prod.yml --env-file .env.prod logs -f app
```

---

## 7. Проверка

```bash
# HTTPS отвечает
curl -I https://sellerok.example.com

# HTTP редиректит на HTTPS (308)
curl -I http://sellerok.example.com

# API работает (401 без токена — это правильный ответ)
curl -s https://sellerok.example.com/api/v1/connections

# Регистрация первого пользователя
curl -X POST https://sellerok.example.com/api/v1/auth/register \
  -H 'Content-Type: application/json' \
  -d '{"email":"owner@example.com","password":"change-me-please"}'
```

Откройте `https://sellerok.example.com` в браузере — должен открыться
интерфейс входа.

---

## 8. Резервное копирование

Разовая проверка:

```bash
cd /opt/sellerok
./scripts/backup.sh
ls -la backups/
```

Добавьте в cron (ежедневно в 03:30):

```bash
crontab -e
```

```cron
30 3 * * * cd /opt/sellerok && ./scripts/backup.sh >> /var/log/sellerok-backup.log 2>&1
```

Проверьте, что задача добавилась: `crontab -l`.

**Проверьте восстановление** (обязательно хотя бы раз):

```bash
cd /opt/sellerok
DUMP=$(ls -t backups/*.sql.gz | head -1)

docker compose -f docker-compose.prod.yml --env-file .env.prod \
  exec -T postgres psql -U sellerok -d postgres -c "DROP DATABASE IF EXISTS restore_check;"
docker compose -f docker-compose.prod.yml --env-file .env.prod \
  exec -T postgres psql -U sellerok -d postgres -c "CREATE DATABASE restore_check;"

zcat "$DUMP" | docker compose -f docker-compose.prod.yml --env-file .env.prod \
  exec -T postgres psql -U sellerok -d restore_check

docker compose -f docker-compose.prod.yml --env-file .env.prod \
  exec -T postgres psql -U sellerok -d restore_check -c "\dt"
docker compose -f docker-compose.prod.yml --env-file .env.prod \
  exec -T postgres psql -U sellerok -d postgres -c "DROP DATABASE restore_check;"
```

---

## 9. Обновление версии

```bash
cd /opt/sellerok
git pull
./scripts/backup.sh   # резервная копия ПЕРЕД миграциями
docker compose -f docker-compose.prod.yml --env-file .env.prod up -d --build
```

Миграции применяются сервисом `migrate` автоматически при старте.

---

## 10. Частые проблемы

| Симптом | Причина | Решение |
|---|---|---|
| Caddy не выпускает сертификат | домен не резолвится или закрыт порт 80 | проверьте `dig +short $DOMAIN` и `ufw status` |
| `app` перезапускается | неверный `DATABASE_URL` или БД не готова | `logs app`, `logs postgres` |
| `migrate` завершился с ошибкой | ошибка в SQL-миграции | `logs migrate` |
| Сайт недоступен, контейнеры живы | порт 443 закрыт в файрволе | `ufw allow 443/tcp` |
| `ENCRYPTION_KEY is required` | ключ не заполнен | задайте ровно 64 hex-символа |
| Кончилось место | логи/дампы | `docker system prune -a`, старые дампы удаляет `backup.sh` |

Диагностика портов (наружу должны смотреть только 80/443):

```bash
sudo ss -ltnp | grep -E ':(80|443|5432|8080)\b'
```

Ожидается: `docker-proxy` на 80 и 443. Строк с 5432 и 8080 от **наших**
контейнеров быть не должно.

Проверить, что именно наш контейнер не публикует порт (должно быть `null`):

```bash
docker inspect sellerok-prod-postgres-1 --format '{{json .NetworkSettings.Ports}}'
# Ожидается: {"5432/tcp":null}

docker inspect sellerok-prod-app-1 --format '{{json .NetworkSettings.Ports}}'
# Ожидается: {"8080/tcp":null}
```

> Если на хосте порт 5432 занят другим приложением или контейнером — это не
> конфликт: наш PostgreSQL порт не публикует и работает только внутри
> Docker-сети. Убедиться, что подключиться снаружи нельзя:
>
> ```bash
> docker run --rm postgres:16-alpine \
>   psql -h <IP_СЕРВЕРА> -p 5432 -U sellerok -d sellerok -c 'select 1'
> # Ожидается ошибка соединения.

Заходим в базу при необходимости:

```bash
docker compose -f docker-compose.prod.yml --env-file .env.prod exec postgres \
  psql -U sellerok -d sellerok
```
