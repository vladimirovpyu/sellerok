-- +goose Up
-- 001_init.sql
-- Ядро: пользователи, рабочие пространства, подключения к маркетплейсам,
-- курсоры синхронизации, каталог, склады, остатки, заказы, плагины,
-- шина событий (outbox) и журнал выполнения плагинов.
--
-- Требования: PostgreSQL 16+ (gen_random_uuid, ON DELETE SET NULL (column_list)).
-- Все идентификаторы — UUID; время — timestamptz в UTC.
--
-- Принципы целостности:
--  * Мультитенантность: workspace_id — корень изоляции. Там, где строка ссылается
--    на две tenant-сущности, используются СОСТАВНЫЕ внешние ключи (id, workspace_id),
--    чтобы физически исключить ссылку на данные чужого рабочего пространства.
--  * Естественные ключи данных маркетплейса привязаны к connection_id (аккаунт
--    продавца), а не к marketplace: external_id уникален в рамках аккаунта,
--    поэтому один и тот же "ORD-1" у разных клиентов — легальная ситуация.
--  * Оригинальные ответы API сохраняются в raw_data JSONB.


-- =====================================================================
-- 0. Общие типы (ENUM) и служебные функции
-- =====================================================================

CREATE TYPE marketplace_kind AS ENUM ('ozon', 'wildberries', 'yandex_market');

CREATE TYPE connection_status AS ENUM ('active', 'expired', 'revoked', 'error');

CREATE TYPE sync_status AS ENUM ('idle', 'running', 'success', 'failed', 'paused');

CREATE TYPE sync_entity AS ENUM ('products', 'orders', 'stocks', 'warehouses');

CREATE TYPE order_status AS ENUM (
    'created',    -- создан на площадке
    'assembling', -- в сборке
    'shipped',    -- передан в доставку
    'delivered',  -- доставлен
    'cancelled',  -- отменён
    'returned'    -- возврат
);

CREATE TYPE domain_event_status AS ENUM ('pending', 'processing', 'processed', 'failed', 'dead');

CREATE TYPE plugin_execution_status AS ENUM ('running', 'succeeded', 'failed', 'skipped');

-- Служебная функция: автообновление updated_at
-- +goose StatementBegin
CREATE FUNCTION set_updated_at() RETURNS trigger
    LANGUAGE plpgsql
AS $$
BEGIN
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- =====================================================================
-- 1. Ядро: users, workspaces, membership
-- =====================================================================

CREATE TABLE users (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    email         text        NOT NULL,
    password_hash text        NOT NULL,
    full_name     text,
    is_active     boolean     NOT NULL DEFAULT true,
    last_login_at timestamptz,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    deleted_at    timestamptz,

    CONSTRAINT users_email_not_blank CHECK (length(btrim(email)) > 0),
    CONSTRAINT users_email_lowercase CHECK (email = lower(email))
);

-- Уникальность email только среди неудалённых пользователей.
CREATE UNIQUE INDEX users_email_uniq_alive
    ON users (email)
    WHERE deleted_at IS NULL;

CREATE TRIGGER users_set_updated_at
    BEFORE UPDATE ON users
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE workspaces (
    id         uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    name       text        NOT NULL,
    slug       text        NOT NULL,
    owner_id   uuid        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    settings   jsonb       NOT NULL DEFAULT '{}'::jsonb,
    is_active  boolean     NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    deleted_at timestamptz,

    CONSTRAINT workspaces_name_not_blank  CHECK (length(btrim(name)) > 0),
    CONSTRAINT workspaces_slug_format     CHECK (slug ~ '^[a-z0-9][a-z0-9-]{1,62}$'),
    CONSTRAINT workspaces_settings_object CHECK (jsonb_typeof(settings) = 'object')
);

CREATE UNIQUE INDEX workspaces_slug_uniq_alive
    ON workspaces (slug)
    WHERE deleted_at IS NULL;

