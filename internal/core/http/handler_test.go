package corehttp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core"
	"github.com/sellerok/sellerok/internal/core/accounts"
	"github.com/sellerok/sellerok/internal/core/crypto"
	corehttp "github.com/sellerok/sellerok/internal/core/http"
)

const testEncryptionKey = "0123456789abcdef0123456789abcdef"

// newTestServer поднимает HTTP-обработчик поверх реальной БД.
//
// Пул закрывается через t.Cleanup, а не через возвращаемую функцию: t.Cleanup
// выполняются в порядке LIFO уже ПОСЛЕ возврата из теста, поэтому пул остаётся
// открытым для зарегистрированных позже уборочных запросов. Если закрывать пул
// через defer, он закроется раньше и очистка данных молча перестанет работать.
func newTestServer(t *testing.T) (http.Handler, *pgxpool.Pool, *accounts.Service) {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	cipher, err := crypto.New([]byte(testEncryptionKey))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	service := accounts.NewService(pool, cipher, logger)

	router := chi.NewRouter()
	corehttp.NewHandler(service, nil, logger).Routes(router)

	return router, pool, service
}

// do выполняет запрос к тестовому обработчику.
func do(t *testing.T, handler http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()

	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(encoded)
	}

	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	return recorder
}

// TestCreateWorkspaceAndConnection — основной сквозной сценарий Шага 3.
func TestCreateWorkspaceAndConnection(t *testing.T) {
	handler, pool, _ := newTestServer(t)

	ctx := context.Background()

	// 1. Создание рабочего пространства с тестовым пользователем.
	resp := do(t, handler, http.MethodPost, "/api/v1/workspaces",
		map[string]any{"name": "Мой магазин Ozon"})
	if resp.Code != http.StatusCreated {
		t.Fatalf("create workspace status = %d, body = %s", resp.Code, resp.Body.String())
	}

	var workspace struct {
		ID      string `json:"id"`
		Slug    string `json:"slug"`
		OwnerID string `json:"owner_id"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &workspace); err != nil {
		t.Fatalf("decode workspace: %v", err)
	}
	if workspace.ID == "" || workspace.OwnerID == "" {
		t.Fatalf("workspace response incomplete: %+v", workspace)
	}

	// Slug должен соответствовать ограничению схемы (только a-z0-9-).
	if workspace.Slug != "мой-магазин-ozon" && !isValidSlug(workspace.Slug) {
		t.Errorf("slug %q does not match expected transliteration rules", workspace.Slug)
	}

	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, workspace.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, workspace.OwnerID)
	})

	// 2. Добавление подключения к Ozon.
	apiKey := "ozon-secret-api-key-" + uuid.NewString()
	resp = do(t, handler, http.MethodPost,
		fmt.Sprintf("/api/v1/workspaces/%s/connections", workspace.ID),
		map[string]any{
			"marketplace": "ozon",
			"title":       "Ozon основной",
			"client_id":   "123456",
			"api_key":     apiKey,
		})
	if resp.Code != http.StatusCreated {
		t.Fatalf("create connection status = %d, body = %s", resp.Code, resp.Body.String())
	}

	var connection struct {
		ID             string `json:"id"`
		Marketplace    string `json:"marketplace"`
		KeyFingerprint string `json:"key_fingerprint"`
		SyncCursors    int    `json:"sync_cursors_created"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &connection); err != nil {
		t.Fatalf("decode connection: %v", err)
	}

	if connection.Marketplace != "ozon" {
		t.Errorf("marketplace = %q, want ozon", connection.Marketplace)
	}
	if connection.SyncCursors != 2 {
		t.Errorf("sync cursors created = %d, want 2", connection.SyncCursors)
	}

	// Ответ НЕ должен содержать сам API-ключ.
	if strings.Contains(resp.Body.String(), apiKey) {
		t.Fatal("response must not leak the API key")
	}
	if connection.KeyFingerprint == "" {
		t.Error("key fingerprint must be returned so the user can verify the key")
	}

	// 3. Ключ сохранён в зашифрованном виде и не читается как открытый текст.
	var (
		storedKey   []byte
		rawDBCheck  bool
		fingerprint string
	)
	if err := pool.QueryRow(ctx,
		`SELECT api_key_encrypted, key_fingerprint FROM marketplace_connections WHERE id = $1`,
		connection.ID,
	).Scan(&storedKey, &fingerprint); err != nil {
		t.Fatalf("load connection: %v", err)
	}

	if bytes.Contains(storedKey, []byte(apiKey)) {
		t.Fatal("api_key_encrypted must not contain the plaintext key")
	}
	if bytes.Equal(storedKey, []byte(apiKey)) {
		t.Fatal("api_key_encrypted must not equal the plaintext key")
	}
	// Конверт начинается с байта версии.
	if len(storedKey) < 2 || storedKey[0] != 1 {
		t.Errorf("encrypted key must carry the envelope version byte, got %v", storedKey[:min(4, len(storedKey))])
	}
	rawDBCheck = fingerprint != ""
	if !rawDBCheck {
		t.Error("key_fingerprint must be persisted")
	}

	// 4. Курсоры orders и stocks созданы автоматически.
	rows, err := pool.Query(ctx,
		`SELECT entity FROM sync_cursors WHERE connection_id = $1 ORDER BY entity`,
		connection.ID)
	if err != nil {
		t.Fatalf("query cursors: %v", err)
	}
	defer rows.Close()

	entities := make([]string, 0, 2)
	for rows.Next() {
		var entity string
		if err := rows.Scan(&entity); err != nil {
			t.Fatalf("scan entity: %v", err)
		}
		entities = append(entities, entity)
	}
	if len(entities) != 2 || entities[0] != "orders" || entities[1] != "stocks" {
		t.Fatalf("cursors = %v, want [orders stocks]", entities)
	}
}

