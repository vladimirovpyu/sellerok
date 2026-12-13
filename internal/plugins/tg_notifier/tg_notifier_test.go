package tg_notifier_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core"
	"github.com/sellerok/sellerok/internal/plugins/tg_notifier"
)

// capturedMessage — разобранный вызов Telegram Bot API.
type capturedMessage struct {
	ChatID              string `json:"chat_id"`
	Text                string `json:"text"`
	ParseMode           string `json:"parse_mode"`
	DisableNotification bool   `json:"disable_notification"`
}

// fakeTelegram — тестовый сервер Telegram Bot API.
type fakeTelegram struct {
	mu       sync.Mutex
	messages []capturedMessage
	tokens   []string
	// status — код ответа; 200 по умолчанию.
	status int
	// description — текст ошибки в теле ответа.
	description string
}

func newFakeTelegram() *fakeTelegram {
	return &fakeTelegram{status: http.StatusOK}
}

func (f *fakeTelegram) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Путь имеет вид /bot<TOKEN>/sendMessage.
		token := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/bot"), "/sendMessage")

		body, _ := io.ReadAll(r.Body)

		var message capturedMessage
		_ = json.Unmarshal(body, &message)

		f.mu.Lock()
		f.tokens = append(f.tokens, token)
		f.messages = append(f.messages, message)
		status := f.status
		description := f.description
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)

		if status == http.StatusOK {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))

			return
		}

		payload, _ := json.Marshal(map[string]any{
			"ok":          false,
			"error_code":  status,
			"description": description,
		})
		_, _ = w.Write(payload)
	})
}

// sent возвращает копию отправленных сообщений.
func (f *fakeTelegram) sent() []capturedMessage {
	f.mu.Lock()
	defer f.mu.Unlock()

	result := make([]capturedMessage, len(f.messages))
	copy(result, f.messages)

	return result
}

// pluginWithTelegram собирает плагин, направленный на тестовый Telegram.
func pluginWithTelegram(t *testing.T, fake *fakeTelegram) *tg_notifier.Plugin {
	t.Helper()

	server := httptest.NewServer(fake.handler())
	t.Cleanup(server.Close)

	return tg_notifier.New(
		tg_notifier.WithBaseURL(server.URL),
		tg_notifier.WithHTTPClient(server.Client()),
	)
}

// testEnv — окружение теста плагина поверх реальной БД.
type testEnv struct {
	pool        *pgxpool.Pool
	workspaceID string
	userID      string
}

func setupEnv(t *testing.T) *testEnv {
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

	userID := uuid.NewString()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, email, password_hash) VALUES ($1, $2, 'h')`,
		userID, fmt.Sprintf("tg-%s@test.local", userID[:8])); err != nil {
		t.Fatalf("create user: %v", err)
	}

	workspaceID := uuid.NewString()
	if _, err := pool.Exec(ctx,
		`INSERT INTO workspaces (id, name, slug, owner_id) VALUES ($1, 'TG Test', $2, $3)`,
		workspaceID, "tg-"+workspaceID[:8], userID); err != nil {
		t.Fatalf("create workspace: %v", err)
	}

	env := &testEnv{pool: pool, workspaceID: workspaceID, userID: userID}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM workspaces WHERE id = $1`, workspaceID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM plugins WHERE code = $1`, tg_notifier.Code)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM users WHERE id = $1`, userID)
	})

	return env
}

