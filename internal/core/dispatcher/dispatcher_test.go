package dispatcher_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core"
	"github.com/sellerok/sellerok/internal/core/dispatcher"
)

// countingPlugin — плагин, считающий вызовы обработчика. Позволяет проверить,
// что событие не доставляется повторно.
type countingPlugin struct {
	code string

	mu       sync.Mutex
	handled  []string
	failWith error
	// permanentErr — отдавать ошибку, помеченную как неустранимая.
	permanentErr bool
	// panicOnHandle — имитация падения обработчика.
	panicOnHandle bool
}

func newCountingPlugin(code string) *countingPlugin {
	return &countingPlugin{code: code}
}

func (p *countingPlugin) Code() string    { return p.code }
func (p *countingPlugin) Name() string    { return "Counting " + p.code }
func (p *countingPlugin) Version() string { return "1.0.0" }

func (p *countingPlugin) Init(context.Context, core.Dependencies) error { return nil }

func (p *countingPlugin) RegisterRoutes(chi.Router) {}

func (p *countingPlugin) Subscriptions() []core.Subscription {
	return []core.Subscription{{
		EventType: "*",
		Handler:   core.EventHandlerFunc(p.handle),
	}}
}

func (p *countingPlugin) handle(_ context.Context, event core.Event) error {
	if p.panicOnHandle {
		panic("handler panicked")
	}

	p.mu.Lock()
	p.handled = append(p.handled, event.ID)
	p.mu.Unlock()

	if p.failWith != nil {
		if p.permanentErr {
			return core.Permanent(p.failWith)
		}

		return p.failWith
	}

	return nil
}

// count возвращает число вызовов обработчика.
func (p *countingPlugin) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return len(p.handled)
}

// countFor возвращает число обработок конкретного события.
func (p *countingPlugin) countFor(eventID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()

	total := 0
	for _, id := range p.handled {
		if id == eventID {
			total++
		}
	}

	return total
}

// testEnv — окружение теста поверх реальной БД.
type testEnv struct {
	pool        *pgxpool.Pool
	registry    *core.Registry
	workspaceID string
	userID      string
}

// setupEnv создаёт чистое рабочее пространство и реестр плагинов.
func setupEnv(t *testing.T, plugins ...core.Plugin) *testEnv {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	userID := uuid.NewString()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'h')`,
		userID, fmt.Sprintf("dispatcher-%s@test.local", userID[:8]),
	); err != nil {
		t.Fatalf("create user: %v", err)
	}

	workspaceID := uuid.NewString()
	if _, err := pool.Exec(ctx,
		`INSERT INTO workspaces (id, name, slug, owner_id) VALUES ($1, $2, $3, $4)`,
		workspaceID, "Dispatcher Test", "disp-"+workspaceID[:8], userID,
	); err != nil {
		t.Fatalf("create workspace: %v", err)
	}

	registry := core.NewRegistry(pool, logger)
	for _, plugin := range plugins {
		if err := registry.Register(plugin); err != nil {
			t.Fatalf("register plugin %s: %v", plugin.Code(), err)
		}
	}

	if err := registry.EnsureCatalog(ctx); err != nil {
		t.Fatalf("ensure catalog: %v", err)
	}

	env := &testEnv{pool: pool, registry: registry, workspaceID: workspaceID, userID: userID}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM workspaces WHERE id = $1`, workspaceID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM plugins WHERE code = ANY($1)`, pluginCodes(plugins))
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM users WHERE id = $1`, userID)
	})

	return env
}

// pluginCodes собирает коды плагинов для уборочного запроса.
func pluginCodes(plugins []core.Plugin) []string {
	codes := make([]string, 0, len(plugins))
	for _, plugin := range plugins {
		codes = append(codes, plugin.Code())
	}

	return codes
}

// enable включает плагин для рабочего пространства с заданной конфигурацией.
func (e *testEnv) enable(t *testing.T, code string, config string) {
	t.Helper()

	_, err := e.registry.EnablePlugin(context.Background(), core.EnablePluginParams{
		WorkspaceID: e.workspaceID,
		PluginCode:  code,
		Config:      []byte(config),
	})
	if err != nil {
		t.Fatalf("enable plugin %s: %v", code, err)
	}
}

// insertEvent создаёт событие в шине и возвращает его идентификатор.
func (e *testEnv) insertEvent(t *testing.T, eventType, payload string) string {
	t.Helper()

	var eventID string
	if err := e.pool.QueryRow(context.Background(), `
		INSERT INTO domain_events (workspace_id, event_type, aggregate_type, payload)
		VALUES ($1, $2, 'order', $3)
		RETURNING id`,
		e.workspaceID, eventType, []byte(payload),
	).Scan(&eventID); err != nil {
		t.Fatalf("insert event: %v", err)
	}

	return eventID
}

