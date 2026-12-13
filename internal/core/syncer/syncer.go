// Package syncer реализует фоновый воркер синхронизации с маркетплейсами
// и запись событий во внутреннюю шину (outbox, таблица domain_events).
//
// Принципы (SPEC.md, раздел 3.3):
//   - ядро — единственный источник истины: заказы/остатки пишутся в БД, события
//     создаются в ТОЙ ЖЕ транзакции, что исключает потерю события при сбое;
//   - работа идемпотентна: повторный проход не дублирует заказы (уникальный
//     ключ connection_id + external_id) и не создаёт повторных событий;
//   - сбой фиксируется в sync_cursors (last_error, failure_count) и не роняет
//     процесс: следующая попытка произойдёт по расписанию.
package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core/accounts"
	"github.com/sellerok/sellerok/internal/core/marketplace"
)

// События шины domain_events, публикуемые этим воркером.
const (
	// EventOrderCreated — создан новый заказ.
	EventOrderCreated = "order.created"
	// EventStockChanged — изменился остаток товара.
	EventStockChanged = "stock.changed"
)

// Настройки по умолчанию.
const (
	// defaultInterval — период опроса готовых курсоров.
	defaultInterval = 90 * time.Second
	// defaultBatchLimit — размер страницы, запрашиваемой у площадки.
	defaultBatchLimit = 100
	// defaultMaxPages — предохранитель от бесконечной пагинации при сбое API.
	defaultMaxPages = 50
	// defaultRetryBackoff — задержка перед повторной попыткой после ошибки.
	defaultRetryBackoff = 5 * time.Minute
	// defaultOrdersLookback — стартовое окно выборки заказов при пустом курсоре.
	defaultOrdersLookback = 24 * time.Hour
	// lockTimeout — на сколько воркер «арендует» курсор.
	lockTimeout = 10 * time.Minute
	// staleLockTimeout — через какое время аренда считается протухшей.
	staleLockTimeout = 15 * time.Minute
	// maxErrorLength — ограничение длины текста ошибки для колонки last_error.
	maxErrorLength = 2000
)

// Config — настройки воркера.
type Config struct {
	// Interval — период опроса готовых курсоров.
	Interval time.Duration
	// BatchLimit — размер страницы при обращении к API площадки.
	BatchLimit int
	// MaxPages — максимум страниц за один проход по курсору.
	MaxPages int
	// RetryBackoff — пауза перед повтором после сбоя.
	RetryBackoff time.Duration
	// OrdersLookback — окно выборки заказов при первичной синхронизации.
	OrdersLookback time.Duration
	// WorkerID — идентификатор воркера для аудита аренды.
	WorkerID string
}

// withDefaults заполняет нулевые поля значениями по умолчанию.
func (c Config) withDefaults() Config {
	if c.Interval <= 0 {
		c.Interval = defaultInterval
	}
	if c.BatchLimit <= 0 {
		c.BatchLimit = defaultBatchLimit
	}
	if c.MaxPages <= 0 {
		c.MaxPages = defaultMaxPages
	}
	if c.RetryBackoff <= 0 {
		c.RetryBackoff = defaultRetryBackoff
	}
	if c.OrdersLookback <= 0 {
		c.OrdersLookback = defaultOrdersLookback
	}
	if c.WorkerID == "" {
		c.WorkerID = "syncer-1"
	}

	return c
}

// Worker — фоновый воркер синхронизации.
type Worker struct {
	db       *pgxpool.Pool
	registry *marketplace.Registry
	accounts *accounts.Service
	cfg      Config
	logger   *slog.Logger
}

// NewWorker создаёт воркер синхронизации.
func NewWorker(
	db *pgxpool.Pool,
	registry *marketplace.Registry,
	accountsService *accounts.Service,
	cfg Config,
	logger *slog.Logger,
) *Worker {
	if logger == nil {
		logger = slog.Default()
	}

	return &Worker{
		db:       db,
		registry: registry,
		accounts: accountsService,
		cfg:      cfg.withDefaults(),
		logger:   logger,
	}
}

