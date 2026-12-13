// Package dispatcher реализует диспетчер событий ядра: фоновый воркер, который
// вычитывает события из шины domain_events и доставляет их плагинам.
//
// Ключевые свойства (SPEC.md, раздел 3.3):
//   - конкурентная безопасность: события захватываются через FOR UPDATE
//     SKIP LOCKED, поэтому несколько экземпляров приложения не мешают друг другу;
//   - идемпотентность: перед вызовом обработчика делается попытка занять строку
//     в plugin_executions по ключу (workspace, plugin, event); уже успешно
//     обработанное событие повторно не доставляется;
//   - изоляция: пакет не знает о конкретных плагинах и работает только с
//     контрактом core.Plugin, полученным из реестра.
package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core"
)

// Настройки по умолчанию.
const (
	// defaultInterval — период опроса новых событий.
	defaultInterval = 2 * time.Second
	// defaultBatchSize — сколько событий забирать за один проход.
	defaultBatchSize = 50
	// defaultLockTimeout — на сколько воркер «арендует» событие.
	defaultLockTimeout = 5 * time.Minute
	// defaultStaleExecution — через какое время незавершённое выполнение
	// плагина считается зависшим и может быть перезапущено.
	defaultStaleExecution = 10 * time.Minute
	// defaultRetryBackoff — базовая пауза перед повтором события.
	defaultRetryBackoff = 30 * time.Second
	// maxErrorLength — ограничение текста ошибки для колонок *_error.
	maxErrorLength = 2000
)

// Config — настройки диспетчера.
type Config struct {
	// Interval — период опроса событий.
	Interval time.Duration
	// BatchSize — размер пачки событий за один проход.
	BatchSize int
	// LockTimeout — время аренды события.
	LockTimeout time.Duration
	// StaleExecution — порог «зависшего» выполнения плагина.
	StaleExecution time.Duration
	// RetryBackoff — базовая пауза перед повтором после сбоя.
	RetryBackoff time.Duration
	// WorkerID — идентификатор воркера для аудита аренды.
	WorkerID string
}

// withDefaults заполняет нулевые поля значениями по умолчанию.
func (c Config) withDefaults() Config {
	if c.Interval <= 0 {
		c.Interval = defaultInterval
	}
	if c.BatchSize <= 0 {
		c.BatchSize = defaultBatchSize
	}
	if c.LockTimeout <= 0 {
		c.LockTimeout = defaultLockTimeout
	}
	if c.StaleExecution <= 0 {
		c.StaleExecution = defaultStaleExecution
	}
	if c.RetryBackoff <= 0 {
		c.RetryBackoff = defaultRetryBackoff
	}
	if c.WorkerID == "" {
		c.WorkerID = "dispatcher-1"
	}

	return c
}

// Dispatcher доставляет события из domain_events активным плагинам.
type Dispatcher struct {
	db       *pgxpool.Pool
	registry *core.Registry
	cfg      Config
	logger   *slog.Logger

	// initMu защищает initialized и гарантирует, что Init плагина вызывается
	// не более одного раза на рабочее пространство, даже при параллельной
	// доставке событий из нескольких горутин.
	initMu      sync.Mutex
	initialized map[string]struct{}
}

// New создаёт диспетчер событий.
func New(db *pgxpool.Pool, registry *core.Registry, cfg Config, logger *slog.Logger) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}

	return &Dispatcher{
		db:          db,
		registry:    registry,
		cfg:         cfg.withDefaults(),
		logger:      logger,
		initialized: make(map[string]struct{}),
	}
}

// Run запускает цикл диспетчеризации и блокируется до отмены контекста.
func (d *Dispatcher) Run(ctx context.Context) error {
	d.logger.InfoContext(ctx, "event dispatcher started",
		slog.Duration("interval", d.cfg.Interval),
		slog.Int("batch_size", d.cfg.BatchSize),
		slog.String("worker_id", d.cfg.WorkerID),
	)

	ticker := time.NewTicker(d.cfg.Interval)
	defer ticker.Stop()

	for {
		if err := d.RunOnce(ctx); err != nil {
			d.logger.ErrorContext(ctx, "dispatch pass failed", slog.String("error", err.Error()))
		}

		select {
		case <-ctx.Done():
			d.logger.InfoContext(ctx, "event dispatcher stopped")

			return nil
		case <-ticker.C:
		}
	}
}