// eventStatus возвращает статус и число попыток события.
func (e *testEnv) eventStatus(t *testing.T, eventID string) (string, int) {
	t.Helper()

	var (
		status   string
		attempts int
	)
	if err := e.pool.QueryRow(context.Background(),
		`SELECT status, attempts FROM domain_events WHERE id = $1`, eventID,
	).Scan(&status, &attempts); err != nil {
		t.Fatalf("load event status: %v", err)
	}

	return status, attempts
}

// executionRow описывает строку журнала выполнения плагина.
type executionRow struct {
	status       string
	attempt      int
	errorMessage *string
}

// executions возвращает строки plugin_executions для пары (событие, плагин).
func (e *testEnv) executions(t *testing.T, eventID, pluginCode string) []executionRow {
	t.Helper()

	rows, err := e.pool.Query(context.Background(), `
		SELECT pe.status, pe.attempt, pe.error_message
		FROM plugin_executions AS pe
		JOIN plugins AS p ON p.id = pe.plugin_id
		WHERE pe.event_id = $1 AND p.code = $2
		ORDER BY pe.created_at`,
		eventID, pluginCode,
	)
	if err != nil {
		t.Fatalf("query executions: %v", err)
	}
	defer rows.Close()

	result := make([]executionRow, 0, 1)
	for rows.Next() {
		var row executionRow
		if err := rows.Scan(&row.status, &row.attempt, &row.errorMessage); err != nil {
			t.Fatalf("scan execution: %v", err)
		}
		result = append(result, row)
	}

	return result
}

// newDispatcher создаёт диспетчер с настройками для тестов.
func newDispatcher(t *testing.T, env *testEnv) *dispatcher.Dispatcher {
	t.Helper()

	return dispatcher.New(env.pool, env.registry, dispatcher.Config{
		Interval:       time.Second,
		BatchSize:      100,
		LockTimeout:    time.Minute,
		StaleExecution: time.Minute,
		RetryBackoff:   time.Millisecond,
		WorkerID:       "test-dispatcher",
	}, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
}

// TestEventHandledOnlyOnce — ключевая проверка идемпотентности: одно событие
// не должно обрабатываться плагином дважды, даже если диспетчер запускается
// повторно и событие снова становится доступным.
func TestEventHandledOnlyOnce(t *testing.T) {
	plugin := newCountingPlugin("test_once")
	env := setupEnv(t, plugin)
	env.enable(t, plugin.Code(), `{}`)

	eventID := env.insertEvent(t, "order.created", `{"external_id":"A-1"}`)
	d := newDispatcher(t, env)
	ctx := context.Background()

	if err := d.RunOnce(ctx); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if got := plugin.count(); got != 1 {
		t.Fatalf("handler calls after first pass = %d, want 1", got)
	}

	// Повторный проход: событие уже processed. Принудительно возвращаем его
	// в очередь, чтобы проверить защиту на уровне plugin_executions, а не
	// только на уровне статуса события.
	if _, err := env.pool.Exec(ctx, `
		UPDATE domain_events
		SET status = 'pending', available_at = now(), processed_at = NULL
		WHERE id = $1`, eventID); err != nil {
		t.Fatalf("reset event: %v", err)
	}

	if err := d.RunOnce(ctx); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if got := plugin.count(); got != 1 {
		t.Fatalf("handler calls after second pass = %d, want 1 (idempotent)", got)
	}
	if got := plugin.countFor(eventID); got != 1 {
		t.Fatalf("handlings of the event = %d, want 1", got)
	}

	// Ровно одна строка выполнения со статусом succeeded.
	executions := env.executions(t, eventID, plugin.Code())
	if len(executions) != 1 {
		t.Fatalf("plugin_executions rows = %d, want 1", len(executions))
	}
	if executions[0].status != "succeeded" {
		t.Errorf("execution status = %q, want succeeded", executions[0].status)
	}

	status, _ := env.eventStatus(t, eventID)
	if status != "processed" {
		t.Errorf("event status = %q, want processed", status)
	}
}

// TestIdempotencySurvivesConcurrentPasses проверяет защиту при конкурентной
// обработке: несколько диспетчеров не должны вызвать обработчик дважды.
func TestIdempotencySurvivesConcurrentPasses(t *testing.T) {
	plugin := newCountingPlugin("test_conc")
	env := setupEnv(t, plugin)
	env.enable(t, plugin.Code(), `{}`)

	const events = 12
	for i := 0; i < events; i++ {
		env.insertEvent(t, "order.created", fmt.Sprintf(`{"external_id":"C-%d"}`, i))
	}

	const workers = 4
	var waitGroup sync.WaitGroup
	errorsCh := make(chan error, workers)

	for worker := 0; worker < workers; worker++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			// Каждый воркер — отдельный диспетчер со своим WorkerID.
			d := dispatcher.New(env.pool, env.registry, dispatcher.Config{
				BatchSize:      4,
				LockTimeout:    time.Minute,
				StaleExecution: time.Minute,
				RetryBackoff:   time.Millisecond,
				WorkerID:       fmt.Sprintf("worker-%d", worker),
			}, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))

			if err := d.RunOnce(context.Background()); err != nil {
				errorsCh <- err
			}
		}()
	}

	waitGroup.Wait()
	close(errorsCh)

	for err := range errorsCh {
		t.Fatalf("concurrent pass failed: %v", err)
	}

	// Главное утверждение: каждое событие обработано ровно один раз.
	if got := plugin.count(); got != events {
		t.Fatalf("total handler calls = %d, want %d", got, events)
	}

	for i := 0; i < events; i++ {
		// Каждое событие должно иметь ровно одну запись выполнения.
		var rows int
		if err := env.pool.QueryRow(context.Background(), `
			SELECT count(*)
			FROM plugin_executions AS pe
			JOIN plugins AS p ON p.id = pe.plugin_id
			WHERE pe.workspace_id = $1 AND p.code = $2`,
			env.workspaceID, plugin.Code(),
		).Scan(&rows); err != nil {
			t.Fatalf("count executions: %v", err)
		}
		if rows != events {
			t.Fatalf("plugin_executions rows = %d, want %d", rows, events)
		}

		break
	}
}