// Run запускает цикл синхронизации и блокируется до отмены контекста.
// Первый проход выполняется сразу, чтобы не ждать первый тик.
func (w *Worker) Run(ctx context.Context) error {
	w.logger.InfoContext(ctx, "syncer started",
		slog.Duration("interval", w.cfg.Interval),
		slog.String("worker_id", w.cfg.WorkerID),
	)

	w.runOnce(ctx)

	ticker := time.NewTicker(w.cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			w.logger.InfoContext(ctx, "syncer stopped")
			return nil
		case <-ticker.C:
			w.runOnce(ctx)
		}
	}
}

// RunOnce выполняет один проход синхронизации и возвращает ошибку только при
// сбое инфраструктуры (например, недоступна БД). Ошибки отдельных курсоров
// фиксируются в sync_cursors и не прерывают проход.
//
// Экспортирован, чтобы приложение и тесты могли запускать синхронизацию
// детерминированно, не дожидаясь тика.
func (w *Worker) RunOnce(ctx context.Context) error {
	if err := w.releaseStaleLocks(ctx); err != nil {
		w.logger.ErrorContext(ctx, "failed to release stale locks",
			slog.String("error", err.Error()))
	}

	cursors, err := w.claimDueCursors(ctx)
	if err != nil {
		return fmt.Errorf("syncer: claim due cursors: %w", err)
	}

	if len(cursors) == 0 {
		w.logger.DebugContext(ctx, "no sync cursors are due")

		return nil
	}

	w.logger.InfoContext(ctx, "processing sync cursors", slog.Int("count", len(cursors)))

	for _, cursor := range cursors {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if err := w.processCursor(ctx, cursor); err != nil {
			w.logger.ErrorContext(ctx, "cursor processing failed",
				slog.String("cursor_id", cursor.ID),
				slog.String("entity", string(cursor.Entity)),
				slog.String("error", err.Error()),
			)
		}
	}

	return nil
}

// runOnce — обёртка для фонового цикла: ошибка инфраструктуры логируется,
// но не останавливает воркер, чтобы следующий тик мог отработать успешно.
func (w *Worker) runOnce(ctx context.Context) {
	if err := w.RunOnce(ctx); err != nil {
		w.logger.ErrorContext(ctx, "sync pass failed",
			slog.String("error", err.Error()))
	}
}

// dueCursor — курсор, готовый к обработке, вместе с данными подключения.
type dueCursor struct {
	ID           string
	WorkspaceID  string
	ConnectionID string
	Marketplace  marketplace.Kind
	Entity       string
	Page         int
	Cursor       string
	LastSyncedAt *time.Time
	FailureCount int
}

// claimDueCursors выбирает готовые курсоры и атомарно помечает их как running.
//
// Используется FOR UPDATE SKIP LOCKED: несколько экземпляров приложения могут
// работать параллельно, не забирая одну и ту же задачу дважды.
func (w *Worker) claimDueCursors(ctx context.Context) ([]dueCursor, error) {
	const claimQuery = `
		WITH claimed AS (
			SELECT sc.id
			FROM sync_cursors AS sc
			JOIN marketplace_connections AS mc
			  ON mc.id = sc.connection_id
			 AND mc.deleted_at IS NULL
			 AND mc.status = 'active'
			WHERE sc.status IN ('idle', 'failed')
			  AND (sc.next_sync_at IS NULL OR sc.next_sync_at <= now())
			ORDER BY sc.next_sync_at NULLS FIRST, sc.created_at
			LIMIT 20
			FOR UPDATE OF sc SKIP LOCKED
		)
		UPDATE sync_cursors AS sc
		SET status = 'running',
		    locked_by = $1,
		    locked_until = now() + $2::interval,
		    updated_at = now()
		FROM claimed
		WHERE sc.id = claimed.id
		RETURNING
			sc.id,
			sc.workspace_id,
			sc.connection_id,
			(SELECT mc.marketplace FROM marketplace_connections mc WHERE mc.id = sc.connection_id),
			sc.entity,
			sc.page,
			coalesce(sc.cursor, ''),
			sc.last_synced_at,
			sc.failure_count`

	rows, err := w.db.Query(ctx, claimQuery, w.cfg.WorkerID, lockTimeout.String())
	if err != nil {
		return nil, fmt.Errorf("syncer: claim cursors: %w", err)
	}
	defer rows.Close()

	claimed := make([]dueCursor, 0, 20)
	for rows.Next() {
		var c dueCursor
		if err := rows.Scan(
			&c.ID, &c.WorkspaceID, &c.ConnectionID, &c.Marketplace,
			&c.Entity, &c.Page, &c.Cursor, &c.LastSyncedAt, &c.FailureCount,
		); err != nil {
			return nil, fmt.Errorf("syncer: scan claimed cursor: %w", err)
		}

		claimed = append(claimed, c)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("syncer: iterate claimed cursors: %w", err)
	}

	return claimed, nil
}

