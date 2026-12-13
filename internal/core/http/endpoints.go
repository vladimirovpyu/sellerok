package corehttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core"
	"github.com/sellerok/sellerok/internal/core/accounts"
)

// listConnectionsResponse — ответ GET /api/v1/connections.
type listConnectionsResponse struct {
	WorkspaceID string                 `json:"workspace_id"`
	Connections []connectionWithStatus `json:"connections"`
}

// connectionWithStatus — подключение кабинета вместе со статусами синхронизации.
//
// Секреты (api_key, client_secret) НЕ возвращаются: наружу отдаётся только
// отпечаток ключа, по которому пользователь может сверить, что сохранено.
type connectionWithStatus struct {
	ID             string `json:"id"`
	Marketplace    string `json:"marketplace"`
	Title          string `json:"title"`
	ClientID       string `json:"client_id,omitempty"`
	Status         string `json:"status"`
	KeyFingerprint string `json:"key_fingerprint"`
	CreatedAt      string `json:"created_at"`
	// Sync — состояние курсоров синхронизации по сущностям.
	Sync []syncCursorStatus `json:"sync"`
}

// syncCursorStatus — состояние одного курсора синхронизации.
type syncCursorStatus struct {
	Entity string `json:"entity"`
	Status string `json:"status"`
	// LastError заполнен, когда синхронизация завершилась ошибкой.
	LastError *string `json:"last_error,omitempty"`
	// LastSyncedAt — момент последнего успешного прохода.
	LastSyncedAt *string `json:"last_synced_at,omitempty"`
	FailureCount int     `json:"failure_count"`
	ItemsOps     int64   `json:"items_processed"`
}

// connectionReader — потребительский интерфейс к БД (SPEC.md, раздел 3.2).
type connectionReader interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// listConnections обрабатывает GET /api/v1/connections.
//
// Рабочее пространство берётся из токена, поэтому клиент всегда видит только
// свои кабинеты.
func (h *Handler) listConnections(w http.ResponseWriter, r *http.Request) {
	workspaceID, ok := workspaceIDFromContext(r.Context())
	if !ok {
		h.writeAuthError(w, r, errAuthUnavailable)

		return
	}

	connections, err := loadConnections(r.Context(), h.accounts.DB(), workspaceID)
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	h.writeJSON(w, r, http.StatusOK, listConnectionsResponse{
		WorkspaceID: workspaceID,
		Connections: connections,
	})
}

// loadConnections читает подключения и их курсоры синхронизации.
//
// Курсоры собираются отдельным запросом и раскладываются по подключениям в
// памяти: это дешевле, чем join с агрегацией JSON, и не требует парсинга.
func loadConnections(ctx context.Context, db *pgxpool.Pool, workspaceID string) ([]connectionWithStatus, error) {
	if db == nil {
		return nil, fmt.Errorf("http: database is not configured")
	}

	const connectionsQuery = `
		SELECT id, marketplace, title, coalesce(client_id, ''), status, key_fingerprint, created_at
		FROM marketplace_connections
		WHERE workspace_id = $1 AND deleted_at IS NULL
		ORDER BY created_at DESC`

	rows, err := db.Query(ctx, connectionsQuery, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("http: list connections: %w", err)
	}
	defer rows.Close()

	connections := make([]connectionWithStatus, 0, 4)
	index := make(map[string]int, 4)

	for rows.Next() {
		var (
			connection connectionWithStatus
			createdAt  time.Time
		)
		if err := rows.Scan(
			&connection.ID, &connection.Marketplace, &connection.Title,
			&connection.ClientID, &connection.Status, &connection.KeyFingerprint, &createdAt,
		); err != nil {
			return nil, fmt.Errorf("http: scan connection: %w", err)
		}

		connection.CreatedAt = createdAt.UTC().Format(time.RFC3339)
		connection.Sync = make([]syncCursorStatus, 0, 2)

		index[connection.ID] = len(connections)
		connections = append(connections, connection)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("http: iterate connections: %w", err)
	}

	if len(connections) == 0 {
		return connections, nil
	}

	const cursorsQuery = `
		SELECT connection_id, entity, status, last_error, last_synced_at,
		       failure_count, items_processed
		FROM sync_cursors
		WHERE workspace_id = $1
		ORDER BY entity`

	cursorRows, err := db.Query(ctx, cursorsQuery, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("http: list sync cursors: %w", err)
	}
	defer cursorRows.Close()

	for cursorRows.Next() {
		var (
			connectionID string
			cursor       syncCursorStatus
			lastSyncedAt *time.Time
		)
		if err := cursorRows.Scan(
			&connectionID, &cursor.Entity, &cursor.Status, &cursor.LastError,
			&lastSyncedAt, &cursor.FailureCount, &cursor.ItemsOps,
		); err != nil {
			return nil, fmt.Errorf("http: scan sync cursor: %w", err)
		}

		if lastSyncedAt != nil {
			formatted := lastSyncedAt.UTC().Format(time.RFC3339)
			cursor.LastSyncedAt = &formatted
		}

		if position, ok := index[connectionID]; ok {
			connections[position].Sync = append(connections[position].Sync, cursor)
		}
	}

	if err := cursorRows.Err(); err != nil {
		return nil, fmt.Errorf("http: iterate sync cursors: %w", err)
	}

	return connections, nil
}

