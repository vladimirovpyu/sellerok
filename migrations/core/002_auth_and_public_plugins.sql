-- +goose Up
-- 002_auth_and_public_plugins.sql
-- Минимальная авторизация и публичность плагинов.
--
-- 1) plugins.is_public отделяет «доступен всем клиентам» от is_available
--    («реализация работоспособна»). Список плагинов для кабинета показывает
--    публичные плагины ПЛЮС уже подключённые этому рабочему пространству —
--    так клиент видит кастомные модули, но не чужие приватные.
-- 2) users.email_verified_at — задел под подтверждение почты; заполняется
--    автоматически при регистрации, чтобы не усложнять MVP-поток.
-- 3) Индекс по нижнему регистру email уже обеспечен CHECK-ограничением
--    users_email_lowercase, поэтому дополнительный функциональный индекс
--    не требуется.

ALTER TABLE plugins
    ADD COLUMN is_public boolean NOT NULL DEFAULT false;

-- Публичные плагины перечисляются в кабинете всем клиентам.
CREATE INDEX plugins_public_idx
    ON plugins (code)
    WHERE is_public AND is_available;

ALTER TABLE users
    ADD COLUMN email_verified_at timestamptz;

COMMENT ON COLUMN plugins.is_public IS
    'Плагин виден всем рабочим пространствам в каталоге кабинета.';
COMMENT ON COLUMN users.email_verified_at IS
    'Момент подтверждения email; NULL — адрес не подтверждён.';

-- +goose Down
ALTER TABLE users
    DROP COLUMN IF EXISTS email_verified_at;

DROP INDEX IF EXISTS plugins_public_idx;

ALTER TABLE plugins
    DROP COLUMN IF EXISTS is_public;
