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
	"github.com/sellerok/sellerok/internal/core/auth"
	"github.com/sellerok/sellerok/internal/core/crypto"
	corehttp "github.com/sellerok/sellerok/internal/core/http"
)

const testEncryptionKey = "0123456789abcdef0123456789abcdef"

// testEnvWithAuth — обработчик вместе с токеном зарегистрированного пользователя.
type testEnvWithAuth struct {
	handler     http.Handler
	pool        *pgxpool.Pool
	service     *accounts.Service
	authService *auth.Service
	token       string
	userID      string
	workspaceID string
}

// newTestServer поднимает HTTP-обработчик поверх реальной БД и регистрирует
// пользователя: все ручки кабинетов защищены JWT, поэтому без токена
// запросы возвращали бы 401.
//
// Пул закрывается через t.Cleanup, а не через возвращаемую функцию: t.Cleanup
// выполняются в порядке LIFO уже ПОСЛЕ возврата из теста, поэтому пул остаётся
// открытым для зарегистрированных позже уборочных запросов.
func newTestServer(t *testing.T) *testEnvWithAuth {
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
	authService := newTestAuthService(t, pool)

	router := chi.NewRouter()
	corehttp.NewHandler(service, nil, authService, logger).Routes(router)

	ctx := context.Background()
	email := fmt.Sprintf("handler-%d@test.local", time.Now().UnixNano())
	pair, err := authService.Register(ctx, auth.RegisterParams{
		Email:    email,
		Password: "handler-password-1",
	})
	if err != nil {
		t.Fatalf("register test user: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM workspaces WHERE owner_id = $1`, pair.User.ID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM users WHERE id = $1`, pair.User.ID)
	})

	return &testEnvWithAuth{
		handler:     router,
		pool:        pool,
		service:     service,
		authService: authService,
		token:       pair.Token,
		userID:      pair.User.ID,
		workspaceID: pair.User.WorkspaceID,
	}
}

// do выполняет запрос к тестовому обработчику с указанным токеном.
func do(t *testing.T, handler http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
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
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	return recorder
}

