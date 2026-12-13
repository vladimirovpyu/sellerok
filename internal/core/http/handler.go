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

	"github.com/sellerok/sellerok/internal/core/accounts"
	"github.com/sellerok/sellerok/internal/core/marketplace"
)

// maxRequestBody ограничивает размер тела запроса: защита от исчерпания памяти.
const maxRequestBody = 1 << 20 // 1 MiB

// Handler держит зависимости HTTP-слоя.
type Handler struct {
	accounts *accounts.Service
	logger   *slog.Logger
}

// NewHandler создаёт HTTP-обработчик ядра.
func NewHandler(accountsService *accounts.Service, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}

	return &Handler{accounts: accountsService, logger: logger}
}

// Routes регистрирует маршруты ядра в переданном роутере.
func (h *Handler) Routes(router chi.Router) {
	router.Route("/api/v1", func(r chi.Router) {
		r.Post("/workspaces", h.createWorkspace)
		r.Post("/workspaces/{workspaceID}/connections", h.createConnection)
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
func (h *Handler) createWorkspace(w http.ResponseWriter, r *http.Request) {
	var req createWorkspaceRequest
	if err := decodeJSON(w, r, &req); err != nil {
		h.writeError(w, r, err)

		return
	}

	workspace, err := h.accounts.CreateWorkspace(r.Context(), accounts.CreateWorkspaceParams{
		Name:    req.Name,
		OwnerID: req.OwnerID,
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
	case errors.Is(err, accounts.ErrInvalidInput):
		return http.StatusBadRequest, "invalid_input"
	case errors.Is(err, accounts.ErrSlugTaken):
		return http.StatusConflict, "slug_taken"
	case errors.Is(err, accounts.ErrMarketplaceConnected):
		return http.StatusConflict, "marketplace_already_connected"
	case errors.Is(err, accounts.ErrNotFound):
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