// createConnectionForCurrentWorkspace обрабатывает POST /api/v1/connections,
// беря рабочее пространство из токена.
func (h *Handler) createConnectionForCurrentWorkspace(w http.ResponseWriter, r *http.Request) {
	workspaceID, ok := workspaceIDFromContext(r.Context())
	if !ok {
		h.writeAuthError(w, r, errAuthUnavailable)

		return
	}

	h.createConnectionInWorkspace(w, r, workspaceID)
}

// createConnectionInWorkspace — общая реализация создания подключения.
func (h *Handler) createConnectionInWorkspace(w http.ResponseWriter, r *http.Request, workspaceID string) {
	var req createConnectionRequest
	if err := decodeJSON(w, r, &req); err != nil {
		h.writeError(w, r, err)

		return
	}

	connection, err := h.accounts.CreateConnection(r.Context(), accounts.CreateConnectionParams{
		WorkspaceID:  workspaceID,
		Marketplace:  req.Marketplace,
		Title:        req.Title,
		ClientID:     req.ClientID,
		APIKey:       req.APIKey,
		ClientSecret: req.ClientSecret,
	})
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	h.writeJSON(w, r, http.StatusCreated, createConnectionResponse{
		ID:             connection.ID,
		WorkspaceID:    connection.WorkspaceID,
		Marketplace:    connection.Marketplace,
		Title:          connection.Title,
		ClientID:       connection.ClientID,
		Status:         connection.Status,
		KeyFingerprint: connection.KeyFingerprint,
		SyncCursors:    2,
	})
}

// listCurrentWorkspacePlugins обрабатывает GET /api/v1/plugins.
//
// Возвращает плагины, видимые текущему кабинету: публичные (is_public = true)
// плюс уже подключённые этому рабочему пространству — так клиент видит свои
// кастомные модули, но не чужие приватные.
func (h *Handler) listCurrentWorkspacePlugins(w http.ResponseWriter, r *http.Request) {
	workspaceID, ok := workspaceIDFromContext(r.Context())
	if !ok {
		h.writeAuthError(w, r, errAuthUnavailable)

		return
	}

	h.listPluginsForWorkspace(w, r, workspaceID)
}