// RunOnce выполняет один проход: освобождает протухшие аренды, забирает пачку
// событий и доставляет каждое подписанным плагинам.
//
// Экспортирован, чтобы приложение и тесты могли запускать диспетчеризацию
// детерминированно, не дожидаясь тика.
func (d *Dispatcher) RunOnce(ctx context.Context) error {
	if err := d.releaseStaleLocks(ctx); err != nil {
		d.logger.ErrorContext(ctx, "failed to release stale event locks",
			slog.String("error", err.Error()))
	}

	events, err := d.claimEvents(ctx)
	if err != nil {
		return fmt.Errorf("dispatcher: claim events: %w", err)
	}

	if len(events) == 0 {
		return nil
	}

	for _, event := range events {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if err := d.dispatchEvent(ctx, event); err != nil {
			d.logger.ErrorContext(ctx, "event dispatch failed",
				slog.String("event_id", event.ID),
				slog.String("event_type", event.Type),
				slog.String("error", err.Error()),
			)
		}
	}

	return nil
}

// claimEvents атомарно захватывает пачку готовых событий.
//
// FOR UPDATE SKIP LOCKED гарантирует, что два воркера не возьмут одно событие:
// занятые строки пропускаются, а не блокируют выборку.
func (d *Dispatcher) claimEvents(ctx context.Context) ([]core.Event, error) {
	const query = `
		WITH claimed AS (
			SELECT id
			FROM domain_events
			WHERE status IN ('pending', 'failed')
			  AND available_at <= now()
			ORDER BY available_at, created_at
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE domain_events AS de
		SET status       = 'processing',
		    locked_by    = $2,
		    locked_until = now() + $3::interval,
		    updated_at   = now()
		FROM claimed
		WHERE de.id = claimed.id
		RETURNING
			de.id,
			de.workspace_id,
			de.event_type,
			de.aggregate_type,
			coalesce(de.aggregate_id::text, ''),
			de.payload,
			de.attempts,
			de.max_attempts`

	rows, err := d.db.Query(ctx, query,
		d.cfg.BatchSize, d.cfg.WorkerID, d.cfg.LockTimeout.String())
	if err != nil {
		return nil, fmt.Errorf("dispatcher: claim events: %w", err)
	}
	defer rows.Close()

	events := make([]core.Event, 0, d.cfg.BatchSize)

	for rows.Next() {
		var (
			event   core.Event
			payload []byte
			attempt int
			// maxAttempts читается, чтобы не менять форму запроса, но решение
			// о переводи в dead принимается в markEventFailed по данным БД.
			maxAttempts int
		)

		if err := rows.Scan(
			&event.ID,
			&event.WorkspaceID,
			&event.Type,
			&event.AggregateType,
			&event.AggregateID,
			&payload,
			&attempt,
			&maxAttempts,
		); err != nil {
			return nil, fmt.Errorf("dispatcher: scan claimed event: %w", err)
		}

		event.Payload = payload
		// Attempt — номер текущей попытки обработки (1-based).
		event.Attempt = attempt + 1

		events = append(events, event)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dispatcher: iterate claimed events: %w", err)
	}

	return events, nil
}

// releaseStaleLocks возвращает в очередь события, чья аренда протухла.
func (d *Dispatcher) releaseStaleLocks(ctx context.Context) error {
	const query = `
		UPDATE domain_events
		SET status       = 'pending',
		    locked_by    = NULL,
		    locked_until = NULL,
		    updated_at   = now()
		WHERE status = 'processing'
		  AND locked_until IS NOT NULL
		  AND locked_until < now()`

	tag, err := d.db.Exec(ctx, query)
	if err != nil {
		return fmt.Errorf("dispatcher: release stale locks: %w", err)
	}

	if tag.RowsAffected() > 0 {
		d.logger.WarnContext(ctx, "released stale event locks",
			slog.Int64("count", tag.RowsAffected()))
	}

	return nil
}