// TestDisabledPluginDoesNotReceiveEvents проверяет, что выключенный плагин
// (is_enabled = false) не получает событий.
func TestDisabledPluginDoesNotReceiveEvents(t *testing.T) {
	plugin := newCountingPlugin("test_disabled")
	env := setupEnv(t, plugin)

	// Включаем и сразу выключаем: строка активации есть, флаг снят.
	env.enable(t, plugin.Code(), `{}`)
	if _, err := env.pool.Exec(context.Background(), `
		UPDATE workspace_plugins wp
		SET is_enabled = false
		FROM plugins p
		WHERE wp.plugin_id = p.id AND wp.workspace_id = $1 AND p.code = $2`,
		env.workspaceID, plugin.Code()); err != nil {
		t.Fatalf("disable plugin: %v", err)
	}

	eventID := env.insertEvent(t, "order.created", `{}`)
	d := newDispatcher(t, env)

	if err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("pass: %v", err)
	}

	if got := plugin.count(); got != 0 {
		t.Errorf("disabled plugin handler calls = %d, want 0", got)
	}

	// Событие помечено обработанным: подписчиков нет, очередь не должна висеть.
	status, _ := env.eventStatus(t, eventID)
	if status != "processed" {
		t.Errorf("event status = %q, want processed (no subscribers)", status)
	}
}

// TestExpiredPluginDoesNotReceiveEvents проверяет учёт expires_at: плагин с
// истёкшим сроком считается выключенным.
func TestExpiredPluginDoesNotReceiveEvents(t *testing.T) {
	plugin := newCountingPlugin("test_expired")
	env := setupEnv(t, plugin)
	env.enable(t, plugin.Code(), `{}`)

	// Сдвигаем и момент активации, и срок: ограничение
	// workspace_plugins_expires_after_activation требует expires_at > activated_at,
	// поэтому «просрочить» активацию можно только сдвинув оба поля в прошлое.
	if _, err := env.pool.Exec(context.Background(), `
		UPDATE workspace_plugins wp
		SET activated_at = now() - interval '2 hours',
		    expires_at   = now() - interval '1 hour'
		FROM plugins p
		WHERE wp.plugin_id = p.id AND wp.workspace_id = $1 AND p.code = $2`,
		env.workspaceID, plugin.Code()); err != nil {
		t.Fatalf("expire plugin: %v", err)
	}

	env.insertEvent(t, "order.created", `{}`)
	d := newDispatcher(t, env)

	if err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("pass: %v", err)
	}

	if got := plugin.count(); got != 0 {
		t.Errorf("expired plugin handler calls = %d, want 0", got)
	}
}