// TestCreateWorkspaceAndConnection — основной сквозной сценарий Шага 3.
// TestCreateWorkspaceAndConnection — сквозной сценарий: создание кабинета и
// подключения к Ozon с автоматическим созданием курсоров синхронизации.
func TestCreateWorkspaceAndConnection(t *testing.T) {
	env := newTestServer(t)
	ctx := context.Background()

	resp := do(t, env.handler, http.MethodPost, "/api/v1/workspaces", env.token,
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
	if workspace.ID == "" {
		t.Fatalf("workspace response incomplete: %+v", workspace)
	}
	// Владелец обязан совпасть с пользователем из токена, а не с телом запроса.
	if workspace.OwnerID != env.userID {
		t.Errorf("owner_id = %q, want %q (owner must come from the token)",
			workspace.OwnerID, env.userID)
	}
	if !isValidSlug(workspace.Slug) {
		t.Errorf("slug %q does not satisfy workspaces_slug_format", workspace.Slug)
	}

	// Подключение создаётся в рабочем пространстве из ТОКЕНА (без ID в URL).
	apiKey := "ozon-secret-api-key-" + uuid.NewString()
	resp = do(t, env.handler, http.MethodPost, "/api/v1/connections", env.token,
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
		WorkspaceID    string `json:"workspace_id"`
		Marketplace    string `json:"marketplace"`
		KeyFingerprint string `json:"key_fingerprint"`
		SyncCursors    int    `json:"sync_cursors_created"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &connection); err != nil {
		t.Fatalf("decode connection: %v", err)
	}

	// Подключение попало в кабинет из токена, а не в только что созданный.
	if connection.WorkspaceID != env.workspaceID {
		t.Errorf("workspace_id = %q, want %q", connection.WorkspaceID, env.workspaceID)
	}
	if connection.SyncCursors != 2 {
		t.Errorf("sync cursors created = %d, want 2", connection.SyncCursors)
	}

	// Секрет не должен покидать сервер.
	if strings.Contains(resp.Body.String(), apiKey) {
		t.Fatal("response must not leak the API key")
	}
	if connection.KeyFingerprint == "" {
		t.Error("key fingerprint must be returned")
	}

	// Ключ сохранён зашифрованным.
	var storedKey []byte
	if err := env.pool.QueryRow(ctx,
		`SELECT api_key_encrypted FROM marketplace_connections WHERE id = $1`,
		connection.ID,
	).Scan(&storedKey); err != nil {
		t.Fatalf("load connection: %v", err)
	}
	if bytes.Contains(storedKey, []byte(apiKey)) {
		t.Fatal("api_key_encrypted must not contain the plaintext")
	}
	if len(storedKey) < 2 || storedKey[0] != 1 {
		t.Errorf("ciphertext must carry the envelope version byte")
	}

	// Курсоры orders и stocks созданы автоматически.
	rows, err := env.pool.Query(ctx,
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

// TestCreateWorkspaceIgnoresBodyOwner проверяет, что owner_id из тела запроса
// игнорируется: иначе пользователь создал бы кабинет, принадлежащий другому.
func TestCreateWorkspaceIgnoresBodyOwner(t *testing.T) {
	env := newTestServer(t)

	victim := newTestServer(t)

	resp := do(t, env.handler, http.MethodPost, "/api/v1/workspaces", env.token,
		map[string]any{"name": "Попытка подмены", "owner_id": victim.userID})
	if resp.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}

	var workspace struct {
		ID      string `json:"id"`
		OwnerID string `json:"owner_id"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &workspace); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if workspace.OwnerID != env.userID {
		t.Errorf("owner_id = %q, want %q (must come from the token)", workspace.OwnerID, env.userID)
	}
	if workspace.OwnerID == victim.userID {
		t.Fatal("owner_id from the request body must be ignored")
	}
}

// TestCreateWorkspaceValidation проверяет отказ на некорректных данных.
func TestCreateWorkspaceValidation(t *testing.T) {
	env := newTestServer(t)

	cases := []struct {
		name string
		body any
	}{
		{"empty name", map[string]any{"name": "   "}},
		{"missing name", map[string]any{}},
		{"unknown field", map[string]any{"name": "Test", "unexpected": true}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := do(t, env.handler, http.MethodPost, "/api/v1/workspaces", env.token, tc.body)
			if resp.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400, body = %s", resp.Code, resp.Body.String())
			}
		})
	}

	// Пустое тело — тоже ошибка формата.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces", bytes.NewReader(nil))
	req.Header.Set("Authorization", "Bearer "+env.token)
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusBadRequest {
		t.Errorf("empty body status = %d, want 400", recorder.Code)
	}
}

// TestCreateConnectionValidation проверяет валидацию подключения.
func TestCreateConnectionValidation(t *testing.T) {
	env := newTestServer(t)
	base := "/api/v1/connections"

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
			resp := do(t, env.handler, http.MethodPost, base, env.token, tc.body)
			if resp.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d, body = %s", resp.Code, tc.wantStatus, resp.Body.String())
			}
		})
	}

	// Второе подключение того же маркетплейса — конфликт.
	body := map[string]any{"marketplace": "ozon", "title": "T", "api_key": "key-1"}
	if resp := do(t, env.handler, http.MethodPost, base, env.token, body); resp.Code != http.StatusCreated {
		t.Fatalf("first connection status = %d, body = %s", resp.Code, resp.Body.String())
	}
	if resp := do(t, env.handler, http.MethodPost, base, env.token, body); resp.Code != http.StatusConflict {
		t.Errorf("duplicate connection status = %d, want 409", resp.Code)
	}
}