// activePluginRow — активированный для рабочего пространства плагин.
type activePluginRow struct {
	pluginID string
	code     string
	config   []byte
}

// dispatchEvent доставляет событие всем подписанным активным плагинам.
//
// Ошибка отдельного плагина не мешает доставке остальным: каждый плагин
// фиксирует свой результат в plugin_executions независимо.
func (d *Dispatcher) dispatchEvent(ctx context.Context, event core.Event) error {
	plugins, err := d.activePlugins(ctx, event.WorkspaceID)
	if err != nil {
		d.markEventFailed(ctx, event, err)

		return err
	}

	if len(plugins) == 0 {
		// Подписчиков нет — событие всё равно считается обработанным,
		// иначе оно вечно висело бы в очереди.
		return d.markEventProcessed(ctx, event, 0)
	}

	delivered := 0
	var firstErr error

	for _, row := range plugins {
		implementation, ok := d.registry.Get(row.code)
		if !ok {
			// Плагин активирован в БД, но отсутствует в этом бинарнике.
			d.logger.WarnContext(ctx, "active plugin is not registered in binary, skipping",
				slog.String("plugin_code", row.code),
				slog.String("workspace_id", event.WorkspaceID),
			)

			continue
		}

		handler := handlerFor(implementation, event.Type)
		if handler == nil {
			// Плагин активен, но не подписан на этот тип события.
			continue
		}

		// Обработчику нужны зависимости (логгер, пул БД), поэтому перед первым
		// использованием плагин инициализируется для этого рабочего пространства.
		if err := d.ensureInitialized(ctx, implementation, event.WorkspaceID); err != nil {
			if firstErr == nil {
				firstErr = err
			}

			continue
		}

		if err := d.executeHandler(ctx, event, row, handler); err != nil {
			if firstErr == nil {
				firstErr = err
			}

			continue
		}

		delivered++
	}

	if firstErr != nil {
		d.markEventFailed(ctx, event, firstErr)

		return firstErr
	}

	return d.markEventProcessed(ctx, event, delivered)
}

// ensureInitialized однократно инициализирует плагин для рабочего пространства.
//
// Диспетчер — единственный владелец жизненного цикла обработки событий, поэтому
// именно он передаёт плагину зависимости. Плагин может быть активирован уже
// после старта приложения, поэтому инициализация выполняется лениво, при первом
// событии для этого рабочего пространства.
func (d *Dispatcher) ensureInitialized(
	ctx context.Context,
	plugin core.Plugin,
	workspaceID string,
) error {
	key := plugin.Code() + ":" + workspaceID

	d.initMu.Lock()
	if _, done := d.initialized[key]; done {
		d.initMu.Unlock()

		return nil
	}
	// Блокировка удерживается во время Init: это гарантирует, что при
	// одновременной доставке событий Init не выполнится дважды.
	defer d.initMu.Unlock()

	deps := core.Dependencies{
		Logger: d.logger.With(
			slog.String("plugin_code", plugin.Code()),
			slog.String("workspace_id", workspaceID),
		),
		DB:          d.db,
		WorkspaceID: workspaceID,
	}

	if err := plugin.Init(ctx, deps); err != nil {
		return fmt.Errorf("dispatcher: initialize plugin %q: %w", plugin.Code(), err)
	}

	d.initialized[key] = struct{}{}

	return nil
}