// activate включает плагин с заданной конфигурацией.
func (e *testEnv) activate(t *testing.T, config string) {
	t.Helper()

	ctx := context.Background()

	// Каталог plugins заполняется так же, как это делает ядро при старте.
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO plugins (code, name, version, description, is_available)
		VALUES ($1, $2, '1.0.0', 'test', true)
		ON CONFLICT (code) DO UPDATE SET is_available = true`,
		tg_notifier.Code, tg_notifier.Name); err != nil {
		t.Fatalf("upsert plugin catalog: %v", err)
	}

	if _, err := e.pool.Exec(ctx, `
		INSERT INTO workspace_plugins (workspace_id, plugin_id, is_enabled, config)
		SELECT $1, id, true, $2 FROM plugins WHERE code = $3
		ON CONFLICT (workspace_id, plugin_id) DO UPDATE SET
			is_enabled = true, config = EXCLUDED.config, updated_at = now()`,
		e.workspaceID, []byte(config), tg_notifier.Code); err != nil {
		t.Fatalf("activate plugin: %v", err)
	}
}

// initPlugin инициализирует плагин с доступом к БД.
func (e *testEnv) initPlugin(t *testing.T, plugin *tg_notifier.Plugin) *tg_notifier.Plugin {
	t.Helper()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	if err := plugin.Init(context.Background(), core.Dependencies{
		Logger: logger,
		DB:     e.pool,
	}); err != nil {
		t.Fatalf("init plugin: %v", err)
	}

	return plugin
}

// handlerFor возвращает обработчик плагина для типа события.
func handlerFor(t *testing.T, plugin *tg_notifier.Plugin, eventType string) core.EventHandler {
	t.Helper()

	for _, subscription := range plugin.Subscriptions() {
		if subscription.EventType == eventType {
			return subscription.Handler
		}
	}

	t.Fatalf("plugin has no subscription for %s", eventType)

	return nil
}

// TestOrderCreatedSendsNotification проверяет отправку уведомления о заказе.
func TestOrderCreatedSendsNotification(t *testing.T) {
	env := setupEnv(t)
	fake := newFakeTelegram()

	plugin := env.initPlugin(t, pluginWithTelegram(t, fake))
	env.activate(t, `{"bot_token":"123:ABC","chat_id":"-100500"}`)

	payload := `{"order_id":"o-1","external_id":"ORD-42","status":"created",
		"total_amount":2599.5,"currency":"RUB","items_count":2,
		"marketplace":"ozon","connection_id":"c-1"}`

	handler := handlerFor(t, plugin, "order.created")
	if err := handler.HandleEvent(context.Background(), core.Event{
		ID:          uuid.NewString(),
		WorkspaceID: env.workspaceID,
		Type:        "order.created",
		Payload:     []byte(payload),
	}); err != nil {
		t.Fatalf("HandleEvent: %v", err)
	}

	messages := fake.sent()
	if len(messages) != 1 {
		t.Fatalf("messages sent = %d, want 1", len(messages))
	}

	message := messages[0]
	if message.ChatID != "-100500" {
		t.Errorf("chat_id = %q, want -100500", message.ChatID)
	}
	if message.ParseMode != "HTML" {
		t.Errorf("parse_mode = %q, want HTML", message.ParseMode)
	}
	if !strings.Contains(message.Text, "ORD-42") {
		t.Errorf("message must contain the order number, got: %s", message.Text)
	}
	if !strings.Contains(message.Text, "2599,50 RUB") {
		t.Errorf("message must contain the formatted amount, got: %s", message.Text)
	}
	if !strings.Contains(message.Text, "ozon") {
		t.Errorf("message must contain the marketplace, got: %s", message.Text)
	}
}

// TestLowStockSendsNotification проверяет отправку уведомления о низком остатке
// и молчание, когда остаток выше порога.
func TestLowStockSendsNotification(t *testing.T) {
	env := setupEnv(t)
	fake := newFakeTelegram()

	plugin := env.initPlugin(t, pluginWithTelegram(t, fake))
	env.activate(t, `{"bot_token":"123:ABC","chat_id":"-100500","min_stock_threshold":5}`)

	handler := handlerFor(t, plugin, "stock.changed")

	// Остаток выше порога: уведомления быть не должно.
	if err := handler.HandleEvent(context.Background(), core.Event{
		ID:          uuid.NewString(),
		WorkspaceID: env.workspaceID,
		Type:        "stock.changed",
		Payload: []byte(`{"stock_id":"s-1","sku":"SKU-1","quantity":50,
			"reserved":0,"available":50,"previous_available":60}`),
	}); err != nil {
		t.Fatalf("HandleEvent (high stock): %v", err)
	}

	if messages := fake.sent(); len(messages) != 0 {
		t.Fatalf("no notification expected when stock is above threshold, got %d", len(messages))
	}

	// Остаток ниже порога: уведомление обязательно.
	if err := handler.HandleEvent(context.Background(), core.Event{
		ID:          uuid.NewString(),
		WorkspaceID: env.workspaceID,
		Type:        "stock.changed",
		Payload: []byte(`{"stock_id":"s-1","sku":"SKU-1","quantity":3,
			"reserved":0,"available":3,"previous_available":50}`),
	}); err != nil {
		t.Fatalf("HandleEvent (low stock): %v", err)
	}

	messages := fake.sent()
	if len(messages) != 1 {
		t.Fatalf("messages sent = %d, want 1", len(messages))
	}
	if !strings.Contains(messages[0].Text, "SKU-1") {
		t.Errorf("message must contain the SKU, got: %s", messages[0].Text)
	}
	if !strings.Contains(messages[0].Text, "порог 5") {
		t.Errorf("message must mention the threshold, got: %s", messages[0].Text)
	}
}

// TestMissingConfigIsPermanent проверяет, что отсутствие настроек даёт
// неустранимую ошибку: повторять бессмысленно.
func TestMissingConfigIsPermanent(t *testing.T) {
	env := setupEnv(t)
	fake := newFakeTelegram()

	plugin := env.initPlugin(t, pluginWithTelegram(t, fake))
	env.activate(t, `{"chat_id":"-100500"}`) // нет bot_token

	handler := handlerFor(t, plugin, "order.created")
	err := handler.HandleEvent(context.Background(), core.Event{
		ID:          uuid.NewString(),
		WorkspaceID: env.workspaceID,
		Type:        "order.created",
		Payload:     []byte(`{"external_id":"X"}`),
	})

	if err == nil {
		t.Fatal("expected an error when bot_token is missing")
	}
	if !core.IsPermanent(err) {
		t.Errorf("missing bot_token must be a permanent error, got: %v", err)
	}
	if len(fake.sent()) != 0 {
		t.Error("no request must be sent without a bot token")
	}
}

// TestTelegramAuthErrorIsPermanent проверяет классификацию ошибок Telegram:
// 401 (неверный токен) не повторяется, 429 и 5xx — повторяются.
func TestTelegramAuthErrorIsPermanent(t *testing.T) {
	cases := []struct {
		name          string
		status        int
		description   string
		wantPermanent bool
	}{
		{"invalid token", http.StatusUnauthorized, "Unauthorized", true},
		{"invalid chat", http.StatusBadRequest, "chat not found", true},
		{"rate limited", http.StatusTooManyRequests, "Too Many Requests", false},
		{"server error", http.StatusBadGateway, "Bad Gateway", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := setupEnv(t)

			fake := newFakeTelegram()
			fake.status = tc.status
			fake.description = tc.description

			plugin := env.initPlugin(t, pluginWithTelegram(t, fake))
			env.activate(t, `{"bot_token":"123:ABC","chat_id":"-100500"}`)

			handler := handlerFor(t, plugin, "order.created")
			err := handler.HandleEvent(context.Background(), core.Event{
				ID:          uuid.NewString(),
				WorkspaceID: env.workspaceID,
				Type:        "order.created",
				Payload:     []byte(`{"external_id":"X"}`),
			})

			if err == nil {
				t.Fatal("expected an error for a non-2xx Telegram response")
			}
			if got := core.IsPermanent(err); got != tc.wantPermanent {
				t.Errorf("IsPermanent = %v, want %v (error: %v)", got, tc.wantPermanent, err)
			}
		})
	}
}

// TestHTMLEscaping проверяет, что спецсимволы экранируются: иначе Telegram
// отверг бы сообщение с названием товара вида "<b>".
func TestHTMLEscaping(t *testing.T) {
	env := setupEnv(t)
	fake := newFakeTelegram()

	plugin := env.initPlugin(t, pluginWithTelegram(t, fake))
	env.activate(t, `{"bot_token":"1:A","chat_id":"1"}`)

	handler := handlerFor(t, plugin, "order.created")
	if err := handler.HandleEvent(context.Background(), core.Event{
		ID:          uuid.NewString(),
		WorkspaceID: env.workspaceID,
		Type:        "order.created",
		Payload:     []byte(`{"external_id":"a<b>&c","marketplace":"ozon","status":"created"}`),
	}); err != nil {
		t.Fatalf("HandleEvent: %v", err)
	}

	messages := fake.sent()
	if len(messages) != 1 {
		t.Fatalf("messages sent = %d, want 1", len(messages))
	}
	if strings.Contains(messages[0].Text, "a<b>") {
		t.Errorf("raw angle brackets must be escaped, got: %s", messages[0].Text)
	}
	if !strings.Contains(messages[0].Text, "a&lt;b&gt;&amp;c") {
		t.Errorf("expected escaped entities, got: %s", messages[0].Text)
	}
}

// TestValidateConfig проверяет валидацию через core.ConfigValidator: ядро
// не знает схемы настроек, проверку выполняет сам плагин.
func TestValidateConfig(t *testing.T) {
	plugin := tg_notifier.New()

	valid := []string{
		`{"bot_token":"123:ABC","chat_id":"-100500"}`,
		`{"bot_token":"123:ABC","chat_id":"1","min_stock_threshold":10}`,
	}
	for _, config := range valid {
		if err := plugin.ValidateConfig(json.RawMessage(config)); err != nil {
			t.Errorf("config %s must be valid, got: %v", config, err)
		}
	}

	invalid := []string{
		`{}`,
		`{"chat_id":"1"}`,
		`{"bot_token":"1:A"}`,
		`not-json`,
		`[1,2,3]`,
	}
	for _, config := range invalid {
		err := plugin.ValidateConfig(json.RawMessage(config))
		if err == nil {
			t.Errorf("config %s must be rejected", config)
			continue
		}
		if !core.IsPermanent(err) {
			t.Errorf("invalid config must be a permanent error, got: %v", err)
		}
	}
}

// TestImplementsCoreInterfaces проверяет соответствие контрактам ядра.
func TestImplementsCoreInterfaces(t *testing.T) {
	plugin := tg_notifier.New()

	var _ core.Plugin = plugin
	var _ core.ConfigValidator = plugin
	var _ core.PluginMetadata = plugin
	var _ core.PluginCloser = plugin

	if plugin.Code() != tg_notifier.Code {
		t.Errorf("Code() = %q, want %q", plugin.Code(), tg_notifier.Code)
	}

	subscriptions := plugin.Subscriptions()
	if len(subscriptions) != 2 {
		t.Fatalf("subscriptions = %d, want 2", len(subscriptions))
	}

	types := map[string]bool{}
	for _, subscription := range subscriptions {
		types[subscription.EventType] = true
	}
	if !types["order.created"] || !types["stock.changed"] {
		t.Errorf("plugin must subscribe to order.created and stock.changed, got %v", types)
	}

	// Закрытие не должно падать.
	if err := plugin.Close(context.Background()); err != nil {
		t.Errorf("Close: %v", err)
	}
}