CREATE INDEX workspaces_owner_idx ON workspaces (owner_id) WHERE deleted_at IS NULL;

CREATE TRIGGER workspaces_set_updated_at
    BEFORE UPDATE ON workspaces
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Участники рабочего пространства: база для проверки доступов.
CREATE TABLE workspace_members (
    workspace_id uuid        NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    user_id      uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    role         text        NOT NULL DEFAULT 'member',
    created_at   timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (workspace_id, user_id),
    CONSTRAINT workspace_members_role_check CHECK (role IN ('owner', 'admin', 'member', 'viewer'))
);

CREATE INDEX workspace_members_user_idx ON workspace_members (user_id);

-- =====================================================================
-- 2. Ядро: подключения к маркетплейсам
--    api_key_encrypted / client_secret_encrypted хранят ТОЛЬКО шифротекст
--    (AEAD-конверт: nonce + ciphertext); ключ шифрования — вне БД.
-- =====================================================================

CREATE TABLE marketplace_connections (
    id                      uuid              PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id            uuid              NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    marketplace             marketplace_kind  NOT NULL,
    title                   text              NOT NULL,
    client_id               text,
    api_key_encrypted       bytea             NOT NULL,
    client_secret_encrypted bytea,
    key_fingerprint         text              NOT NULL,
    scopes                  text[]            NOT NULL DEFAULT '{}'::text[],
    status                  connection_status NOT NULL DEFAULT 'active',
    last_error              text,
    last_checked_at         timestamptz,
    expires_at              timestamptz,
    created_at              timestamptz       NOT NULL DEFAULT now(),
    updated_at              timestamptz       NOT NULL DEFAULT now(),
    deleted_at              timestamptz,

    CONSTRAINT marketplace_connections_title_not_blank CHECK (length(btrim(title)) > 0),
    -- Цели составных FK дочерних таблиц (tenant- и marketplace-согласованность).
    CONSTRAINT marketplace_connections_id_ws_uniq        UNIQUE (id, workspace_id),
    CONSTRAINT marketplace_connections_id_marketplace_uniq UNIQUE (id, marketplace)
);

-- Одно активное подключение данного маркетплейса на рабочее пространство.
CREATE UNIQUE INDEX marketplace_connections_ws_marketplace_uniq_alive
    ON marketplace_connections (workspace_id, marketplace)
    WHERE deleted_at IS NULL;

CREATE INDEX marketplace_connections_ws_status_idx
    ON marketplace_connections (workspace_id, status)
    WHERE deleted_at IS NULL;

CREATE INDEX marketplace_connections_key_fingerprint_idx
    ON marketplace_connections (key_fingerprint);

CREATE TRIGGER marketplace_connections_set_updated_at
    BEFORE UPDATE ON marketplace_connections
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- =====================================================================
-- 3. Ядро: курсоры синхронизации (пагинация, статусы, ошибки)
-- =====================================================================

CREATE TABLE sync_cursors (
    id              uuid          PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    uuid          NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    connection_id   uuid          NOT NULL,
    entity          sync_entity   NOT NULL,
    cursor          text,
    page            integer       NOT NULL DEFAULT 0,
    status          sync_status   NOT NULL DEFAULT 'idle',
    last_synced_at  timestamptz,
    next_sync_at    timestamptz,
    last_error      text,
    failure_count   integer       NOT NULL DEFAULT 0,
    locked_by       text,
    locked_until    timestamptz,
    items_processed bigint        NOT NULL DEFAULT 0,
    created_at      timestamptz   NOT NULL DEFAULT now(),
    updated_at      timestamptz   NOT NULL DEFAULT now(),

    CONSTRAINT sync_cursors_page_non_negative    CHECK (page >= 0),
    CONSTRAINT sync_cursors_failure_non_negative CHECK (failure_count >= 0),
    CONSTRAINT sync_cursors_items_non_negative   CHECK (items_processed >= 0),
    CONSTRAINT sync_cursors_unique_per_entity    UNIQUE (connection_id, entity),
    -- Подключение обязано принадлежать тому же рабочему пространству.
    CONSTRAINT sync_cursors_connection_fk
        FOREIGN KEY (connection_id, workspace_id)
        REFERENCES marketplace_connections (id, workspace_id)
        ON DELETE RESTRICT
);