// TestPluginOfOtherWorkspaceDoesNotReceiveEvents проверяет изоляцию тенантов:
// активный плагин одного рабочего пространства не получает чужие события.
func TestPluginOfOtherWorkspaceDoesNotReceiveEvents(t *testing.T) {
	plugin := newCountingPlugin("test_isolated")
	env := setupEnv(t, plugin)
	env.enable(t, plugin.Code(), `{}`)

	// Событие другого рабочего пространства.
	otherUserID := uuid.NewString()
	if _, err := env.pool.Exec(context.Background(),
		`INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'h')`,
		otherUserID, fmt.Sprintf("other-%s@test.local", otherUserID[:8]),
	); err != nil {
		t.Fatalf("create other user: %v", err)
	}

	otherWorkspaceID := uuid.NewString()
	if _, err := env.pool.Exec(context.Background(),
		`INSERT INTO workspaces (id, name, slug, owner_id) VALUES ($1, 'Other', $2, $3)`,
		otherWorkspaceID, "other-"+otherWorkspaceID[:8], otherUserID,
	); err != nil {
		t.Fatalf("create other workspace: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = env.pool.Exec(cleanupCtx, `DELETE FROM workspaces WHERE id = $1`, otherWorkspaceID)
		_, _ = env.pool.Exec(cleanupCtx, `DELETE FROM users WHERE id = $1`, otherUserID)
	})

	if _, err := env.pool.Exec(context.Background(), `
		INSERT INTO domain_events (workspace_id, event_type, aggregate_type, payload)
		VALUES ($1, 'order.created', 'order', '{}'::jsonb)`,
		otherWorkspaceID,
	); err != nil {
		t.Fatalf("insert foreign event: %v", err)
	}

	d := newDispatcher(t, env)
	if err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("pass: %v", err)
	}

	if got := plugin.count(); got != 0 {
		t.Errorf("plugin received %d events from a foreign workspace, want 0", got)
	}
}

// TestFailedHandlerIsRetriedThenSkippedOnPermanentError проверяет обе ветки:
// устранимая ошибка приводит к повтору, неустранимая — к skipped без повторов.
func TestFailedHandlerIsRetriedThenSkippedOnPermanentError(t *testing.T) {
	t.Run("transient error is retried", func(t *testing.T) {
		plugin := newCountingPlugin("test_transient")
		plugin.failWith = errors.New("temporary telegram failure")
		env := setupEnv(t, plugin)
		env.enable(t, plugin.Code(), `{}`)

		eventID := env.insertEvent(t, "order.created", `{}`)
		d := newDispatcher(t, env)
		ctx := context.Background()

		if err := d.RunOnce(ctx); err != nil {
			t.Fatalf("pass: %v", err)
		}
		if got := plugin.count(); got != 1 {
			t.Fatalf("handler calls = %d, want 1", got)
		}

		// Событие должно быть переведено в failed с текстом ошибки.
		status, attempts := env.eventStatus(t, eventID)
		if status != "failed" {
			t.Errorf("event status = %q, want failed", status)
		}
		if attempts != 1 {
			t.Errorf("event attempts = %d, want 1", attempts)
		}

		executions := env.executions(t, eventID, plugin.Code())
		if len(executions) != 1 {
			t.Fatalf("executions = %d, want 1", len(executions))
		}
		if executions[0].status != "failed" {
			t.Errorf("execution status = %q, want failed", executions[0].status)
		}
		if executions[0].errorMessage == nil || *executions[0].errorMessage == "" {
			t.Error("error_message must be recorded")
		}

		// Повторный проход после наступления available_at должен вызвать
		// обработчик ещё раз — это и есть retry.
		if _, err := env.pool.Exec(ctx,
			`UPDATE domain_events SET available_at = now() WHERE id = $1`, eventID); err != nil {
			t.Fatalf("make event available: %v", err)
		}

		if err := d.RunOnce(ctx); err != nil {
			t.Fatalf("retry pass: %v", err)
		}
		if got := plugin.count(); got != 2 {
			t.Errorf("handler calls after retry = %d, want 2", got)
		}
	})

	t.Run("permanent error is not retried", func(t *testing.T) {
		plugin := newCountingPlugin("test_permanent")
		plugin.failWith = errors.New("bot_token is invalid")
		plugin.permanentErr = true
		env := setupEnv(t, plugin)
		env.enable(t, plugin.Code(), `{}`)

		eventID := env.insertEvent(t, "order.created", `{}`)
		d := newDispatcher(t, env)
		ctx := context.Background()

		if err := d.RunOnce(ctx); err != nil {
			t.Fatalf("pass: %v", err)
		}

		executions := env.executions(t, eventID, plugin.Code())
		if len(executions) != 1 {
			t.Fatalf("executions = %d, want 1", len(executions))
		}
		if executions[0].status != "skipped" {
			t.Errorf("execution status = %q, want skipped for a permanent error", executions[0].status)
		}

		// Событие считается доставленным: очередь не должна забиваться
		// бессмысленными повторами.
		status, _ := env.eventStatus(t, eventID)
		if status != "processed" {
			t.Errorf("event status = %q, want processed", status)
		}

		// Даже если событие вернуть в очередь, обработчик не вызовется снова.
		if _, err := env.pool.Exec(ctx,
			`UPDATE domain_events SET status = 'pending', available_at = now() WHERE id = $1`,
			eventID); err != nil {
			t.Fatalf("reset event: %v", err)
		}

		if err := d.RunOnce(ctx); err != nil {
			t.Fatalf("second pass: %v", err)
		}
		if got := plugin.count(); got != 1 {
			t.Errorf("handler calls after second pass = %d, want 1 (skipped is terminal)", got)
		}
	})
}