// releaseStaleLocks возвращает в очередь курсоры, чья аренда протухла:
// без этого упавший воркер навсегда заблокировал бы синхронизацию.
func (w *Worker) releaseStaleLocks(ctx context.Context) error {
	const query = `
		UPDATE sync_cursors
		SET status = 'idle',
		    locked_by = NULL,
		    locked_until = NULL,
		    updated_at = now()
		WHERE status = 'running'
		  AND locked_until IS NOT NULL
		  AND locked_until < now()`

	tag, err := w.db.Exec(ctx, query)
	if err != nil {
		return fmt.Errorf("syncer: release stale locks: %w", err)
	}

	if tag.RowsAffected() > 0 {
		w.logger.WarnContext(ctx, "released stale cursor locks",
			slog.Int64("count", tag.RowsAffected()))
	}

	return nil
}

// processCursor обрабатывает один курсор: забирает данные у площадки и
// сохраняет их вместе с событиями шины.
func (w *Worker) processCursor(ctx context.Context, cursor dueCursor) error {
	creds, err := w.accounts.Credentials(ctx, cursor.ConnectionID)
	if err != nil {
		w.markFailed(ctx, cursor, fmt.Errorf("load credentials: %w", err))

		return fmt.Errorf("syncer: load credentials: %w", err)
	}

	client, err := w.registry.Create(cursor.Marketplace, creds)
	if err != nil {
		w.markFailed(ctx, cursor, fmt.Errorf("create client: %w", err))

		return fmt.Errorf("syncer: create client: %w", err)
	}

	// Таймаут на один проход по курсору, чтобы зависший запрос не держал аренду.
	processCtx, cancel := context.WithTimeout(ctx, lockTimeout-time.Minute)
	defer cancel()

	switch cursor.Entity {
	case "orders":
		err = w.syncOrders(processCtx, client, cursor)
	case "stocks":
		err = w.syncStocks(processCtx, client, cursor)
	case "products", "warehouses":
		// Эти сущности появятся отдельными итерациями; курсор переводится
		// в idle, чтобы не занимать очередь и не считаться сбоем.
		w.logger.WarnContext(ctx, "entity sync is not implemented yet, skipping",
			slog.String("entity", cursor.Entity))

		return w.markSkipped(ctx, cursor)
	default:
		err = fmt.Errorf("unknown sync entity %q", cursor.Entity)
	}

	if err != nil {
		w.markFailed(ctx, cursor, err)

		return err
	}

	return nil
}