// activePlugins возвращает плагины, активированные для рабочего пространства,
// вместе с их идентификаторами в каталоге и JSON-конфигурацией.
//
// Результат семантически эквивалентен последовательным вызовам
// Registry.IsActive (учитываются is_enabled и expires_at), но выполняется одним
// запросом: это важно, потому что метод вызывается на каждое событие.
func (d *Dispatcher) activePlugins(ctx context.Context, workspaceID string) ([]activePluginRow, error) {
	const query = `
		SELECT p.id, p.code, wp.config
		FROM workspace_plugins AS wp
		JOIN plugins AS p ON p.id = wp.plugin_id
		WHERE wp.workspace_id = $1
		  AND wp.is_enabled = true
		  AND (wp.expires_at IS NULL OR wp.expires_at > now())
		ORDER BY p.code`

	rows, err := d.db.Query(ctx, query, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("dispatcher: list active plugins: %w", err)
	}
	defer rows.Close()

	plugins := make([]activePluginRow, 0, 4)
	for rows.Next() {
		var row activePluginRow
		if err := rows.Scan(&row.pluginID, &row.code, &row.config); err != nil {
			return nil, fmt.Errorf("dispatcher: scan active plugin: %w", err)
		}

		plugins = append(plugins, row)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dispatcher: iterate active plugins: %w", err)
	}

	return plugins, nil
}

// handlerFor выбирает обработчик плагина, подписанный на указанный тип события.
// Возвращает nil, если подписки нет.
func handlerFor(plugin core.Plugin, eventType string) core.EventHandler {
	for _, subscription := range plugin.Subscriptions() {
		if subscription.Handler == nil {
			continue
		}

		if matchesEventType(subscription.EventType, eventType) {
			return subscription.Handler
		}
	}

	return nil
}

// matchesEventType сравнивает шаблон подписки с типом события.
// Поддерживается точное совпадение и префиксный шаблон со звёздочкой
// (например "order.*" покрывает "order.created").
func matchesEventType(pattern, eventType string) bool {
	if pattern == eventType {
		return true
	}

	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(eventType, prefix)
	}

	return false
}

// executeHandler вызывает обработчик плагина ровно один раз для пары
// (событие, плагин), обеспечивая идемпотентность через plugin_executions.
func (d *Dispatcher) executeHandler(
	ctx context.Context,
	event core.Event,
	row activePluginRow,
	handler core.EventHandler,
) error {
	key := idempotencyKey(event.ID, row.code)

	executionID, shouldRun, err := d.beginExecution(ctx, event, row, key)
	if err != nil {
		return err
	}

	if !shouldRun {
		d.logger.DebugContext(ctx, "event already handled by plugin, skipping",
			slog.String("event_id", event.ID),
			slog.String("plugin_code", row.code),
			slog.String("idempotency_key", key),
		)

		return nil
	}

	startedAt := time.Now()
	handleErr := handler.HandleEvent(ctx, event)
	duration := time.Since(startedAt)

	return d.finishExecution(ctx, executionID, row, event, handleErr, duration)
}