// TestMultiplePluginsReceiveSameEvent проверяет, что событие доставляется всем
// подписанным плагинам, и идемпотентность ведётся отдельно для каждого.
func TestMultiplePluginsReceiveSameEvent(t *testing.T) {
	first := newCountingPlugin("test_multi_a")
	second := newCountingPlugin("test_multi_b")
	env := setupEnv(t, first, second)

	env.enable(t, first.Code(), `{}`)
	env.enable(t, second.Code(), `{}`)

	eventID := env.insertEvent(t, "order.created", `{}`)
	d := newDispatcher(t, env)
	ctx := context.Background()

	if err := d.RunOnce(ctx); err != nil {
		t.Fatalf("first pass: %v", err)
	}

	if first.count() != 1 || second.count() != 1 {
		t.Fatalf("handler calls = (%d, %d), want (1, 1)", first.count(), second.count())
	}

	// Возврат события в очередь не должен привести к повторной доставке.
	if _, err := env.pool.Exec(ctx,
		`UPDATE domain_events SET status = 'pending', available_at = now() WHERE id = $1`,
		eventID); err != nil {
		t.Fatalf("reset event: %v", err)
	}

	if err := d.RunOnce(ctx); err != nil {
		t.Fatalf("second pass: %v", err)
	}

	if first.count() != 1 || second.count() != 1 {
		t.Errorf("handler calls after second pass = (%d, %d), want (1, 1)",
			first.count(), second.count())
	}

	// У каждого плагина своя строка выполнения.
	for _, plugin := range []*countingPlugin{first, second} {
		if rows := env.executions(t, eventID, plugin.Code()); len(rows) != 1 {
			t.Errorf("executions for %s = %d, want 1", plugin.Code(), len(rows))
		}
	}
}

// TestUnsubscribedEventIsNotDelivered проверяет, что плагин получает только те
// типы событий, на которые подписан.
func TestUnsubscribedEventIsNotDelivered(t *testing.T) {
	plugin := newOrderOnlyPlugin("test_subscribed")
	env := setupEnv(t, plugin)
	env.enable(t, plugin.Code(), `{}`)

	// Событие типа, на который плагин не подписан.
	env.insertEvent(t, "stock.changed", `{}`)
	// Событие, на которое подписан.
	env.insertEvent(t, "order.created", `{}`)

	d := newDispatcher(t, env)
	if err := d.RunOnce(context.Background()); err != nil {
		t.Fatalf("pass: %v", err)
	}

	if got := plugin.count(); got != 1 {
		t.Errorf("handler calls = %d, want 1 (only order.created)", got)
	}
}

// newOrderOnlyPlugin создаёт плагин, подписанный только на order.created.
func newOrderOnlyPlugin(code string) *orderOnlyPlugin {
	return &orderOnlyPlugin{code: code}
}

type orderOnlyPlugin struct {
	code string

	mu      sync.Mutex
	handled int32
}

func (p *orderOnlyPlugin) Code() string                                  { return p.code }
func (p *orderOnlyPlugin) Name() string                                  { return p.code }
func (p *orderOnlyPlugin) Version() string                               { return "1.0.0" }
func (p *orderOnlyPlugin) Init(context.Context, core.Dependencies) error { return nil }
func (p *orderOnlyPlugin) RegisterRoutes(chi.Router)                     {}

func (p *orderOnlyPlugin) Subscriptions() []core.Subscription {
	return []core.Subscription{{
		EventType: "order.created",
		Handler: core.EventHandlerFunc(func(context.Context, core.Event) error {
			atomic.AddInt32(&p.handled, 1)

			return nil
		}),
	}}
}

func (p *orderOnlyPlugin) count() int {
	return int(atomic.LoadInt32(&p.handled))
}