// TestCreateWorkspaceValidation проверяет отказ на некорректных данных.
func TestCreateWorkspaceValidation(t *testing.T) {
	handler, _, _ := newTestServer(t)

	cases := []struct {
		name string
		body any
	}{
		{"empty name", map[string]any{"name": "   "}},
		{"missing name", map[string]any{}},
		{"invalid owner uuid", map[string]any{"name": "Test", "owner_id": "not-a-uuid"}},
		{"unknown field", map[string]any{"name": "Test", "unexpected": true}},
		{"nonexistent owner", map[string]any{"name": "Test", "owner_id": uuid.NewString()}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := do(t, handler, http.MethodPost, "/api/v1/workspaces", tc.body)
			if resp.Code != http.StatusBadRequest && resp.Code != http.StatusNotFound {
				t.Errorf("status = %d, want 400 or 404, body = %s", resp.Code, resp.Body.String())
			}
		})
	}

	// Пустое тело — тоже ошибка формата.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces", bytes.NewReader(nil))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusBadRequest {
		t.Errorf("empty body status = %d, want 400", recorder.Code)
	}
}

// TestCreateConnectionValidation проверяет валидацию подключения.
func TestCreateConnectionValidation(t *testing.T) {
	handler, pool, service := newTestServer(t)

	ctx := context.Background()

	workspace, err := service.CreateWorkspace(ctx, accounts.CreateWorkspaceParams{Name: "Validation WS"})
	if err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, workspace.ID)
		_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, workspace.OwnerID)
	})

	base := fmt.Sprintf("/api/v1/workspaces/%s/connections", workspace.ID)

	cases := []struct {
		name       string
		body       map[string]any
		wantStatus int
	}{
		{"missing marketplace", map[string]any{"title": "T", "api_key": "k"}, http.StatusBadRequest},
		{"unsupported marketplace", map[string]any{"marketplace": "amazon", "title": "T", "api_key": "k"}, http.StatusBadRequest},
		{"missing title", map[string]any{"marketplace": "ozon", "api_key": "k"}, http.StatusBadRequest},
		{"missing api key", map[string]any{"marketplace": "ozon", "title": "T"}, http.StatusBadRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := do(t, handler, http.MethodPost, base, tc.body)
			if resp.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d, body = %s", resp.Code, tc.wantStatus, resp.Body.String())
			}
		})
	}

	// Некорректный UUID рабочего пространства в пути.
	resp := do(t, handler, http.MethodPost, "/api/v1/workspaces/not-a-uuid/connections",
		map[string]any{"marketplace": "ozon", "title": "T", "api_key": "k"})
	if resp.Code != http.StatusBadRequest {
		t.Errorf("invalid path uuid status = %d, want 400", resp.Code)
	}

	// Несуществующее рабочее пространство.
	resp = do(t, handler, http.MethodPost,
		fmt.Sprintf("/api/v1/workspaces/%s/connections", uuid.NewString()),
		map[string]any{"marketplace": "ozon", "title": "T", "api_key": "k"})
	if resp.Code != http.StatusNotFound {
		t.Errorf("unknown workspace status = %d, want 404", resp.Code)
	}

	// Второе подключение того же маркетплейса — конфликт.
	body := map[string]any{"marketplace": "ozon", "title": "T", "api_key": "key-1"}
	if resp = do(t, handler, http.MethodPost, base, body); resp.Code != http.StatusCreated {
		t.Fatalf("first connection status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if resp = do(t, handler, http.MethodPost, base, body); resp.Code != http.StatusConflict {
		t.Errorf("duplicate connection status = %d, want 409", resp.Code)
	}
}