-- Выборка задач, готовых к запуску: status + next_sync_at.
CREATE INDEX sync_cursors_due_idx
    ON sync_cursors (next_sync_at)
    WHERE status IN ('idle', 'failed');

CREATE INDEX sync_cursors_ws_status_idx ON sync_cursors (workspace_id, status);

-- Аренда курсора воркером: не даёт двум воркерам взять одну задачу.
CREATE INDEX sync_cursors_lease_idx
    ON sync_cursors (locked_until)
    WHERE status = 'running';

CREATE TRIGGER sync_cursors_set_updated_at
    BEFORE UPDATE ON sync_cursors
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- =====================================================================
-- 4. Каталог: products (мастер-товары) и привязка к площадкам
-- =====================================================================

CREATE TABLE products (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid        NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    sku          text        NOT NULL,
    name         text        NOT NULL,
    barcode      text,
    brand        text,
    category     text,
    description  text,
    attributes   jsonb       NOT NULL DEFAULT '{}'::jsonb,
    is_archived  boolean     NOT NULL DEFAULT false,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    deleted_at   timestamptz,

    CONSTRAINT products_sku_not_blank      CHECK (length(btrim(sku)) > 0),
    CONSTRAINT products_name_not_blank     CHECK (length(btrim(name)) > 0),
    CONSTRAINT products_attributes_object  CHECK (jsonb_typeof(attributes) = 'object'),
    CONSTRAINT products_workspace_sku_uniq UNIQUE (workspace_id, sku),
    CONSTRAINT products_id_ws_uniq          UNIQUE (id, workspace_id)
);

CREATE INDEX products_ws_alive_idx
    ON products (workspace_id, created_at DESC)
    WHERE deleted_at IS NULL;

CREATE INDEX products_barcode_idx
    ON products (workspace_id, barcode)
    WHERE barcode IS NOT NULL;

CREATE INDEX products_name_lower_idx ON products (workspace_id, lower(name) text_pattern_ops);

CREATE INDEX products_attributes_gin_idx ON products USING gin (attributes jsonb_path_ops);

CREATE TRIGGER products_set_updated_at
    BEFORE UPDATE ON products
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Привязка мастер-товара к конкретной площадке. raw_data — оригинальный ответ API.
CREATE TABLE marketplace_products (
    id                 uuid             PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id       uuid             NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    product_id         uuid             NOT NULL,
    connection_id      uuid             NOT NULL,
    marketplace        marketplace_kind NOT NULL,
    external_id        text             NOT NULL,
    external_sku       text,
    name               text,
    price              numeric(14, 2),
    old_price          numeric(14, 2),
    currency           char(3)          NOT NULL DEFAULT 'RUB',
    commission_percent numeric(5, 2),
    is_active          boolean          NOT NULL DEFAULT true,
    raw_data           jsonb            NOT NULL DEFAULT '{}'::jsonb,
    raw_fetched_at     timestamptz,
    created_at         timestamptz      NOT NULL DEFAULT now(),
    updated_at         timestamptz      NOT NULL DEFAULT now(),

    CONSTRAINT marketplace_products_external_id_not_blank CHECK (length(btrim(external_id)) > 0),
    CONSTRAINT marketplace_products_price_non_negative     CHECK (price IS NULL OR price >= 0),
    CONSTRAINT marketplace_products_raw_data_object        CHECK (jsonb_typeof(raw_data) = 'object'),
    -- external_id уникален в пределах аккаунта продавца (connection), НЕ глобально.
    CONSTRAINT marketplace_products_connection_external_uniq UNIQUE (connection_id, external_id),
    CONSTRAINT marketplace_products_product_connection_uniq  UNIQUE (product_id, connection_id),
    CONSTRAINT marketplace_products_id_ws_uniq               UNIQUE (id, workspace_id),
    CONSTRAINT marketplace_products_id_marketplace_uniq      UNIQUE (id, marketplace),
    -- Товар и подключение обязаны принадлежать тому же рабочему пространству.
    CONSTRAINT marketplace_products_product_fk
        FOREIGN KEY (product_id, workspace_id)
        REFERENCES products (id, workspace_id)
        ON DELETE CASCADE,
    CONSTRAINT marketplace_products_connection_fk
        FOREIGN KEY (connection_id, workspace_id)
        REFERENCES marketplace_connections (id, workspace_id)
        ON DELETE RESTRICT,
    -- Денормализованный marketplace не может расходиться с подключением.
    CONSTRAINT marketplace_products_connection_marketplace_fk
        FOREIGN KEY (connection_id, marketplace)
        REFERENCES marketplace_connections (id, marketplace)
        ON DELETE RESTRICT
);