// beginExecution пытается занять право на обработку события плагином.
//
// Возвращает shouldRun = false, если пара (событие, плагин) уже успешно
// обработана или обрабатывается прямо сейчас другим воркером. Именно здесь
// реализована защита от повторной обработки (SPEC.md, раздел 3.3).
func (d *Dispatcher) beginExecution(
	ctx context.Context,
	event core.Event,
	row activePluginRow,
	key string,
) (string, bool, error) {
	input := event.Payload
	if len(input) == 0 {
		input = []byte(`{}`)
	}

	// Первая попытка: вставка строки выполнения. Конфликт означает, что пара
	// (событие, плагин) уже встречалась ранее.
	const insertQuery = `
		INSERT INTO plugin_executions (
			workspace_id, plugin_id, event_id, idempotency_key, status, input, attempt
		)
		VALUES ($1, $2, $3, $4, 'running', $5, 1)
		ON CONFLICT (workspace_id, plugin_id, idempotency_key) DO NOTHING
		RETURNING id`

	var executionID string
	err := d.db.QueryRow(ctx, insertQuery,
		event.WorkspaceID, row.pluginID, event.ID, key, input,
	).Scan(&executionID)

	switch {
	case err == nil:
		return executionID, true, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return "", false, fmt.Errorf("dispatcher: begin plugin execution (%s): %w", key, err)
	}

	// Строка уже есть: смотрим её состояние.
	const selectQuery = `
		SELECT id, status, started_at
		FROM plugin_executions
		WHERE workspace_id = $1 AND plugin_id = $2 AND idempotency_key = $3
		FOR UPDATE`

	var (
		existingID string
		status     string
		startedAt  time.Time
	)
	if err := d.db.QueryRow(ctx, selectQuery,
		event.WorkspaceID, row.pluginID, key,
	).Scan(&existingID, &status, &startedAt); err != nil {
		return "", false, fmt.Errorf("dispatcher: load existing execution (%s): %w", key, err)
	}

	switch status {
	case "succeeded":
		// Главный случай идемпотентности: событие уже обработано этим плагином.
		return existingID, false, nil

	case "skipped":
		// Неустранимая ошибка конфигурации: повтор бессмыслен, поэтому
		// выполнение не перезапускается.
		return existingID, false, nil

	case "running":
		// Если выполнение не зависло, его ведёт другой воркер.
		if time.Since(startedAt) < d.cfg.StaleExecution {
			return existingID, false, nil
		}

		// Зависшее выполнение перезапускаем (например, процесс был убит).
		const restartStale = `
			UPDATE plugin_executions
			SET status        = 'running',
			    attempt       = attempt + 1,
			    error_message = NULL,
			    started_at    = now(),
			    finished_at   = NULL,
			    updated_at    = now()
			WHERE id = $1 AND status = 'running'
			RETURNING id`

		var claimed string
		err := d.db.QueryRow(ctx, restartStale, existingID).Scan(&claimed)
		if errors.Is(err, pgx.ErrNoRows) {
			// Кто-то успел раньше — уступаем.
			return existingID, false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("dispatcher: restart stale execution (%s): %w", key, err)
		}

		d.logger.WarnContext(ctx, "restarting stale plugin execution",
			slog.String("execution_id", claimed),
			slog.String("plugin_code", row.code))

		return claimed, true, nil

	case "failed":
		// Устранимый сбой — повторяем обработку, увеличивая номер попытки.
		const retryQuery = `
			UPDATE plugin_executions
			SET status        = 'running',
			    attempt       = attempt + 1,
			    error_message = NULL,
			    started_at    = now(),
			    finished_at   = NULL,
			    updated_at    = now()
			WHERE id = $1 AND status = 'failed'
			RETURNING id`

		var claimed string
		err := d.db.QueryRow(ctx, retryQuery, existingID).Scan(&claimed)
		if errors.Is(err, pgx.ErrNoRows) {
			return existingID, false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("dispatcher: retry execution (%s): %w", key, err)
		}

		return claimed, true, nil

	default:
		// Неизвестный статус: безопаснее не выполнять обработчик повторно.
		d.logger.WarnContext(ctx, "plugin execution has unexpected status, skipping",
			slog.String("execution_id", existingID),
			slog.String("status", status))

		return existingID, false, nil
	}
}

// finishExecution фиксирует результат выполнения плагина.
func (d *Dispatcher) finishExecution(
	ctx context.Context,
	executionID string,
	row activePluginRow,
	event core.Event,
	handleErr error,
	duration time.Duration,
) error {
	durationMs := int(duration.Milliseconds())

	if handleErr == nil {
		const successQuery = `
			UPDATE plugin_executions
			SET status        = 'succeeded',
			    duration_ms   = $2,
			    error_message = NULL,
			    finished_at   = now(),
			    updated_at    = now()
			WHERE id = $1`

		if _, err := d.db.Exec(ctx, successQuery, executionID, durationMs); err != nil {
			return fmt.Errorf("dispatcher: mark execution succeeded: %w", err)
		}

		return nil
	}

	message := truncate(handleErr.Error(), maxErrorLength)

	// Неустранимые ошибки (например, неверная конфигурация) не имеют смысла
	// для повтора, поэтому выполнение помечается skipped и событие не
	// переводится в failed.
	status := "failed"
	if core.IsPermanent(handleErr) {
		status = "skipped"
	}

	const failureQuery = `
		UPDATE plugin_executions
		SET status        = $2,
		    duration_ms   = $3,
		    error_message = $4,
		    finished_at   = now(),
		    updated_at    = now()
		WHERE id = $1`

	if _, err := d.db.Exec(ctx, failureQuery, executionID, status, durationMs, message); err != nil {
		return fmt.Errorf("dispatcher: mark execution failed: %w", err)
	}

	d.logger.WarnContext(ctx, "plugin handler failed",
		slog.String("plugin_code", row.code),
		slog.String("event_id", event.ID),
		slog.String("event_type", event.Type),
		slog.String("execution_status", status),
		slog.Bool("permanent", core.IsPermanent(handleErr)),
		slog.String("error", message),
	)

	if core.IsPermanent(handleErr) {
		// Ошибка конфигурации: событие считается обработанным, чтобы не
		// блокировать очередь бессмысленными повторами.
		return nil
	}

	return fmt.Errorf("plugin %s: %w", row.code, handleErr)
}

