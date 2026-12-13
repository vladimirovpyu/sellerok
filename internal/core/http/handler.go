// Package corehttp содержит HTTP-слой ядра: маршрутизацию и обработчики
// базовых API-ручек управления кабинетами.
//
// Имя пакета — corehttp, а не http: иначе он конфликтовал бы со стандартным
// пакетом net/http, который здесь активно используется.
//
// Слой тонкий: он отвечает только за разбор запроса, валидацию формата и
// преобразование доменных ошибок в HTTP-коды. Бизнес-логика живёт в сервисах
// (SPEC.md, раздел 3).
package corehttp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/sellerok/sellerok/internal/core"
	"github.com/sellerok/sellerok/internal/core/accounts"
	"github.com/sellerok/sellerok/internal/core/auth"
	"github.com/sellerok/sellerok/internal/core/marketplace"
)

// maxRequestBody ограничивает размер тела запроса: защита от исчерпания памяти.
const maxRequestBody = 1 << 20 // 1 MiB

// Handler держит зависимости HTTP-слоя.
type Handler struct {
	accounts *accounts.Service
	registry *core.Registry
	auth     *auth.Service
	logger   *slog.Logger
}

// NewHandler создаёт HTTP-обработчик ядра.
//
// registry и authService могут быть nil: в этом случае не монтируются
// соответствующие группы ручек (управление плагинами и защищённые маршруты),
// что позволяет запускать ядро в урезанной конфигурации и в тестах.
func NewHandler(
	accountsService *accounts.Service,
	registry *core.Registry,
	authService *auth.Service,
	logger *slog.Logger,
) *Handler {
	if logger == nil {
		logger = slog.Default()
	}

	return &Handler{
		accounts: accountsService,
		registry: registry,
		auth:     authService,
		logger:   logger,
	}
}

// Routes регистрирует маршруты ядра в переданном роутере.
//
// Публичными остаются только healthz и ручки авторизации. Все операции с
// кабинетами защищены JWT, а workspace_id берётся из подписанного токена:
// клиент не может подменить чужой идентификатор в URL (SPEC.md, раздел 3).
func (h *Handler) Routes(router chi.Router) {
	router.Route("/api/v1", func(r chi.Router) {
		// Публичные ручки авторизации.
		if h.auth != nil {
			h.registerAuthRoutes(r)
		}

		// Защищённые маршруты.
		r.Group(func(protected chi.Router) {
			if h.auth != nil {
				protected.Use(h.requireAuth)
			}

			// Ручки, работающие с «текущим» кабинетом: workspace_id из токена.
			protected.Post("/workspaces", h.createWorkspace)
			protected.Get("/connections", h.listConnections)
			protected.Post("/connections", h.createConnectionForCurrentWorkspace)
			protected.Get("/plugins", h.listCurrentWorkspacePlugins)
			protected.Post("/plugins/{code}/enable", h.enableCurrentWorkspacePlugin)
			protected.Post("/plugins/{code}/disable", h.disableCurrentWorkspacePlugin)

			// Ручки с явным workspace_id в пути: сверяется с токеном.
			protected.Group(func(scoped chi.Router) {
				scoped.Use(h.requireWorkspace)

				scoped.Post("/workspaces/{workspaceID}/connections", h.createConnection)

				if h.registry != nil {
					scoped.Get("/workspaces/{workspaceID}/plugins", h.listPlugins)
					scoped.Post("/workspaces/{workspaceID}/plugins/{code}/enable", h.enablePlugin)
				}
			})
		})
	})
}

// createWorkspaceRequest — тело POST /api/v1/workspaces.
type createWorkspaceRequest struct {
	Name string `json:"name"`
	// OwnerID необязателен: при отсутствии ядро создаёт тестового пользователя
	// (MVP без JWT-авторизации).
	OwnerID string `json:"owner_id"`
}

// createWorkspaceResponse — ответ POST /api/v1/workspaces.
type createWorkspaceResponse struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Slug      string `json:"slug"`
	OwnerID   string `json:"owner_id"`
	IsActive  bool   `json:"is_active"`
	CreatedAt string `json:"created_at"`
}