CREATE INDEX marketplace_products_product_idx ON marketplace_products (product_id);

CREATE INDEX marketplace_products_ws_marketplace_idx
    ON marketplace_products (workspace_id, marketplace)
    WHERE is_active;

CREATE INDEX marketplace_products_raw_data_gin_idx
    ON marketplace_products USING gin (raw_data jsonb_path_ops);

CREATE TRIGGER marketplace_products_set_updated_at
    BEFORE UPDATE ON marketplace_products
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- =====================================================================
-- 5. Склады и остатки
-- =====================================================================

CREATE TABLE warehouses (
    id            uuid             PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id  uuid             NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    connection_id uuid,
    marketplace   marketplace_kind,
    external_id   text,
    name          text             NOT NULL,
    address       text,
    is_active     boolean          NOT NULL DEFAULT true,
    raw_data      jsonb            NOT NULL DEFAULT '{}'::jsonb,
    created_at    timestamptz      NOT NULL DEFAULT now(),
    updated_at    timestamptz      NOT NULL DEFAULT now(),
    deleted_at    timestamptz,

    CONSTRAINT warehouses_name_not_blank  CHECK (length(btrim(name)) > 0),
    CONSTRAINT warehouses_raw_data_object CHECK (jsonb_typeof(raw_data) = 'object'),
    -- Внешний идентификатор уникален в рамках подключения; локальные склады (NULL) не конфликтуют.
    CONSTRAINT warehouses_connection_external_uniq UNIQUE (connection_id, external_id),
    CONSTRAINT warehouses_id_ws_uniq                UNIQUE (id, workspace_id),
    -- Склад площадки привязан к подключению того же рабочего пространства.
    CONSTRAINT warehouses_connection_fk
        FOREIGN KEY (connection_id, workspace_id)
        REFERENCES marketplace_connections (id, workspace_id)
        ON DELETE SET NULL (connection_id)
);

CREATE INDEX warehouses_ws_idx ON warehouses (workspace_id) WHERE deleted_at IS NULL;