// isValidSlug проверяет соответствие ограничению workspaces_slug_format.
func isValidSlug(slug string) bool {
	if slug == "" || len(slug) < 2 || len(slug) > 63 {
		return false
	}
	for index, r := range slug {
		isLower := r >= 'a' && r <= 'z'
		isDigit := r >= '0' && r <= '9'
		if isLower || isDigit {
			continue
		}
		if r == '-' && index > 0 && index < len(slug)-1 {
			continue
		}

		return false
	}

	return true
}

// stubPlugin — минимальный плагин для проверки ручек управления.
type stubPlugin struct {
	code        string
	validateErr error
}

func (p *stubPlugin) Code() string                                  { return p.code }
func (p *stubPlugin) Name() string                                  { return "Stub " + p.code }
func (p *stubPlugin) Version() string                               { return "2.1.0" }
func (p *stubPlugin) Description() string                           { return "stub plugin for tests" }
func (p *stubPlugin) Init(context.Context, core.Dependencies) error { return nil }
func (p *stubPlugin) RegisterRoutes(chi.Router)                     {}
func (p *stubPlugin) Subscriptions() []core.Subscription            { return nil }

func (p *stubPlugin) ValidateConfig(json.RawMessage) error { return p.validateErr }

// newPluginServer поднимает HTTP-обработчик с реестром плагинов.
func newPluginServer(t *testing.T, plugins ...core.Plugin) (http.Handler, *pgxpool.Pool, *core.Registry) {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	cipher, err := crypto.New([]byte(testEncryptionKey))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	accountsService := accounts.NewService(pool, cipher, logger)
	registry := core.NewRegistry(pool, logger)

	for _, plugin := range plugins {
		if err := registry.Register(plugin); err != nil {
			t.Fatalf("register plugin: %v", err)
		}
	}
	if err := registry.EnsureCatalog(context.Background()); err != nil {
		t.Fatalf("ensure catalog: %v", err)
	}

	router := chi.NewRouter()
	corehttp.NewHandler(accountsService, registry, logger).Routes(router)

	t.Cleanup(func() {
		codes := make([]string, 0, len(plugins))
		for _, plugin := range plugins {
			codes = append(codes, plugin.Code())
		}
		_, _ = pool.Exec(context.Background(), `DELETE FROM plugins WHERE code = ANY($1)`, codes)
	})

	return router, pool, registry
}