// syncOrders забирает заказы постранично и сохраняет их транзакционно.
func (w *Worker) syncOrders(ctx context.Context, client marketplace.Client, cursor dueCursor) error {
	now := time.Now().UTC()

	since := now.Add(-w.cfg.OrdersLookback)
	if cursor.LastSyncedAt != nil {
		// Небольшой перехлёст защищает от потери заказов, попавших в API
		// с задержкой индексации.
		since = cursor.LastSyncedAt.Add(-5 * time.Minute)
	}

	// Курсор площадки непрозрачен и сохраняется между проходами в sync_cursors.cursor.
	// Клиент создаётся заново на каждый проход, поэтому состояние пагинации
	// обязано жить в БД, а не в памяти клиента.
	nextCursor := cursor.Cursor
	offset := cursor.Page
	if offset < 0 {
		offset = 0
	}

	totalProcessed := 0

	for page := 0; page < w.cfg.MaxPages; page++ {
		response, err := client.FetchOrders(ctx, marketplace.OrdersRequest{
			Since:  since,
			To:     now,
			Offset: offset,
			Cursor: nextCursor,
			Limit:  w.cfg.BatchLimit,
		})
		if err != nil {
			return fmt.Errorf("fetch orders (cursor=%q, offset=%d): %w", nextCursor, offset, err)
		}

		if len(response.Orders) > 0 {
			saved, err := w.persistOrders(ctx, cursor, client.Kind(), response.Orders)
			if err != nil {
				return err
			}
			totalProcessed += saved
		}

		// Пустая страница или отсутствие следующей означают завершение прохода:
		// курсор сбрасывается, чтобы следующий проход начал выборку заново.
		if !response.HasMore || len(response.Orders) == 0 {
			return w.markSucceeded(ctx, cursor, "", 0, totalProcessed, now)
		}

		// Продолжение следует за той навигацией, которую использует площадка.
		if response.NextCursor != "" {
			nextCursor = response.NextCursor
		}
		offset = response.NextOffset
	}

	// Достигнут предохранитель по числу страниц. Прогресс СОХРАНЯЕТСЯ
	// (курсор и offset), чтобы следующий тик продолжил с этого места,
	// а не начинал выборку заново — иначе большие выгрузки не завершатся никогда.
	w.logger.WarnContext(ctx, "reached max pages per run, will continue next tick",
		slog.String("cursor_id", cursor.ID),
		slog.String("next_cursor", nextCursor),
		slog.Int("offset", offset),
	)

	return w.markSucceeded(ctx, cursor, nextCursor, offset, totalProcessed, now)
}

// syncStocks забирает остатки постранично по курсору и сохраняет их.
func (w *Worker) syncStocks(ctx context.Context, client marketplace.Client, cursor dueCursor) error {
	now := time.Now().UTC()
	nextCursor := cursor.Cursor
	totalProcessed := 0

	for page := 0; page < w.cfg.MaxPages; page++ {
		response, err := client.FetchStocks(ctx, marketplace.StocksRequest{
			Cursor: nextCursor,
			Limit:  w.cfg.BatchLimit,
		})
		if err != nil {
			return fmt.Errorf("fetch stocks (cursor=%q): %w", nextCursor, err)
		}

		if len(response.Stocks) > 0 {
			saved, err := w.persistStocks(ctx, cursor, client.Kind(), response.Stocks)
			if err != nil {
				return err
			}
			totalProcessed += saved
		}

		if !response.HasMore || response.NextCursor == "" {
			// Синхронизация завершена: курсор сбрасывается.
			return w.markSucceeded(ctx, cursor, "", 0, totalProcessed, now)
		}

		nextCursor = response.NextCursor
	}

	w.logger.WarnContext(ctx, "reached max pages per run, will continue next tick",
		slog.String("cursor_id", cursor.ID),
	)

	return w.markSucceeded(ctx, cursor, nextCursor, 0, totalProcessed, now)
}