CREATE TRIGGER warehouses_set_updated_at
    BEFORE UPDATE ON warehouses
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Остатки: текущий срез по складу и товару площадки.
CREATE TABLE stocks (
    id                     uuid             PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id           uuid             NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    warehouse_id           uuid             NOT NULL,
    marketplace_product_id uuid             NOT NULL,
    marketplace            marketplace_kind NOT NULL,
    quantity               integer          NOT NULL DEFAULT 0,
    reserved               integer          NOT NULL DEFAULT 0,
    available              integer          NOT NULL DEFAULT 0,
    raw_data               jsonb            NOT NULL DEFAULT '{}'::jsonb,
    synced_at              timestamptz      NOT NULL DEFAULT now(),
    created_at             timestamptz      NOT NULL DEFAULT now(),
    updated_at             timestamptz      NOT NULL DEFAULT now(),

    CONSTRAINT stocks_quantity_non_negative CHECK (quantity >= 0),
    CONSTRAINT stocks_reserved_non_negative CHECK (reserved >= 0),
    CONSTRAINT stocks_raw_data_object       CHECK (jsonb_typeof(raw_data) = 'object'),
    -- Текущий срез: одна строка на пару (склад, товар площадки).
    CONSTRAINT stocks_warehouse_product_uniq UNIQUE (warehouse_id, marketplace_product_id),
    -- Склад и товар площадки обязаны принадлежать тому же рабочему пространству.
    CONSTRAINT stocks_warehouse_fk
        FOREIGN KEY (warehouse_id, workspace_id)
        REFERENCES warehouses (id, workspace_id)
        ON DELETE CASCADE,
    CONSTRAINT stocks_marketplace_product_fk
        FOREIGN KEY (marketplace_product_id, workspace_id)
        REFERENCES marketplace_products (id, workspace_id)
        ON DELETE CASCADE,
    -- Денормализованный marketplace не может расходиться с товаром площадки.
    CONSTRAINT stocks_marketplace_product_marketplace_fk
        FOREIGN KEY (marketplace_product_id, marketplace)
        REFERENCES marketplace_products (id, marketplace)
        ON DELETE CASCADE
);

CREATE INDEX stocks_ws_marketplace_idx ON stocks (workspace_id, marketplace);

CREATE INDEX stocks_product_idx ON stocks (marketplace_product_id);

CREATE INDEX stocks_low_stock_idx
    ON stocks (workspace_id, available)
    WHERE available <= 0;

CREATE TRIGGER stocks_set_updated_at
    BEFORE UPDATE ON stocks
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- =====================================================================
-- 6. Заказы и позиции заказов
-- =====================================================================

CREATE TABLE orders (
    id               uuid             PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id     uuid             NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    connection_id    uuid             NOT NULL,
    marketplace      marketplace_kind NOT NULL,
    external_id      text             NOT NULL,
    external_number  text,
    status           order_status     NOT NULL DEFAULT 'created',
    customer_name    text,
    total_amount     numeric(14, 2)   NOT NULL DEFAULT 0,
    currency         char(3)          NOT NULL DEFAULT 'RUB',
    delivery_address text,
    placed_at        timestamptz      NOT NULL,
    shipped_at       timestamptz,
    delivered_at     timestamptz,
    cancelled_at     timestamptz,
    raw_data         jsonb            NOT NULL DEFAULT '{}'::jsonb,
    raw_fetched_at   timestamptz,
    created_at       timestamptz      NOT NULL DEFAULT now(),
    updated_at       timestamptz      NOT NULL DEFAULT now(),

    CONSTRAINT orders_external_id_not_blank CHECK (length(btrim(external_id)) > 0),
    CONSTRAINT orders_total_non_negative    CHECK (total_amount >= 0),
    CONSTRAINT orders_raw_data_object       CHECK (jsonb_typeof(raw_data) = 'object'),
    -- Идемпотентность приёма: один внешний заказ аккаунта = одна строка.
    -- Ключ включает connection_id, а не marketplace: у разных клиентов
    -- нумерация заказов независима ("ORD-1" у каждого свой).
    CONSTRAINT orders_connection_external_uniq UNIQUE (connection_id, external_id),
    CONSTRAINT orders_id_ws_uniq               UNIQUE (id, workspace_id),
    CONSTRAINT orders_connection_fk
        FOREIGN KEY (connection_id, workspace_id)
        REFERENCES marketplace_connections (id, workspace_id)
        ON DELETE RESTRICT,
    CONSTRAINT orders_connection_marketplace_fk
        FOREIGN KEY (connection_id, marketplace)
        REFERENCES marketplace_connections (id, marketplace)
        ON DELETE RESTRICT
);

