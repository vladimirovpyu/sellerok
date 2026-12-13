package corehttp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core"
	"github.com/sellerok/sellerok/internal/core/accounts"
	"github.com/sellerok/sellerok/internal/core/auth"
	"github.com/sellerok/sellerok/internal/core/crypto"
	corehttp "github.com/sellerok/sellerok/internal/core/http"
)

// authTestEnv — окружение с сервисом авторизации и зарегистрированным пользователем.
type authTestEnv struct {
	handler     http.Handler
	pool        *pgxpool.Pool
	authService *auth.Service
	token       string
	userID      string
	workspaceID string
	email       string
}

// newAuthTestEnv поднимает роутер с авторизацией и регистрирует пользователя.
func newAuthTestEnv(t *testing.T) *authTestEnv {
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

	// Реестр обязателен: без него не монтируются маршруты плагинов, и проверка
	// доступа к чужому рабочему пространству на этих ручках была бы невозможна.
	registry := core.NewRegistry(pool, logger)
	router := chi.NewRouter()
	corehttp.NewHandler(accountsService, registry, authService, logger).Routes(router)

	ctx := context.Background()
	email := fmt.Sprintf("mw-%d@test.local", time.Now().UnixNano())
	pair, err := authService.Register(ctx, auth.RegisterParams{
		Email:    email,
		Password: "middleware-password-1",
	})
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	env := &authTestEnv{
		handler:     router,
		pool:        pool,
		authService: authService,
		token:       pair.Token,
		userID:      pair.User.ID,
		workspaceID: pair.User.WorkspaceID,
		email:       email,
	}

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM workspaces WHERE owner_id = $1`, pair.User.ID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM users WHERE id = $1`, pair.User.ID)
	})

	return env
}

// requestWithToken выполняет запрос с указанным токеном (пустой — без заголовка).
func requestWithToken(t *testing.T, handler http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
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

// TestProtectedRoutesRequireToken проверяет, что без токена доступа нет.
func TestProtectedRoutesRequireToken(t *testing.T) {
	env := newAuthTestEnv(t)

	protected := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/connections"},
		{http.MethodPost, "/api/v1/connections"},
		{http.MethodGet, "/api/v1/plugins"},
		{http.MethodGet, "/api/v1/auth/me"},
		{http.MethodPost, "/api/v1/workspaces"},
	}

	for _, route := range protected {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			resp := requestWithToken(t, env.handler, route.method, route.path, "", nil)
			if resp.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401, body = %s", resp.Code, resp.Body.String())
			}
			if got := resp.Header().Get("WWW-Authenticate"); got == "" {
				t.Error("401 response must include WWW-Authenticate header")
			}
		})
	}
}

// TestMalformedAuthorizationHeaderRejected проверяет разбор заголовка.
func TestMalformedAuthorizationHeaderRejected(t *testing.T) {
	env := newAuthTestEnv(t)

	headers := []string{
		"token-without-scheme",
		"Basic dXNlcjpwYXNz",
		"Bearer",
		"Bearer ",
		"Bearer not-a-jwt",
	}

	for _, header := range headers {
		t.Run(header, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/connections", nil)
			req.Header.Set("Authorization", header)

			recorder := httptest.NewRecorder()
			env.handler.ServeHTTP(recorder, req)

			if recorder.Code != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401 for header %q", recorder.Code, header)
			}
		})
	}
}