// listPluginsForWorkspace — общая реализация выдачи каталога плагинов.
func (h *Handler) listPluginsForWorkspace(w http.ResponseWriter, r *http.Request, workspaceID string) {
	if h.registry == nil {
		h.writeError(w, r, errPluginsUnavailable)

		return
	}

	statuses, err := h.registry.ListPlugins(r.Context(), workspaceID)
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	// Оставляем публичные плагины и те, что уже подключены этому кабинету.
	visible := make([]core.PluginStatus, 0, len(statuses))
	for _, status := range statuses {
		if status.IsPublic || status.Enabled || status.Config != nil {
			status.Config = maskConfigSecrets(status.Config)
			visible = append(visible, status)
		}
	}

	h.writeJSON(w, r, http.StatusOK, map[string]any{
		"workspace_id": workspaceID,
		"plugins":      visible,
	})
}

// errPluginsUnavailable — реестр плагинов не сконфигурирован.
var errPluginsUnavailable = errors.New("plugins: registry is not configured")

// enableCurrentWorkspacePlugin обрабатывает POST /api/v1/plugins/{code}/enable.
func (h *Handler) enableCurrentWorkspacePlugin(w http.ResponseWriter, r *http.Request) {
	workspaceID, ok := workspaceIDFromContext(r.Context())
	if !ok {
		h.writeAuthError(w, r, errAuthUnavailable)

		return
	}

	h.enablePluginForWorkspace(w, r, workspaceID)
}

// enablePluginForWorkspace — общая реализация включения плагина.
func (h *Handler) enablePluginForWorkspace(w http.ResponseWriter, r *http.Request, workspaceID string) {
	if h.registry == nil {
		h.writeError(w, r, errPluginsUnavailable)

		return
	}

	code := strings.TrimSpace(chi.URLParam(r, "code"))
	if code == "" {
		h.writeError(w, r, fmt.Errorf("%w: plugin code is required", accounts.ErrInvalidInput))

		return
	}

	// Тело необязательно: плагин может работать со значениями по умолчанию.
	var req enablePluginRequest
	if r.ContentLength != 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			h.writeError(w, r, err)

			return
		}
	}

	status, err := h.registry.EnablePlugin(r.Context(), core.EnablePluginParams{
		WorkspaceID: workspaceID,
		PluginCode:  code,
		Config:      req.Config,
		ExpiresAt:   req.ExpiresAt,
		ActivatedBy: claimsUserID(r.Context()),
	})
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	status.Config = maskConfigSecrets(status.Config)

	h.writeJSON(w, r, http.StatusOK, status)
}

// disableCurrentWorkspacePlugin обрабатывает POST /api/v1/plugins/{code}/disable.
//
// Плагин не удаляется: конфигурация сохраняется, снимается только флаг
// is_enabled, поэтому повторное включение вернёт прежние настройки.
func (h *Handler) disableCurrentWorkspacePlugin(w http.ResponseWriter, r *http.Request) {
	workspaceID, ok := workspaceIDFromContext(r.Context())
	if !ok {
		h.writeAuthError(w, r, errAuthUnavailable)

		return
	}

	if h.registry == nil {
		h.writeError(w, r, errPluginsUnavailable)

		return
	}

	code := strings.TrimSpace(chi.URLParam(r, "code"))
	if code == "" {
		h.writeError(w, r, fmt.Errorf("%w: plugin code is required", accounts.ErrInvalidInput))

		return
	}

	status, err := h.registry.DisablePlugin(r.Context(), workspaceID, code)
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	status.Config = maskConfigSecrets(status.Config)

	h.writeJSON(w, r, http.StatusOK, status)
}

// claimsUserID возвращает идентификатор пользователя из токена (может быть пустым).
func claimsUserID(ctx context.Context) string {
	claims, ok := claimsFromContext(ctx)
	if !ok {
		return ""
	}

	return claims.UserID
}

// requestUserWorkspace извлекает рабочее пространство из контекста для ручек,
// которым нужен только идентификатор кабинета.
func requestUserWorkspace(r *http.Request) (string, bool) {
	return workspaceIDFromContext(r.Context())
}

// Утверждения о совместимости типов.
var (
	_ connectionReader = (*pgxpool.Pool)(nil)
	_                  = json.Marshal
	_                  = uuid.Nil
)