-- Основной рабочий сценарий: список заказов рабочего пространства по времени.
CREATE INDEX orders_ws_placed_at_idx ON orders (workspace_id, placed_at DESC);

CREATE INDEX orders_ws_status_placed_at_idx ON orders (workspace_id, status, placed_at DESC);

CREATE INDEX orders_connection_idx ON orders (connection_id);

CREATE INDEX orders_raw_data_gin_idx ON orders USING gin (raw_data jsonb_path_ops);

CREATE TRIGGER orders_set_updated_at
    BEFORE UPDATE ON orders
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TABLE order_items (
    id                     uuid           PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id           uuid           NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    order_id               uuid           NOT NULL,
    product_id             uuid,
    marketplace_product_id uuid,
    external_item_id       text,
    sku                    text,
    name                   text           NOT NULL,
    quantity               integer        NOT NULL DEFAULT 1,
    unit_price             numeric(14, 2) NOT NULL DEFAULT 0,
    total_price            numeric(14, 2) NOT NULL DEFAULT 0,
    currency               char(3)        NOT NULL DEFAULT 'RUB',
    raw_data               jsonb          NOT NULL DEFAULT '{}'::jsonb,
    created_at             timestamptz    NOT NULL DEFAULT now(),
    updated_at             timestamptz    NOT NULL DEFAULT now(),

    CONSTRAINT order_items_quantity_positive   CHECK (quantity > 0),
    CONSTRAINT order_items_price_non_negative  CHECK (unit_price >= 0 AND total_price >= 0),
    CONSTRAINT order_items_raw_data_object     CHECK (jsonb_typeof(raw_data) = 'object'),
    CONSTRAINT order_items_order_external_uniq UNIQUE (order_id, external_item_id),
    CONSTRAINT order_items_order_fk
        FOREIGN KEY (order_id, workspace_id)
        REFERENCES orders (id, workspace_id)
        ON DELETE CASCADE,
    -- Ссылки на каталог необязательны: товар мог быть удалён/ещё не сопоставлен.
    CONSTRAINT order_items_product_fk
        FOREIGN KEY (product_id, workspace_id)
        REFERENCES products (id, workspace_id)
        ON DELETE SET NULL (product_id),
    CONSTRAINT order_items_marketplace_product_fk
        FOREIGN KEY (marketplace_product_id, workspace_id)
        REFERENCES marketplace_products (id, workspace_id)
        ON DELETE SET NULL (marketplace_product_id)
);

CREATE INDEX order_items_order_idx ON order_items (order_id);

CREATE INDEX order_items_product_idx
    ON order_items (workspace_id, product_id)
    WHERE product_id IS NOT NULL;

CREATE INDEX order_items_ws_idx ON order_items (workspace_id);

CREATE TRIGGER order_items_set_updated_at
    BEFORE UPDATE ON order_items
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- =====================================================================
-- 7. Расширяемость: реестр плагинов и активация в рабочих пространствах
-- =====================================================================

CREATE TABLE plugins (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    code         text        NOT NULL,
    name         text        NOT NULL,
    version      text        NOT NULL DEFAULT '0.1.0',
    description  text,
    author       text,
    manifest     jsonb       NOT NULL DEFAULT '{}'::jsonb,
    is_core      boolean     NOT NULL DEFAULT false,
    is_available boolean     NOT NULL DEFAULT true,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT plugins_code_not_blank  CHECK (length(btrim(code)) > 0),
    CONSTRAINT plugins_code_format     CHECK (code ~ '^[a-z0-9][a-z0-9_-]{1,62}$'),
    CONSTRAINT plugins_manifest_object CHECK (jsonb_typeof(manifest) = 'object'),
    CONSTRAINT plugins_code_uniq       UNIQUE (code)
);