// markEventProcessed переводит событие в processed.
func (d *Dispatcher) markEventProcessed(ctx context.Context, event core.Event, delivered int) error {
	const query = `
		UPDATE domain_events
		SET status       = 'processed',
		    processed_at = now(),
		    locked_by    = NULL,
		    locked_until = NULL,
		    last_error   = NULL,
		    updated_at   = now()
		WHERE id = $1`

	if _, err := d.db.Exec(ctx, query, event.ID); err != nil {
		return fmt.Errorf("dispatcher: mark event processed: %w", err)
	}

	d.logger.InfoContext(ctx, "event dispatched",
		slog.String("event_id", event.ID),
		slog.String("event_type", event.Type),
		slog.String("workspace_id", event.WorkspaceID),
		slog.Int("delivered", delivered),
	)

	return nil
}

// markEventFailed увеличивает счётчик попыток события и планирует повтор.
// После исчерпания max_attempts событие помечается dead (DLQ).
func (d *Dispatcher) markEventFailed(ctx context.Context, event core.Event, cause error) {
	message := truncate(cause.Error(), maxErrorLength)

	// Экспоненциальная задержка с ограничением сверху.
	backoff := d.cfg.RetryBackoff * time.Duration(1<<min(event.Attempt-1, 3))

	const query = `
		UPDATE domain_events
		SET attempts     = attempts + 1,
		    status       = CASE
		                       WHEN attempts + 1 >= max_attempts THEN 'dead'::domain_event_status
		                       ELSE 'failed'::domain_event_status
		                   END,
		    last_error   = $2,
		    available_at = now() + $3::interval,
		    locked_by    = NULL,
		    locked_until = NULL,
		    updated_at   = now()
		WHERE id = $1`

	if _, err := d.db.Exec(ctx, query, event.ID, message, backoff.String()); err != nil {
		d.logger.ErrorContext(ctx, "failed to record event failure",
			slog.String("event_id", event.ID),
			slog.String("error", err.Error()),
		)
	}

	d.logger.WarnContext(ctx, "event marked as failed",
		slog.String("event_id", event.ID),
		slog.String("event_type", event.Type),
		slog.Int("attempt", event.Attempt),
		slog.String("cause", message),
		slog.Duration("retry_in", backoff),
	)
}

// idempotencyKey формирует ключ защиты от дублей для пары (событие, плагин).
//
// Используется Code(), а не Name(): Code() стабилен и совпадает с plugins.code,
// тогда как Name() — отображаемое имя, изменение которого сместило бы ключи
// и позволило повторно обработать уже доставленные события.
func idempotencyKey(eventID, pluginCode string) string {
	return eventID + ":" + pluginCode
}

// truncate обрезает строку до maxLen символов (по рунам, чтобы не рвать UTF-8).
func truncate(value string, maxLen int) string {
	if len(value) <= maxLen {
		return value
	}

	runes := []rune(value)
	if len(runes) <= maxLen {
		return value
	}

	return string(runes[:maxLen])
}