// persistOrders сохраняет заказы, позиции и события order.created в одной
// транзакции. Возвращает количество новых заказов.
//
// Идемпотентность: вставка идёт через ON CONFLICT (connection_id, external_id)
// DO UPDATE, поэтому повторный проход не создаёт дубликатов. Событие
// order.created публикуется ТОЛЬКО для действительно новых заказов — иначе при
// каждом проходе плагины получали бы уведомления о старых заказах.
func (w *Worker) persistOrders(
	ctx context.Context,
	cursor dueCursor,
	kind marketplace.Kind,
	orders []marketplace.Order,
) (int, error) {
	tx, err := w.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("syncer: begin orders transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			w.logger.ErrorContext(ctx, "failed to rollback orders transaction",
				slog.String("error", rollbackErr.Error()))
		}
	}()

	newOrders := 0

	for _, order := range orders {
		if order.ExternalID == "" {
			w.logger.WarnContext(ctx, "skipping order without external id",
				slog.String("connection_id", cursor.ConnectionID))

			continue
		}

		rawData := order.RawData
		if len(rawData) == 0 {
			rawData = json.RawMessage(`{}`)
		}

		currency := order.Currency
		if currency == "" {
			currency = "RUB"
		}

		// xmax = 0 отличает вставленную строку от обновлённой: это надёжный
		// способ понять, что заказ действительно новый.
		const upsertOrder = `
			INSERT INTO orders (
				workspace_id, connection_id, marketplace, external_id, external_number,
				status, customer_name, total_amount, currency, delivery_address,
				placed_at, raw_data, raw_fetched_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, now())
			ON CONFLICT (connection_id, external_id) DO UPDATE SET
				status           = EXCLUDED.status,
				external_number  = EXCLUDED.external_number,
				customer_name    = EXCLUDED.customer_name,
				total_amount     = EXCLUDED.total_amount,
				currency         = EXCLUDED.currency,
				delivery_address = EXCLUDED.delivery_address,
				placed_at        = EXCLUDED.placed_at,
				raw_data         = EXCLUDED.raw_data,
				raw_fetched_at   = now(),
				updated_at       = now()
			RETURNING id, (xmax = 0) AS inserted`

		var (
			orderID  string
			inserted bool
		)

		err := tx.QueryRow(ctx, upsertOrder,
			cursor.WorkspaceID, cursor.ConnectionID, kind, order.ExternalID,
			nullableText(order.ExternalNumber), order.Status, nullableText(order.CustomerName),
			order.TotalAmount, currency, nullableText(order.DeliveryAddress),
			order.PlacedAt, rawData,
		).Scan(&orderID, &inserted)
		if err != nil {
			return 0, fmt.Errorf("syncer: upsert order %s: %w", order.ExternalID, err)
		}

		for index, item := range order.Items {
			itemCurrency := item.Currency
			if itemCurrency == "" {
				itemCurrency = currency
			}

			itemRaw := item.RawData
			if len(itemRaw) == 0 {
				itemRaw = json.RawMessage(`{}`)
			}

			// external_item_id может отсутствовать в API. Тогда ключом
			// уникальности служит синтетическое значение order_id + индекс.
			externalItemID := item.ExternalItemID
			if externalItemID == "" {
				externalItemID = fmt.Sprintf("%s:%d", order.ExternalID, index)
			}

			const upsertItem = `
				INSERT INTO order_items (
					workspace_id, order_id, external_item_id, sku, name,
					quantity, unit_price, total_price, currency, raw_data
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
				ON CONFLICT (order_id, external_item_id) DO UPDATE SET
					sku         = EXCLUDED.sku,
					name        = EXCLUDED.name,
					quantity    = EXCLUDED.quantity,
					unit_price  = EXCLUDED.unit_price,
					total_price = EXCLUDED.total_price,
					currency    = EXCLUDED.currency,
					raw_data    = EXCLUDED.raw_data,
					updated_at  = now()`

			if _, err := tx.Exec(ctx, upsertItem,
				cursor.WorkspaceID, orderID, externalItemID, nullableText(item.SKU), item.Name,
				max(item.Quantity, 1), item.UnitPrice, item.TotalPrice, itemCurrency, itemRaw,
			); err != nil {
				return 0, fmt.Errorf("syncer: upsert order item %s: %w", externalItemID, err)
			}
		}

		if !inserted {
			continue
		}

		newOrders++

		payload, err := json.Marshal(map[string]any{
			"order_id":      orderID,
			"external_id":   order.ExternalID,
			"status":        order.Status,
			"total_amount":  order.TotalAmount,
			"currency":      currency,
			"items_count":   len(order.Items),
			"connection_id": cursor.ConnectionID,
			"marketplace":   kind,
		})
		if err != nil {
			return 0, fmt.Errorf("syncer: marshal order.created payload: %w", err)
		}

		if err := insertEvent(ctx, tx, cursor.WorkspaceID, EventOrderCreated, "order", orderID, payload); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("syncer: commit orders transaction: %w", err)
	}

	return newOrders, nil
}