// TestWorkspaceIdCannotBeSpoofed — ключевая проверка Шага 5: клиент с валидным
// токеном НЕ должен получить доступ к чужому рабочему пространству, подставив
// его идентификатор в URL.
func TestWorkspaceIdCannotBeSpoofed(t *testing.T) {
	victim := newAuthTestEnv(t)
	attacker := newAuthTestEnv(t)

	if victim.workspaceID == attacker.workspaceID {
		t.Fatal("test setup error: workspaces must differ")
	}

	// Жертва создаёт подключение с секретом.
	resp := requestWithToken(t, victim.handler, http.MethodPost, "/api/v1/connections",
		victim.token, map[string]any{
			"marketplace": "ozon",
			"title":       "Кабинет жертвы",
			"client_id":   "victim-client",
			"api_key":     "victim-secret-api-key",
		})
	if resp.Code != http.StatusCreated {
		t.Fatalf("victim connection: status %d body %s", resp.Code, resp.Body.String())
	}

	// Атакующий подставляет workspace_id жертвы в URL.
	t.Run("read plugin list of another workspace", func(t *testing.T) {
		path := "/api/v1/workspaces/" + victim.workspaceID + "/plugins"
		resp := requestWithToken(t, attacker.handler, http.MethodGet, path, attacker.token, nil)

		if resp.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404 (must not reveal another workspace)", resp.Code)
		}
	})

	t.Run("create connection in another workspace", func(t *testing.T) {
		path := "/api/v1/workspaces/" + victim.workspaceID + "/connections"
		resp := requestWithToken(t, attacker.handler, http.MethodPost, path, attacker.token,
			map[string]any{
				"marketplace": "wildberries",
				"title":       "Внедрение",
				"api_key":     "attacker-key",
			})

		if resp.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404, body = %s", resp.Code, resp.Body.String())
		}

		// Никаких новых подключений у жертвы появиться не должно.
		var count int
		if err := victim.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM marketplace_connections WHERE workspace_id = $1`,
			victim.workspaceID,
		).Scan(&count); err != nil {
			t.Fatalf("count victim connections: %v", err)
		}
		if count != 1 {
			t.Errorf("victim connections = %d, want 1 (attacker must not add any)", count)
		}
	})

	t.Run("own workspace id in URL is allowed", func(t *testing.T) {
		path := "/api/v1/workspaces/" + attacker.workspaceID + "/plugins"
		resp := requestWithToken(t, attacker.handler, http.MethodGet, path, attacker.token, nil)

		if resp.Code != http.StatusOK {
			t.Errorf("status = %d, want 200 for the caller's own workspace, body = %s",
				resp.Code, resp.Body.String())
		}
	})
}

// TestConnectionsListOnlyShowsOwnWorkspace проверяет, что список подключений
// изолирован по рабочему пространству из токена.
func TestConnectionsListOnlyShowsOwnWorkspace(t *testing.T) {
	victim := newAuthTestEnv(t)
	attacker := newAuthTestEnv(t)

	// По подключению на каждого.
	for _, env := range []*authTestEnv{victim, attacker} {
		resp := requestWithToken(t, env.handler, http.MethodPost, "/api/v1/connections",
			env.token, map[string]any{
				"marketplace": "ozon",
				"title":       "Кабинет",
				"api_key":     "key-" + env.userID,
			})
		if resp.Code != http.StatusCreated {
			t.Fatalf("create connection: status %d body %s", resp.Code, resp.Body.String())
		}
	}

	resp := requestWithToken(t, attacker.handler, http.MethodGet, "/api/v1/connections", attacker.token, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("list connections: status %d body %s", resp.Code, resp.Body.String())
	}

	var payload struct {
		WorkspaceID string `json:"workspace_id"`
		Connections []struct {
			Title          string `json:"title"`
			KeyFingerprint string `json:"key_fingerprint"`
			Sync           []struct {
				Entity string `json:"entity"`
				Status string `json:"status"`
			} `json:"sync"`
		} `json:"connections"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if payload.WorkspaceID != attacker.workspaceID {
		t.Errorf("workspace_id = %q, want %q", payload.WorkspaceID, attacker.workspaceID)
	}
	if len(payload.Connections) != 1 {
		t.Fatalf("connections = %d, want 1 (only own)", len(payload.Connections))
	}

	// Ключи наружу не отдаются: только отпечаток.
	if bytes.Contains(resp.Body.Bytes(), []byte("key-"+attacker.userID)) {
		t.Error("response must not contain the raw API key")
	}
	if payload.Connections[0].KeyFingerprint == "" {
		t.Error("key_fingerprint must be present")
	}

	// Курсоры orders и stocks должны присутствовать со статусом idle.
	if len(payload.Connections[0].Sync) != 2 {
		t.Fatalf("sync cursors = %d, want 2", len(payload.Connections[0].Sync))
	}

	entities := map[string]string{}
	for _, cursor := range payload.Connections[0].Sync {
		entities[cursor.Entity] = cursor.Status
	}
	if entities["orders"] != "idle" || entities["stocks"] != "idle" {
		t.Errorf("sync statuses = %v, want orders/stocks idle", entities)
	}
}