CREATE INDEX plugins_available_idx ON plugins (code) WHERE is_available;

CREATE TRIGGER plugins_set_updated_at
    BEFORE UPDATE ON plugins
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- Активация плагина для конкретного клиента (feature flag).
CREATE TABLE workspace_plugins (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id uuid        NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    plugin_id    uuid        NOT NULL REFERENCES plugins (id) ON DELETE CASCADE,
    is_enabled   boolean     NOT NULL DEFAULT true,
    config       jsonb       NOT NULL DEFAULT '{}'::jsonb,
    activated_by uuid        REFERENCES users (id) ON DELETE SET NULL,
    activated_at timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT workspace_plugins_config_object CHECK (jsonb_typeof(config) = 'object'),
    CONSTRAINT workspace_plugins_ws_plugin_uniq UNIQUE (workspace_id, plugin_id),
    CONSTRAINT workspace_plugins_expires_after_activation
        CHECK (expires_at IS NULL OR expires_at > activated_at)
);

-- Быстрая проверка флага: включён и не истёк.
CREATE INDEX workspace_plugins_enabled_idx
    ON workspace_plugins (workspace_id, plugin_id)
    WHERE is_enabled;

CREATE INDEX workspace_plugins_expires_idx
    ON workspace_plugins (expires_at)
    WHERE is_enabled AND expires_at IS NOT NULL;

CREATE INDEX workspace_plugins_config_gin_idx
    ON workspace_plugins USING gin (config jsonb_path_ops);

CREATE TRIGGER workspace_plugins_set_updated_at
    BEFORE UPDATE ON workspace_plugins
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- =====================================================================
-- 8. Внутренняя шина событий (Outbox)
-- =====================================================================

CREATE TABLE domain_events (
    id             uuid                PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id   uuid                NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    event_type     text                NOT NULL,
    aggregate_type text                NOT NULL,
    aggregate_id   uuid,
    payload        jsonb               NOT NULL DEFAULT '{}'::jsonb,
    status         domain_event_status NOT NULL DEFAULT 'pending',
    attempts       integer             NOT NULL DEFAULT 0,
    max_attempts   integer             NOT NULL DEFAULT 5,
    available_at   timestamptz         NOT NULL DEFAULT now(),
    locked_by      text,
    locked_until   timestamptz,
    processed_at   timestamptz,
    last_error     text,
    created_at     timestamptz         NOT NULL DEFAULT now(),
    updated_at     timestamptz         NOT NULL DEFAULT now(),

    CONSTRAINT domain_events_event_type_not_blank CHECK (length(btrim(event_type)) > 0),
    CONSTRAINT domain_events_payload_object        CHECK (jsonb_typeof(payload) = 'object'),
    CONSTRAINT domain_events_attempts_non_negative CHECK (attempts >= 0),
    CONSTRAINT domain_events_max_attempts_positive CHECK (max_attempts > 0),
    CONSTRAINT domain_events_id_ws_uniq            UNIQUE (id, workspace_id)
    -- aggregate_id полиморфный (order/product/...), поэтому FK здесь не ставится.
);

-- Главный индекс воркера outbox: выборка готовых событий.
CREATE INDEX domain_events_dispatch_idx
    ON domain_events (available_at, created_at)
    WHERE status IN ('pending', 'failed');

CREATE INDEX domain_events_ws_created_idx
    ON domain_events (workspace_id, created_at DESC);

CREATE INDEX domain_events_aggregate_idx
    ON domain_events (aggregate_type, aggregate_id)
    WHERE aggregate_id IS NOT NULL;

-- Аренда событий: позволяет разбирать зависшие processing-события.
CREATE INDEX domain_events_stale_lock_idx
    ON domain_events (locked_until)
    WHERE status = 'processing';

CREATE INDEX domain_events_payload_gin_idx
    ON domain_events USING gin (payload jsonb_path_ops);