// persistStocks сохраняет остатки и события stock.changed в одной транзакции.
// Возвращает количество изменившихся остатков.
func (w *Worker) persistStocks(
	ctx context.Context,
	cursor dueCursor,
	kind marketplace.Kind,
	stocks []marketplace.Stock,
) (int, error) {
	tx, err := w.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("syncer: begin stocks transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			w.logger.ErrorContext(ctx, "failed to rollback stocks transaction",
				slog.String("error", rollbackErr.Error()))
		}
	}()

	changed := 0

	for _, stock := range stocks {
		if stock.ExternalProductID == "" {
			continue
		}

		rawData := stock.RawData
		if len(rawData) == 0 {
			rawData = json.RawMessage(`{}`)
		}

		syncedAt := stock.SyncedAt
		if syncedAt.IsZero() {
			syncedAt = time.Now().UTC()
		}

		warehouseID, err := w.ensureWarehouse(ctx, tx, cursor, kind, stock)
		if err != nil {
			return 0, err
		}

		marketplaceProductID, err := w.ensureMarketplaceProduct(ctx, tx, cursor, kind, stock)
		if err != nil {
			return 0, err
		}

		available := stock.Available
		if available < 0 {
			available = 0
		}

		// Предыдущие значения читаются ДО upsert: иначе сравнение шло бы
		// с только что записанными значениями и stock.changed не публиковался бы
		// при реальных изменениях остатка.
		previousQuantity, previousAvailable, existed, err := loadPreviousStock(
			ctx, tx, cursor.WorkspaceID, warehouseID, marketplaceProductID,
		)
		if err != nil {
			return 0, err
		}

		const upsertStock = `
			INSERT INTO stocks (
				workspace_id, warehouse_id, marketplace_product_id, marketplace,
				quantity, reserved, available, raw_data, synced_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (warehouse_id, marketplace_product_id) DO UPDATE SET
				quantity   = EXCLUDED.quantity,
				reserved   = EXCLUDED.reserved,
				available  = EXCLUDED.available,
				raw_data   = EXCLUDED.raw_data,
				synced_at  = EXCLUDED.synced_at,
				updated_at = now()
			RETURNING id`

		var stockID string
		if err := tx.QueryRow(ctx, upsertStock,
			cursor.WorkspaceID, warehouseID, marketplaceProductID, kind,
			max(stock.Quantity, 0), max(stock.Reserved, 0), available, rawData, syncedAt,
		).Scan(&stockID); err != nil {
			return 0, fmt.Errorf("syncer: upsert stock for product %s: %w", stock.ExternalProductID, err)
		}

		// Событие публикуется при появлении остатка и при каждом изменении
		// значений; неизменившиеся повторы не порождают шум в шине.
		isChanged := !existed ||
			previousQuantity != max(stock.Quantity, 0) ||
			previousAvailable != available
		if !isChanged {
			continue
		}

		changed++

		payload, err := json.Marshal(map[string]any{
			"stock_id":               stockID,
			"marketplace_product_id": marketplaceProductID,
			"warehouse_id":           warehouseID,
			"external_product_id":    stock.ExternalProductID,
			"sku":                    stock.SKU,
			"quantity":               stock.Quantity,
			"reserved":               stock.Reserved,
			"available":              available,
			"previous_quantity":      previousQuantity,
			"previous_available":     previousAvailable,
			"connection_id":          cursor.ConnectionID,
			"marketplace":            kind,
		})
		if err != nil {
			return 0, fmt.Errorf("syncer: marshal stock.changed payload: %w", err)
		}

		if err := insertEvent(ctx, tx, cursor.WorkspaceID, EventStockChanged, "stock", stockID, payload); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("syncer: commit stocks transaction: %w", err)
	}

	return changed, nil
}