// createWorkspace обрабатывает POST /api/v1/workspaces.
//
// Владелец берётся ИСКЛЮЧИТЕЛЬНО из токена: принимать owner_id из тела запроса
// нельзя, иначе пользователь создал бы кабинет, принадлежащий другому.
//
// Токен закрепляет workspace_id, выданный при регистрации, поэтому новый
// кабинет становится доступен после повторного входа. Это осознанное
// ограничение MVP: смена активного кабинета требует перевыпуска токена.
func (h *Handler) createWorkspace(w http.ResponseWriter, r *http.Request) {
	var req createWorkspaceRequest
	if err := decodeJSON(w, r, &req); err != nil {
		h.writeError(w, r, err)

		return
	}

	claims, ok := claimsFromContext(r.Context())
	if !ok {
		h.writeAuthError(w, r, auth.ErrInvalidToken)

		return
	}

	workspace, err := h.accounts.CreateWorkspace(r.Context(), accounts.CreateWorkspaceParams{
		Name: req.Name,
		// Владелец — только текущий пользователь из подписанного токена.
		OwnerID: claims.UserID,
	})
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	h.writeJSON(w, r, http.StatusCreated, createWorkspaceResponse{
		ID:        workspace.ID,
		Name:      workspace.Name,
		Slug:      workspace.Slug,
		OwnerID:   workspace.OwnerID,
		IsActive:  workspace.IsActive,
		CreatedAt: workspace.CreatedAt.UTC().Format(time.RFC3339),
	})
}

// createConnectionRequest — тело POST /api/v1/workspaces/{id}/connections.
type createConnectionRequest struct {
	Marketplace  string `json:"marketplace"`
	Title        string `json:"title"`
	ClientID     string `json:"client_id"`
	APIKey       string `json:"api_key"`
	ClientSecret string `json:"client_secret"`
}

// createConnectionResponse — ответ с подключением. Секреты не возвращаются:
// только отпечаток ключа, по которому пользователь может сверить, что сохранено.
type createConnectionResponse struct {
	ID             string `json:"id"`
	WorkspaceID    string `json:"workspace_id"`
	Marketplace    string `json:"marketplace"`
	Title          string `json:"title"`
	ClientID       string `json:"client_id"`
	Status         string `json:"status"`
	KeyFingerprint string `json:"key_fingerprint"`
	SyncCursors    int    `json:"sync_cursors_created"`
}

// createConnection обрабатывает POST /api/v1/workspaces/{id}/connections.
func (h *Handler) createConnection(w http.ResponseWriter, r *http.Request) {
	workspaceID := strings.TrimSpace(chi.URLParam(r, "workspaceID"))
	if _, err := uuid.Parse(workspaceID); err != nil {
		h.writeError(w, r, fmt.Errorf("%w: workspace id must be a valid UUID", accounts.ErrInvalidInput))

		return
	}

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
		// CreateConnection всегда создаёт курсоры для orders и stocks.
		SyncCursors: 2,
	})
}

// errorResponse — единый формат ошибки API.
type errorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// writeError преобразует доменную ошибку в HTTP-ответ.
// Детали внутренних сбоев наружу не раскрываются: клиент получает общий текст,
// а полный текст уходит в лог.
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	status, code := statusForError(err)

	if status >= http.StatusInternalServerError {
		h.logger.ErrorContext(r.Context(), "request failed",
			slog.String("error", err.Error()),
			slog.String("path", r.URL.Path),
		)
	}

	message := err.Error()
	if status >= http.StatusInternalServerError {
		message = "internal server error"
	}

	h.writeJSON(w, r, status, errorResponse{Error: message, Code: code})
}

// statusForError отображает доменные ошибки в HTTP-статусы и машинные коды.
func statusForError(err error) (int, string) {
	switch {
	// Ошибки авторизации.
	case errors.Is(err, auth.ErrInvalidToken), errors.Is(err, auth.ErrInvalidCredentials):
		return http.StatusUnauthorized, "unauthorized"
	case errors.Is(err, auth.ErrEmailTaken):
		return http.StatusConflict, "email_taken"
	case errors.Is(err, auth.ErrUserDisabled):
		return http.StatusForbidden, "user_disabled"
	case errors.Is(err, auth.ErrInvalidInput):
		return http.StatusBadRequest, "invalid_input"

	// Ошибки кабинетов и плагинов.
	case errors.Is(err, accounts.ErrInvalidInput), errors.Is(err, core.ErrInvalidPluginConfig):
		return http.StatusBadRequest, "invalid_input"
	case errors.Is(err, accounts.ErrSlugTaken):
		return http.StatusConflict, "slug_taken"
	case errors.Is(err, accounts.ErrMarketplaceConnected):
		return http.StatusConflict, "marketplace_already_connected"
	case errors.Is(err, accounts.ErrNotFound),
		errors.Is(err, core.ErrWorkspaceNotFound),
		errors.Is(err, core.ErrPluginNotRegistered),
		errors.Is(err, core.ErrPluginNotAvailable):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, accounts.ErrEncryptionUnavailable):
		return http.StatusServiceUnavailable, "encryption_unavailable"
	default:
		return http.StatusInternalServerError, "internal_error"
	}
}