CREATE TRIGGER domain_events_set_updated_at
    BEFORE UPDATE ON domain_events
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- =====================================================================
-- 9. Журнал выполнения плагинов: аудит + защита от дублей
-- =====================================================================

CREATE TABLE plugin_executions (
    id              uuid                    PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id    uuid                    NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
    plugin_id       uuid                    NOT NULL REFERENCES plugins (id) ON DELETE CASCADE,
    event_id        uuid,
    idempotency_key text                    NOT NULL,
    status          plugin_execution_status NOT NULL DEFAULT 'running',
    attempt         integer                 NOT NULL DEFAULT 1,
    input           jsonb                   NOT NULL DEFAULT '{}'::jsonb,
    output          jsonb,
    error_message   text,
    duration_ms     integer,
    started_at      timestamptz             NOT NULL DEFAULT now(),
    finished_at     timestamptz,
    created_at      timestamptz             NOT NULL DEFAULT now(),
    updated_at      timestamptz             NOT NULL DEFAULT now(),

    CONSTRAINT plugin_executions_key_not_blank    CHECK (length(btrim(idempotency_key)) > 0),
    CONSTRAINT plugin_executions_attempt_positive CHECK (attempt > 0),
    CONSTRAINT plugin_executions_input_object     CHECK (jsonb_typeof(input) = 'object'),
    CONSTRAINT plugin_executions_output_object    CHECK (output IS NULL OR jsonb_typeof(output) = 'object'),
    CONSTRAINT plugin_executions_duration_non_negative
        CHECK (duration_ms IS NULL OR duration_ms >= 0),
    -- Ключ идемпотентности уникален для плагина в рамках рабочего пространства.
    CONSTRAINT plugin_executions_idempotency_uniq UNIQUE (workspace_id, plugin_id, idempotency_key),
    -- Событие-источник обязано принадлежать тому же рабочему пространству.
    CONSTRAINT plugin_executions_event_fk
        FOREIGN KEY (event_id, workspace_id)
        REFERENCES domain_events (id, workspace_id)
        ON DELETE SET NULL (event_id)
);

CREATE INDEX plugin_executions_event_idx
    ON plugin_executions (event_id)
    WHERE event_id IS NOT NULL;

CREATE INDEX plugin_executions_ws_status_idx
    ON plugin_executions (workspace_id, status, started_at DESC);

-- Поиск «повисших» выполнений для watchdog-воркера.
CREATE INDEX plugin_executions_running_idx
    ON plugin_executions (started_at)
    WHERE status = 'running';

CREATE TRIGGER plugin_executions_set_updated_at
    BEFORE UPDATE ON plugin_executions
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- +goose Down
DROP TABLE IF EXISTS plugin_executions;
DROP TABLE IF EXISTS domain_events;
DROP TABLE IF EXISTS workspace_plugins;
DROP TABLE IF EXISTS plugins;
DROP TABLE IF EXISTS order_items;
DROP TABLE IF EXISTS orders;
DROP TABLE IF EXISTS stocks;
DROP TABLE IF EXISTS warehouses;
DROP TABLE IF EXISTS marketplace_products;
DROP TABLE IF EXISTS products;
DROP TABLE IF EXISTS sync_cursors;
DROP TABLE IF EXISTS marketplace_connections;
DROP TABLE IF EXISTS workspace_members;
DROP TABLE IF EXISTS workspaces;
DROP TABLE IF EXISTS users;
DROP FUNCTION IF EXISTS set_updated_at();
DROP TYPE IF EXISTS plugin_execution_status;
DROP TYPE IF EXISTS domain_event_status;
DROP TYPE IF EXISTS order_status;
DROP TYPE IF EXISTS sync_entity;
DROP TYPE IF EXISTS sync_status;
DROP TYPE IF EXISTS connection_status;
DROP TYPE IF EXISTS marketplace_kind;