// ensureWarehouse возвращает id склада, создавая его при необходимости.
func (w *Worker) ensureWarehouse(
	ctx context.Context,
	tx pgx.Tx,
	cursor dueCursor,
	kind marketplace.Kind,
	stock marketplace.Stock,
) (string, error) {
	externalID := stock.ExternalWarehouseID
	if externalID == "" {
		// Агрегированные остатки приходят без склада: используем канонический
		// идентификатор, чтобы строка всё равно была уникальной и осмысленной.
		externalID = "aggregate"
	}

	const upsertWarehouse = `
		INSERT INTO warehouses (
			workspace_id, connection_id, marketplace, external_id, name, raw_data
		)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (connection_id, external_id) DO UPDATE SET
			name       = EXCLUDED.name,
			updated_at = now()
		RETURNING id`

	var warehouseID string
	if err := tx.QueryRow(ctx, upsertWarehouse,
		cursor.WorkspaceID, cursor.ConnectionID, kind, externalID,
		fmt.Sprintf("Warehouse %s", externalID), stock.RawData,
	).Scan(&warehouseID); err != nil {
		return "", fmt.Errorf("syncer: upsert warehouse %s: %w", externalID, err)
	}

	return warehouseID, nil
}

// ensureMarketplaceProduct возвращает id товара площадки, создавая при
// необходимости мастер-товар в products (якорь для будущих плагинов).
func (w *Worker) ensureMarketplaceProduct(
	ctx context.Context,
	tx pgx.Tx,
	cursor dueCursor,
	kind marketplace.Kind,
	stock marketplace.Stock,
) (string, error) {
	// Артикул продавца — ключ мастер-товара. Если площадка его не отдала,
	// используем идентификатор товара площадки, чтобы не терять связь.
	sku := stock.SKU
	if sku == "" {
		sku = stock.ExternalProductID
	}

	productName := stock.ProductName
	if productName == "" {
		productName = sku
	}

	var productID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO products (workspace_id, sku, name)
		VALUES ($1, $2, $3)
		ON CONFLICT (workspace_id, sku) DO UPDATE SET
			updated_at = now()
		RETURNING id`,
		cursor.WorkspaceID, sku, productName,
	).Scan(&productID); err != nil {
		return "", fmt.Errorf("syncer: upsert product %s: %w", sku, err)
	}

	const upsertMarketplaceProduct = `
		INSERT INTO marketplace_products (
			workspace_id, product_id, connection_id, marketplace, external_id, external_sku, raw_data, raw_fetched_at
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, now())
		ON CONFLICT (connection_id, external_id) DO UPDATE SET
			external_sku   = EXCLUDED.external_sku,
			raw_data       = EXCLUDED.raw_data,
			raw_fetched_at = now(),
			updated_at     = now()
		RETURNING id`

	var marketplaceProductID string
	if err := tx.QueryRow(ctx, upsertMarketplaceProduct,
		cursor.WorkspaceID, productID, cursor.ConnectionID, kind,
		stock.ExternalProductID, nullableText(sku), stock.RawData,
	).Scan(&marketplaceProductID); err != nil {
		return "", fmt.Errorf("syncer: upsert marketplace product %s: %w", stock.ExternalProductID, err)
	}

	return marketplaceProductID, nil
}

// loadPreviousStock читает текущие (до обновления) значения остатка по паре
// (склад, товар площадки). Если строки ещё нет, возвращает existed = false.
func loadPreviousStock(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID, warehouseID, marketplaceProductID string,
) (int, int, bool, error) {
	var (
		quantity  int
		available int
	)
	err := tx.QueryRow(ctx, `
		SELECT quantity, available
		FROM stocks
		WHERE workspace_id = $1
		  AND warehouse_id = $2
		  AND marketplace_product_id = $3`,
		workspaceID, warehouseID, marketplaceProductID,
	).Scan(&quantity, &available)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("syncer: load previous stock: %w", err)
	}

	return quantity, available, true, nil
}

// insertEvent добавляет событие в шину domain_events в рамках текущей транзакции.
// Именно транзакционность гарантирует, что событие не потеряется при сбое.
func insertEvent(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID, eventType, aggregateType, aggregateID string,
	payload []byte,
) error {
	const query = `
		INSERT INTO domain_events (workspace_id, event_type, aggregate_type, aggregate_id, payload)
		VALUES ($1, $2, $3, $4, $5)`

	if _, err := tx.Exec(ctx, query,
		workspaceID, eventType, aggregateType, aggregateID, payload,
	); err != nil {
		return fmt.Errorf("syncer: insert %s event: %w", eventType, err)
	}

	return nil
}

// markSucceeded фиксирует успешное завершение прохода по курсору.
func (w *Worker) markSucceeded(
	ctx context.Context,
	cursor dueCursor,
	nextCursor string,
	nextPage int,
	itemsProcessed int,
	syncedAt time.Time,
) error {
	const query = `
		UPDATE sync_cursors
		SET status          = 'idle',
		    cursor          = $2,
		    page            = $3,
		    last_synced_at  = $4,
		    last_error      = NULL,
		    failure_count   = 0,
		    items_processed = items_processed + $5,
		    next_sync_at    = now() + $6::interval,
		    locked_by       = NULL,
		    locked_until    = NULL,
		    updated_at      = now()
		WHERE id = $1`

	var nextCursorValue *string
	if nextCursor != "" {
		nextCursorValue = &nextCursor
	}

	nextSync := w.cfg.Interval
	if itemsProcessed > 0 {
		w.logger.InfoContext(ctx, "cursor synced",
			slog.String("cursor_id", cursor.ID),
			slog.String("entity", cursor.Entity),
			slog.Int("items", itemsProcessed),
		)
	}

	if _, err := w.db.Exec(ctx, query,
		cursor.ID, nextCursorValue, max(nextPage, 0), syncedAt, itemsProcessed, nextSync.String(),
	); err != nil {
		return fmt.Errorf("syncer: mark cursor %s succeeded: %w", cursor.ID, err)
	}

	return nil
}

// markSkipped возвращает курсор в очередь, не считая это сбоем.
func (w *Worker) markSkipped(ctx context.Context, cursor dueCursor) error {
	const query = `
		UPDATE sync_cursors
		SET status       = 'idle',
		    next_sync_at = now() + $2::interval,
		    locked_by    = NULL,
		    locked_until = NULL,
		    updated_at   = now()
		WHERE id = $1`

	if _, err := w.db.Exec(ctx, query, cursor.ID, w.cfg.Interval.String()); err != nil {
		return fmt.Errorf("syncer: mark cursor %s skipped: %w", cursor.ID, err)
	}

	return nil
}

// markFailed фиксирует сбой: сохраняет текст ошибки, увеличивает счётчик
// неудач и планирует повтор с экспоненциальной задержкой.
func (w *Worker) markFailed(ctx context.Context, cursor dueCursor, cause error) {
	message := cause.Error()
	if len(message) > maxErrorLength {
		message = message[:maxErrorLength]
	}

	// Экспоненциальная задержка с ограничением сверху (5 мин, 10, 20, 40...).
	backoff := w.cfg.RetryBackoff * time.Duration(1<<min(cursor.FailureCount, 3))

	const query = `
		UPDATE sync_cursors
		SET status        = 'failed',
		    last_error    = $2,
		    failure_count = failure_count + 1,
		    next_sync_at  = now() + $3::interval,
		    locked_by     = NULL,
		    locked_until  = NULL,
		    updated_at    = now()
		WHERE id = $1`

	if _, err := w.db.Exec(ctx, query, cursor.ID, message, backoff.String()); err != nil {
		w.logger.ErrorContext(ctx, "failed to record cursor error",
			slog.String("cursor_id", cursor.ID),
			slog.String("error", err.Error()),
		)
	}

	w.logger.WarnContext(ctx, "cursor marked as failed",
		slog.String("cursor_id", cursor.ID),
		slog.String("entity", cursor.Entity),
		slog.String("cause", message),
		slog.Duration("retry_in", backoff),
	)
}

// nullableText превращает пустую строку в NULL: схема различает «не пришло
// от площадки» и «пришла пустая строка».
func nullableText(value string) *string {
	if value == "" {
		return nil
	}

	return &value
}