// TestConnectionsRequireAuth проверяет, что список подключений защищён.
func TestConnectionsRequireAuth(t *testing.T) {
	env := newAuthTestEnv(t)

	resp := requestWithToken(t, env.handler, http.MethodGet, "/api/v1/connections", "", nil)
	if resp.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.Code)
	}
}

// TestRegisterAndLoginEndpoints проверяет HTTP-ручки авторизации.
func TestRegisterAndLoginEndpoints(t *testing.T) {
	env := newAuthTestEnv(t)

	email := fmt.Sprintf("http-%d@test.local", time.Now().UnixNano())
	const password = "http-password-123"

	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = env.pool.Exec(cleanupCtx, `DELETE FROM workspaces WHERE owner_id IN (SELECT id FROM users WHERE email = $1)`, email)
		_, _ = env.pool.Exec(cleanupCtx, `DELETE FROM users WHERE email = $1`, email)
	})

	// Регистрация.
	resp := requestWithToken(t, env.handler, http.MethodPost, "/api/v1/auth/register", "",
		map[string]any{"email": email, "password": password, "full_name": "HTTP Тест"})
	if resp.Code != http.StatusCreated {
		t.Fatalf("register status = %d, body = %s", resp.Code, resp.Body.String())
	}

	var registered struct {
		Token       string `json:"token"`
		UserID      string `json:"user_id"`
		WorkspaceID string `json:"workspace_id"`
		Email       string `json:"email"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &registered); err != nil {
		t.Fatalf("decode register: %v", err)
	}

	if registered.Token == "" || registered.UserID == "" || registered.WorkspaceID == "" {
		t.Fatalf("register response incomplete: %+v", registered)
	}
	if bytes.Contains(resp.Body.Bytes(), []byte(password)) {
		t.Error("response must not contain the password")
	}

	// Вход.
	resp = requestWithToken(t, env.handler, http.MethodPost, "/api/v1/auth/login", "",
		map[string]any{"email": email, "password": password})
	if resp.Code != http.StatusOK {
		t.Fatalf("login status = %d, body = %s", resp.Code, resp.Body.String())
	}

	// /auth/me с полученным токеном.
	resp = requestWithToken(t, env.handler, http.MethodGet, "/api/v1/auth/me", registered.Token, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("me status = %d, body = %s", resp.Code, resp.Body.String())
	}

	var me struct {
		UserID      string `json:"user_id"`
		WorkspaceID string `json:"workspace_id"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &me); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if me.WorkspaceID != registered.WorkspaceID {
		t.Errorf("me.workspace_id = %q, want %q", me.WorkspaceID, registered.WorkspaceID)
	}

	// Повторная регистрация — 409.
	resp = requestWithToken(t, env.handler, http.MethodPost, "/api/v1/auth/register", "",
		map[string]any{"email": email, "password": password})
	if resp.Code != http.StatusConflict {
		t.Errorf("duplicate register status = %d, want 409", resp.Code)
	}

	// Неверный пароль — 401.
	resp = requestWithToken(t, env.handler, http.MethodPost, "/api/v1/auth/login", "",
		map[string]any{"email": email, "password": "wrong-password-123"})
	if resp.Code != http.StatusUnauthorized {
		t.Errorf("wrong password status = %d, want 401", resp.Code)
	}

	// Короткий пароль — 400.
	resp = requestWithToken(t, env.handler, http.MethodPost, "/api/v1/auth/register", "",
		map[string]any{"email": fmt.Sprintf("short-%d@test.local", time.Now().UnixNano()), "password": "short"})
	if resp.Code != http.StatusBadRequest {
		t.Errorf("short password status = %d, want 400", resp.Code)
	}
}