// writeJSON сериализует ответ и пишет его с указанным статусом.
func (h *Handler) writeJSON(w http.ResponseWriter, r *http.Request, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(payload); err != nil {
		// Заголовки уже отправлены: остаётся только зафиксировать сбой в логе.
		h.logger.ErrorContext(r.Context(), "failed to encode response",
			slog.String("error", err.Error()),
			slog.String("path", r.URL.Path),
		)
	}
}

// decodeJSON читает тело запроса как JSON с ограничением размера.
// Неизвестные поля игнорируются, пустое тело — ошибка формата.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)

	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: request body is required", accounts.ErrInvalidInput)
		}

		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return fmt.Errorf("%w: request body exceeds %d bytes", accounts.ErrInvalidInput, maxRequestBody)
		}

		return fmt.Errorf("%w: malformed JSON body: %v", accounts.ErrInvalidInput, err)
	}

	// Второй Decode должен вернуть io.EOF: иначе в теле есть лишние данные.
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: request body must contain a single JSON object", accounts.ErrInvalidInput)
	}

	return nil
}

// Утверждение, что поддерживаемые маркетплейсы не разъезжаются с типом Kind.
var _ = []marketplace.Kind{
	marketplace.KindOzon,
	marketplace.KindWildberries,
	marketplace.KindYandexMarket,
}

// listPlugins обрабатывает GET /api/v1/workspaces/{id}/plugins.
//
// Возвращает каталог доступных плагинов и их состояние для рабочего
// пространства: включён ли плагин, когда активирован и когда истекает.
func (h *Handler) listPlugins(w http.ResponseWriter, r *http.Request) {
	workspaceID := strings.TrimSpace(chi.URLParam(r, "workspaceID"))
	if _, err := uuid.Parse(workspaceID); err != nil {
		h.writeError(w, r, fmt.Errorf("%w: workspace id must be a valid UUID", accounts.ErrInvalidInput))

		return
	}

	statuses, err := h.registry.ListPlugins(r.Context(), workspaceID)
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	// Конфигурация может содержать секреты (bot_token), поэтому маскируем
	// известные секретные поля перед отдачей наружу.
	for index := range statuses {
		statuses[index].Config = maskConfigSecrets(statuses[index].Config)
	}

	h.writeJSON(w, r, http.StatusOK, map[string]any{
		"workspace_id": workspaceID,
		"plugins":      statuses,
	})
}

// enablePluginRequest — тело POST /api/v1/workspaces/{id}/plugins/{code}/enable.
type enablePluginRequest struct {
	// Config — произвольная JSON-конфигурация плагина. Ядро не знает её схемы:
	// проверка делегируется самому плагину через core.ConfigValidator.
	Config json.RawMessage `json:"config"`
	// ExpiresAt — необязательный момент автоматического отключения (RFC3339).
	ExpiresAt *time.Time `json:"expires_at"`
	// ActivatedBy — необязательный идентификатор пользователя.
	ActivatedBy string `json:"activated_by"`
}

// enablePlugin обрабатывает POST /api/v1/workspaces/{id}/plugins/{code}/enable.
func (h *Handler) enablePlugin(w http.ResponseWriter, r *http.Request) {
	workspaceID := strings.TrimSpace(chi.URLParam(r, "workspaceID"))
	if _, err := uuid.Parse(workspaceID); err != nil {
		h.writeError(w, r, fmt.Errorf("%w: workspace id must be a valid UUID", accounts.ErrInvalidInput))

		return
	}

	code := strings.TrimSpace(chi.URLParam(r, "code"))
	if code == "" {
		h.writeError(w, r, fmt.Errorf("%w: plugin code is required", accounts.ErrInvalidInput))

		return
	}

	// Тело необязательно: включение без конфигурации допустимо, если плагин
	// умеет работать со значениями по умолчанию.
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
		ActivatedBy: req.ActivatedBy,
	})
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	status.Config = maskConfigSecrets(status.Config)

	h.writeJSON(w, r, http.StatusOK, status)
}

// secretConfigKeys — поля конфигурации, которые не должны покидать сервер.
var secretConfigKeys = map[string]struct{}{
	"bot_token":     {},
	"api_key":       {},
	"api_secret":    {},
	"token":         {},
	"password":      {},
	"client_secret": {},
}

// maskConfigSecrets заменяет значения секретных полей на маску.
//
// Конфигурация плагина — произвольный JSON, поэтому обходим объект верхнего
// уровня и маскируем значения по списку известных секретных имён. При ошибке
// разбора возвращается пустой объект: лучше не показать ничего, чем раскрыть
// секрет.
func maskConfigSecrets(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}

	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return json.RawMessage(`{}`)
	}

	for key := range parsed {
		if _, secret := secretConfigKeys[strings.ToLower(key)]; secret {
			parsed[key] = "****"
		}
	}

	masked, err := json.Marshal(parsed)
	if err != nil {
		return json.RawMessage(`{}`)
	}

	return masked
}