// TestScopedConnectionRouteChecksPathWorkspace проверяет ручку с явным
// workspace_id в пути: свой ID разрешён, чужой — нет.
func TestScopedConnectionRouteChecksPathWorkspace(t *testing.T) {
	env := newTestServer(t)

	// Свой workspace_id в пути — успех.
	resp := do(t, env.handler, http.MethodPost,
		"/api/v1/workspaces/"+env.workspaceID+"/connections", env.token,
		map[string]any{"marketplace": "ozon", "title": "Свой", "api_key": "k-own"})
	if resp.Code != http.StatusCreated {
		t.Fatalf("own workspace status = %d, body = %s", resp.Code, resp.Body.String())
	}

	// Чужой workspace_id — 404.
	resp = do(t, env.handler, http.MethodPost,
		"/api/v1/workspaces/"+uuid.NewString()+"/connections", env.token,
		map[string]any{"marketplace": "wildberries", "title": "Чужой", "api_key": "k-foreign"})
	if resp.Code != http.StatusNotFound {
		t.Errorf("foreign workspace status = %d, want 404, body = %s", resp.Code, resp.Body.String())
	}

	// Некорректный UUID — 400.
	resp = do(t, env.handler, http.MethodPost,
		"/api/v1/workspaces/not-a-uuid/connections", env.token,
		map[string]any{"marketplace": "ozon", "title": "T", "api_key": "k"})
	if resp.Code != http.StatusBadRequest {
		t.Errorf("invalid uuid status = %d, want 400", resp.Code)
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

// newPluginServer поднимает HTTP-обработчик с реестром плагинов и
// зарегистрированным пользователем.
func newPluginServer(t *testing.T, plugins ...core.Plugin) (*testEnvWithAuth, *core.Registry) {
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
	authService := newTestAuthService(t, pool)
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
	corehttp.NewHandler(accountsService, registry, authService, logger).Routes(router)

	ctx := context.Background()
	email := fmt.Sprintf("plugins-%d@test.local", time.Now().UnixNano())
	pair, err := authService.Register(ctx, auth.RegisterParams{
		Email:    email,
		Password: "plugins-password-1",
	})
	if err != nil {
		t.Fatalf("register test user: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		codes := make([]string, 0, len(plugins))
		for _, plugin := range plugins {
			codes = append(codes, plugin.Code())
		}
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM workspaces WHERE owner_id = $1`, pair.User.ID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM plugins WHERE code = ANY($1)`, codes)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM users WHERE id = $1`, pair.User.ID)
	})

	return &testEnvWithAuth{
		handler:     router,
		pool:        pool,
		service:     accountsService,
		authService: authService,
		token:       pair.Token,
		userID:      pair.User.ID,
		workspaceID: pair.User.WorkspaceID,
	}, registry
}

// TestListPlugins проверяет выдачу каталога плагинов для текущего кабинета.
func TestListPlugins(t *testing.T) {
	env, _ := newPluginServer(t, &stubPlugin{code: "stub_list"})

	resp := do(t, env.handler, http.MethodGet, "/api/v1/plugins", env.token, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}

	var payload struct {
		WorkspaceID string `json:"workspace_id"`
		Plugins     []struct {
			Code       string `json:"code"`
			Version    string `json:"version"`
			Registered bool   `json:"registered"`
			IsPublic   bool   `json:"is_public"`
			Enabled    bool   `json:"enabled"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if payload.WorkspaceID != env.workspaceID {
		t.Errorf("workspace_id = %q, want %q", payload.WorkspaceID, env.workspaceID)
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
		if !item.IsPublic {
			t.Error("plugin registered at startup must be public")
		}
		if item.Version != "2.1.0" {
			t.Errorf("version = %q, want 2.1.0", item.Version)
		}
	}
	if !found {
		t.Fatalf("plugin stub_list not present in the catalog: %+v", payload.Plugins)
	}
}

// TestListPluginsExcludesForeignPrivate проверяет, что приватный плагин,
// подключённый только чужому кабинету, не виден.
func TestListPluginsExcludesForeignPrivate(t *testing.T) {
	private := &stubPlugin{code: "stub_private"}
	env, registry := newPluginServer(t, private)

	// Делаем плагин приватным и подключаем его ДРУГОМУ рабочему пространству.
	ctx := context.Background()
	if _, err := env.pool.Exec(ctx,
		`UPDATE plugins SET is_public = false WHERE code = $1`, private.Code()); err != nil {
		t.Fatalf("make plugin private: %v", err)
	}

	other := newTestServer(t)
	if _, err := registry.EnablePlugin(ctx, core.EnablePluginParams{
		WorkspaceID: other.workspaceID,
		PluginCode:  private.Code(),
		Config:      []byte(`{}`),
	}); err != nil {
		t.Fatalf("enable for other workspace: %v", err)
	}

	resp := do(t, env.handler, http.MethodGet, "/api/v1/plugins", env.token, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
	}

	if strings.Contains(resp.Body.String(), "stub_private") {
		t.Errorf("private plugin of another workspace must not be listed, body = %s", resp.Body.String())
	}
}

// TestEnablePlugin проверяет включение плагина с конфигом и expires_at.
func TestEnablePlugin(t *testing.T) {
	env, _ := newPluginServer(t, &stubPlugin{code: "stub_enable"})

	expiresAt := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	resp := do(t, env.handler, http.MethodPost, "/api/v1/plugins/stub_enable/enable", env.token,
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

	// Конфигурация сохранена в кабинете из токена.
	var stored []byte
	if err := env.pool.QueryRow(context.Background(), `
		SELECT wp.config
		FROM workspace_plugins AS wp
		JOIN plugins AS p ON p.id = wp.plugin_id
		WHERE wp.workspace_id = $1 AND p.code = $2`,
		env.workspaceID, "stub_enable").Scan(&stored); err != nil {
		t.Fatalf("load config: %v", err)
	}

	var parsed map[string]any
	if err := json.Unmarshal(stored, &parsed); err != nil {
		t.Fatalf("stored config is not valid JSON: %v", err)
	}
	if parsed["threshold"] != float64(7) {
		t.Errorf("stored config = %v, want threshold=7", parsed)
	}

	// Повторное включение обновляет конфигурацию.
	resp = do(t, env.handler, http.MethodPost, "/api/v1/plugins/stub_enable/enable", env.token,
		map[string]any{"config": map[string]any{"threshold": 9}})
	if resp.Code != http.StatusOK {
		t.Fatalf("second enable status = %d, body = %s", resp.Code, resp.Body.String())
	}

	if err := env.pool.QueryRow(context.Background(), `
		SELECT wp.config
		FROM workspace_plugins AS wp
		JOIN plugins AS p ON p.id = wp.plugin_id
		WHERE wp.workspace_id = $1 AND p.code = $2`,
		env.workspaceID, "stub_enable").Scan(&stored); err != nil {
		t.Fatalf("reload config: %v", err)
	}
	_ = json.Unmarshal(stored, &parsed)
	if parsed["threshold"] != float64(9) {
		t.Errorf("config after re-enable = %v, want threshold=9", parsed)
	}
}

// TestDisablePlugin проверяет выключение плагина с сохранением конфигурации.
func TestDisablePlugin(t *testing.T) {
	env, _ := newPluginServer(t, &stubPlugin{code: "stub_disable"})

	// Включаем, затем выключаем.
	resp := do(t, env.handler, http.MethodPost, "/api/v1/plugins/stub_disable/enable", env.token,
		map[string]any{"config": map[string]any{"keep": "me"}})
	if resp.Code != http.StatusOK {
		t.Fatalf("enable status = %d, body = %s", resp.Code, resp.Body.String())
	}

	resp = do(t, env.handler, http.MethodPost, "/api/v1/plugins/stub_disable/disable", env.token, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("disable status = %d, body = %s", resp.Code, resp.Body.String())
	}

	var status struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if status.Enabled {
		t.Error("plugin must be disabled after the call")
	}

	// Конфигурация сохранилась: повторное включение вернёт прежние настройки.
	var stored []byte
	if err := env.pool.QueryRow(context.Background(), `
		SELECT wp.config
		FROM workspace_plugins AS wp
		JOIN plugins AS p ON p.id = wp.plugin_id
		WHERE wp.workspace_id = $1 AND p.code = $2`,
		env.workspaceID, "stub_disable").Scan(&stored); err != nil {
		t.Fatalf("load config: %v", err)
	}

	var parsed map[string]any
	if err := json.Unmarshal(stored, &parsed); err != nil {
		t.Fatalf("stored config is not valid JSON: %v", err)
	}
	if parsed["keep"] != "me" {
		t.Errorf("config must survive disable, got %v", parsed)
	}
}

// TestEnablePluginValidation проверяет отказ на некорректных данных.
func TestEnablePluginValidation(t *testing.T) {
	rejecting := &stubPlugin{code: "stub_reject", validateErr: errors.New("config is invalid")}
	env, _ := newPluginServer(t, rejecting)

	// Плагин отклоняет конфигурацию через core.ConfigValidator — 400.
	resp := do(t, env.handler, http.MethodPost, "/api/v1/plugins/stub_reject/enable", env.token,
		map[string]any{"config": map[string]any{"bad": true}})
	if resp.Code != http.StatusBadRequest {
		t.Errorf("rejected config status = %d, want 400, body = %s", resp.Code, resp.Body.String())
	}

	// Незарегистрированный плагин — 404.
	resp = do(t, env.handler, http.MethodPost, "/api/v1/plugins/not_registered/enable", env.token,
		map[string]any{"config": map[string]any{}})
	if resp.Code != http.StatusNotFound {
		t.Errorf("unknown plugin status = %d, want 404, body = %s", resp.Code, resp.Body.String())
	}

	// Выключение неактивированного плагина — 404.
	resp = do(t, env.handler, http.MethodPost, "/api/v1/plugins/stub_reject/disable", env.token, nil)
	if resp.Code != http.StatusNotFound {
		t.Errorf("disable inactive plugin status = %d, want 404, body = %s", resp.Code, resp.Body.String())
	}
}

// TestEnablePluginMasksSecrets проверяет, что секреты не возвращаются наружу.
func TestEnablePluginMasksSecrets(t *testing.T) {
	env, _ := newPluginServer(t, &stubPlugin{code: "stub_secret"})

	const secret = "123456:SUPER-SECRET-TOKEN"

	resp := do(t, env.handler, http.MethodPost, "/api/v1/plugins/stub_secret/enable", env.token,
		map[string]any{"config": map[string]any{"bot_token": secret, "chat_id": "-100"}})
	if resp.Code != http.StatusOK {
		t.Fatalf("enable status = %d, body = %s", resp.Code, resp.Body.String())
	}

	if strings.Contains(resp.Body.String(), secret) {
		t.Errorf("response must not leak bot_token, body = %s", resp.Body.String())
	}

	// Список плагинов тоже маскирует секрет.
	resp = do(t, env.handler, http.MethodGet, "/api/v1/plugins", env.token, nil)
	if strings.Contains(resp.Body.String(), secret) {
		t.Errorf("plugin list must not leak bot_token, body = %s", resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "****") {
		t.Errorf("secret must be masked, body = %s", resp.Body.String())
	}

	// В БД при этом хранится настоящее значение — маскируется только вывод API.
	var stored []byte
	if err := env.pool.QueryRow(context.Background(), `
		SELECT wp.config
		FROM workspace_plugins AS wp
		JOIN plugins AS p ON p.id = wp.plugin_id
		WHERE wp.workspace_id = $1 AND p.code = $2`,
		env.workspaceID, "stub_secret").Scan(&stored); err != nil {
		t.Fatalf("load config: %v", err)
	}
	if !strings.Contains(string(stored), secret) {
		t.Errorf("stored config must retain the real value, got %s", stored)
	}
}

// TestPluginsRequireAuth проверяет, что ручки плагинов защищены.
func TestPluginsRequireAuth(t *testing.T) {
	env, _ := newPluginServer(t, &stubPlugin{code: "stub_auth"})

	routes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/plugins"},
		{http.MethodPost, "/api/v1/plugins/stub_auth/enable"},
		{http.MethodPost, "/api/v1/plugins/stub_auth/disable"},
	}

	for _, route := range routes {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			resp := do(t, env.handler, route.method, route.path, "", nil)
			if resp.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", resp.Code)
			}
		})
	}
}

// testJWTSecret — секрет подписи токенов в тестах (>= 32 байт).
const testJWTSecret = "test-secret-key-for-jwt-signing-0123456789"

// newTestAuthService создаёт сервис авторизации для тестов.
func newTestAuthService(t *testing.T, pool *pgxpool.Pool) *auth.Service {
	t.Helper()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	service, err := auth.NewService(pool, auth.Config{
		JWTSecret: testJWTSecret,
		TokenTTL:  time.Hour,
	}, logger)
	if err != nil {
		t.Fatalf("create auth service: %v", err)
	}

	return service
}
