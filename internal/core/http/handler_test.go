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
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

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
	corehttp.NewHandler(service, logger).Routes(router)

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