// createWorkspaceForPlugins создаёт рабочее пространство для проверок.
func createWorkspaceForPlugins(t *testing.T, handler http.Handler, pool *pgxpool.Pool) string {
	t.Helper()

	resp := do(t, handler, http.MethodPost, "/api/v1/workspaces", map[string]any{"name": "Plugins WS"})
	if resp.Code != http.StatusCreated {
		t.Fatalf("create workspace: status %d body %s", resp.Code, resp.Body.String())
	}

	var workspace struct {
		ID      string `json:"id"`
		OwnerID string `json:"owner_id"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &workspace); err != nil {
		t.Fatalf("decode workspace: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM workspaces WHERE id = $1`, workspace.ID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM users WHERE id = $1`, workspace.OwnerID)
	})

	return workspace.ID
}

// TestListPlugins проверяет выдачу каталога плагинов со статусом для воркспейса.
func TestListPlugins(t *testing.T) {
	plugin := &stubPlugin{code: "stub_list"}
	handler, pool, _ := newPluginServer(t, plugin)
	workspaceID := createWorkspaceForPlugins(t, handler, pool)

	resp := do(t, handler, http.MethodGet, "/api/v1/workspaces/"+workspaceID+"/plugins", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}

	var payload struct {
		WorkspaceID string `json:"workspace_id"`
		Plugins     []struct {
			Code       string `json:"code"`
			Name       string `json:"name"`
			Version    string `json:"version"`
			Registered bool   `json:"registered"`
			Enabled    bool   `json:"enabled"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if payload.WorkspaceID != workspaceID {
		t.Errorf("workspace_id = %q, want %q", payload.WorkspaceID, workspaceID)
	}

	var found bool
	for _, item := range payload.Plugins {
		if item.Code != "stub_list" {
			continue
		}
		found = true

		if item.Enabled {
			t.Error("plugin must be disabled before activation")
		}
		if !item.Registered {
			t.Error("plugin must be reported as registered")
		}
		// Метаданные берутся из реализации.
		if item.Version != "2.1.0" {
			t.Errorf("version = %q, want 2.1.0", item.Version)
		}
	}
	if !found {
		t.Fatalf("plugin stub_list not present in the catalog: %+v", payload.Plugins)
	}

	// Несуществующее рабочее пространство — 404.
	resp = do(t, handler, http.MethodGet, "/api/v1/workspaces/"+uuid.NewString()+"/plugins", nil)
	if resp.Code != http.StatusNotFound {
		t.Errorf("unknown workspace status = %d, want 404", resp.Code)
	}

	// Некорректный UUID — 400.
	resp = do(t, handler, http.MethodGet, "/api/v1/workspaces/not-a-uuid/plugins", nil)
	if resp.Code != http.StatusBadRequest {
		t.Errorf("invalid uuid status = %d, want 400", resp.Code)
	}
}

// TestEnablePlugin проверяет включение плагина с конфигом и expires_at.
func TestEnablePlugin(t *testing.T) {
	plugin := &stubPlugin{code: "stub_enable"}
	handler, pool, _ := newPluginServer(t, plugin)
	workspaceID := createWorkspaceForPlugins(t, handler, pool)

	expiresAt := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	resp := do(t, handler, http.MethodPost,
		"/api/v1/workspaces/"+workspaceID+"/plugins/stub_enable/enable",
		map[string]any{
			"config":     map[string]any{"threshold": 7},
			"expires_at": expiresAt,
		})
	if resp.Code != http.StatusOK {
		t.Fatalf("enable status = %d, body = %s", resp.Code, resp.Body.String())
	}

	var status struct {
		Code      string          `json:"code"`
		Enabled   bool            `json:"enabled"`
		Config    json.RawMessage `json:"config"`
		ExpiresAt *time.Time      `json:"expires_at"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if !status.Enabled {
		t.Error("plugin must be enabled after the call")
	}
	if status.ExpiresAt == nil {
		t.Fatal("expires_at must be returned")
	}

	// Конфигурация сохранена в БД.
	var stored []byte
	if err := pool.QueryRow(context.Background(), `
		SELECT wp.config
		FROM workspace_plugins AS wp
		JOIN plugins AS p ON p.id = wp.plugin_id
		WHERE wp.workspace_id = $1 AND p.code = $2`,
		workspaceID, "stub_enable").Scan(&stored); err != nil {
		t.Fatalf("load config: %v", err)
	}

	var parsed map[string]any
	if err := json.Unmarshal(stored, &parsed); err != nil {
		t.Fatalf("stored config is not valid JSON: %v", err)
	}
	if parsed["threshold"] != float64(7) {
		t.Errorf("stored config = %v, want threshold=7", parsed)
	}

	// Повторное включение идемпотентно и обновляет конфигурацию.
	resp = do(t, handler, http.MethodPost,
		"/api/v1/workspaces/"+workspaceID+"/plugins/stub_enable/enable",
		map[string]any{"config": map[string]any{"threshold": 9}})
	if resp.Code != http.StatusOK {
		t.Fatalf("second enable status = %d, body = %s", resp.Code, resp.Body.String())
	}

	if err := pool.QueryRow(context.Background(), `
		SELECT wp.config
		FROM workspace_plugins AS wp
		JOIN plugins AS p ON p.id = wp.plugin_id
		WHERE wp.workspace_id = $1 AND p.code = $2`,
		workspaceID, "stub_enable").Scan(&stored); err != nil {
		t.Fatalf("reload config: %v", err)
	}
	_ = json.Unmarshal(stored, &parsed)
	if parsed["threshold"] != float64(9) {
		t.Errorf("config after re-enable = %v, want threshold=9", parsed)
	}

	// После включения список показывает enabled.
	resp = do(t, handler, http.MethodGet, "/api/v1/workspaces/"+workspaceID+"/plugins", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("list status = %d", resp.Code)
	}
	if !strings.Contains(resp.Body.String(), `"enabled":true`) {
		t.Errorf("list must report the enabled plugin, body = %s", resp.Body.String())
	}
}

// TestEnablePluginValidation проверяет отказ на некорректных данных.
func TestEnablePluginValidation(t *testing.T) {
	rejecting := &stubPlugin{code: "stub_reject", validateErr: errors.New("config is invalid")}
	handler, pool, _ := newPluginServer(t, rejecting)
	workspaceID := createWorkspaceForPlugins(t, handler, pool)

	// Плагин отклоняет конфигурацию через core.ConfigValidator — 400.
	resp := do(t, handler, http.MethodPost,
		"/api/v1/workspaces/"+workspaceID+"/plugins/stub_reject/enable",
		map[string]any{"config": map[string]any{"bad": true}})
	if resp.Code != http.StatusBadRequest {
		t.Errorf("rejected config status = %d, want 400, body = %s", resp.Code, resp.Body.String())
	}

	// Незарегистрированный плагин — 404.
	resp = do(t, handler, http.MethodPost,
		"/api/v1/workspaces/"+workspaceID+"/plugins/not_registered/enable",
		map[string]any{"config": map[string]any{}})
	if resp.Code != http.StatusNotFound {
		t.Errorf("unknown plugin status = %d, want 404, body = %s", resp.Code, resp.Body.String())
	}

	// Несуществующее рабочее пространство — 404.
	resp = do(t, handler, http.MethodPost,
		"/api/v1/workspaces/"+uuid.NewString()+"/plugins/stub_reject/enable",
		map[string]any{"config": map[string]any{}})
	if resp.Code != http.StatusNotFound {
		t.Errorf("unknown workspace status = %d, want 404", resp.Code)
	}
}

// TestEnablePluginMasksSecrets проверяет, что секреты конфигурации не
// возвращаются наружу в открытом виде.
func TestEnablePluginMasksSecrets(t *testing.T) {
	plugin := &stubPlugin{code: "stub_secret"}
	handler, pool, _ := newPluginServer(t, plugin)
	workspaceID := createWorkspaceForPlugins(t, handler, pool)

	const secret = "123456:SUPER-SECRET-TOKEN"

	resp := do(t, handler, http.MethodPost,
		"/api/v1/workspaces/"+workspaceID+"/plugins/stub_secret/enable",
		map[string]any{"config": map[string]any{"bot_token": secret, "chat_id": "-100"}})
	if resp.Code != http.StatusOK {
		t.Fatalf("enable status = %d, body = %s", resp.Code, resp.Body.String())
	}

	if strings.Contains(resp.Body.String(), secret) {
		t.Errorf("response must not leak bot_token, body = %s", resp.Body.String())
	}

	// Список плагинов тоже не должен раскрывать секрет.
	resp = do(t, handler, http.MethodGet, "/api/v1/workspaces/"+workspaceID+"/plugins", nil)
	if strings.Contains(resp.Body.String(), secret) {
		t.Errorf("plugin list must not leak bot_token, body = %s", resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "****") {
		t.Errorf("secret must be masked, body = %s", resp.Body.String())
	}

	// При этом в БД секрет сохранён как есть — маскируется только вывод API.
	var stored []byte
	if err := pool.QueryRow(context.Background(), `
		SELECT wp.config
		FROM workspace_plugins AS wp
		JOIN plugins AS p ON p.id = wp.plugin_id
		WHERE wp.workspace_id = $1 AND p.code = $2`,
		workspaceID, "stub_secret").Scan(&stored); err != nil {
		t.Fatalf("load config: %v", err)
	}
	if !strings.Contains(string(stored), secret) {
		t.Errorf("stored config must retain the real value, got %s", stored)
	}
}
