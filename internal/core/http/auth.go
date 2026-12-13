package corehttp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/sellerok/sellerok/internal/core/auth"
)

// contextKey — приватный тип ключа контекста: предотвращает коллизии с ключами
// других пакетов, которые тоже могут писать в context.
type contextKey string

const (
	// claimsContextKey — ключ, под которым в контексте лежат проверенные claims.
	claimsContextKey contextKey = "auth.claims"

	// authorizationHeader — заголовок с токеном.
	authorizationHeader = "Authorization"
	// bearerPrefix — схема авторизации.
	bearerPrefix = "Bearer "
)

// authContext дополняет запрос проверенными данными токена.
type authContext struct {
	claims *auth.Claims
}

// requireAuth — middleware, требующее валидный JWT.
//
// Токен читается только из заголовка Authorization: токен в query-параметре
// попал бы в логи, историю браузера и заголовок Referer.
func (h *Handler) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.auth == nil {
			h.writeError(w, r, errAuthUnavailable)

			return
		}

		token, err := bearerToken(r)
		if err != nil {
			h.writeAuthError(w, r, err)

			return
		}

		claims, err := h.auth.ParseToken(token)
		if err != nil {
			h.writeAuthError(w, r, err)

			return
		}

		ctx := context.WithValue(r.Context(), claimsContextKey, &authContext{claims: claims})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// requireWorkspace — middleware, которое сверяет workspace_id из URL с тем,
// что записан в подписанном токене.
//
// Это ключевая защита от подмены: клиент может указать в пути любой UUID, но
// доступ получит только к своему рабочему пространству. Именно поэтому
// workspace_id берётся из токена, а не из URL.
//
// Ручки, работающие с «текущим» рабочим пространством (без ID в пути),
// используют workspaceIDFromContext.
func (h *Handler) requireWorkspace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, ok := claimsFromContext(r.Context())
		if !ok {
			h.writeAuthError(w, r, auth.ErrInvalidToken)

			return
		}

		// Значение из пути может быть как UUID, так и отсутствовать:
		// для ручек вида /api/v1/workspaces/{workspaceID}/... оно обязательно.
		pathWorkspaceID := strings.TrimSpace(chi.URLParam(r, "workspaceID"))
		if pathWorkspaceID == "" {
			next.ServeHTTP(w, r)

			return
		}

		parsed, err := uuid.Parse(pathWorkspaceID)
		if err != nil {
			h.writeError(w, r, fmt.Errorf("%w: workspace id must be a valid UUID", auth.ErrInvalidInput))

			return
		}

		// Сравнение канонических UUID: "ABC..." и "abc..." — одно и то же.
		if parsed.String() != claims.WorkspaceID {
			// Намеренно 404, а не 403: существование чужого рабочего пространства
			// не должно подтверждаться.
			h.logger.WarnContext(r.Context(), "workspace id mismatch between token and URL",
				slog.String("token_workspace_id", claims.WorkspaceID),
				slog.String("path_workspace_id", parsed.String()),
				slog.String("user_id", claims.UserID),
			)

			h.writeAuthError(w, r, errWorkspaceForbidden)

			return
		}

		next.ServeHTTP(w, r)
	})
}

// errAuthUnavailable — сервис авторизации не сконфигурирован.
var errAuthUnavailable = errors.New("auth: authorization service is not configured")

// errWorkspaceForbidden — токен не даёт доступа к запрошенному workspace.
var errWorkspaceForbidden = errors.New("workspace: not found")

// bearerToken извлекает токен из заголовка Authorization.
func bearerToken(r *http.Request) (string, error) {
	header := strings.TrimSpace(r.Header.Get(authorizationHeader))
	if header == "" {
		return "", fmt.Errorf("%w: authorization header is missing", auth.ErrInvalidToken)
	}

	// Схема сравнивается без учёта регистра: стандарт допускает "bearer".
	if len(header) < len(bearerPrefix) || !strings.EqualFold(header[:len(bearerPrefix)], bearerPrefix) {
		return "", fmt.Errorf("%w: authorization header must use the Bearer scheme", auth.ErrInvalidToken)
	}

	token := strings.TrimSpace(header[len(bearerPrefix):])
	if token == "" {
		return "", fmt.Errorf("%w: bearer token is empty", auth.ErrInvalidToken)
	}

	return token, nil
}

// claimsFromContext достаёт проверенные claims из контекста запроса.
func claimsFromContext(ctx context.Context) (*auth.Claims, bool) {
	value, ok := ctx.Value(claimsContextKey).(*authContext)
	if !ok || value == nil || value.claims == nil {
		return nil, false
	}

	return value.claims, true
}

// workspaceIDFromContext возвращает рабочее пространство из токена.
//
// Используется ручками, которые работают с «своим» кабинетом и не принимают
// workspace_id в URL: клиент физически не может выбрать чужой.
func workspaceIDFromContext(ctx context.Context) (string, bool) {
	claims, ok := claimsFromContext(ctx)
	if !ok {
		return "", false
	}

	return claims.WorkspaceID, true
}

// writeAuthError преобразует ошибки авторизации в HTTP-ответ.
func (h *Handler) writeAuthError(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusUnauthorized
	code := "unauthorized"

	if errors.Is(err, errWorkspaceForbidden) {
		status = http.StatusNotFound
		code = "not_found"
	}
	if errors.Is(err, errAuthUnavailable) {
		status = http.StatusServiceUnavailable
		code = "auth_unavailable"
	}

	// Ответ 401 обязан содержать WWW-Authenticate по RFC 6750.
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="sellerok"`)
	}

	h.writeJSON(w, r, status, errorResponse{Error: err.Error(), Code: code})
}

// registerAuthRoutes монтирует ручки авторизации.
//
// register/login публичны; me требует токен, поэтому оборачивается requireAuth.
func (h *Handler) registerAuthRoutes(r chi.Router) {
	r.Post("/auth/register", h.register)
	r.Post("/auth/login", h.login)
	r.Group(func(protected chi.Router) {
		protected.Use(h.requireAuth)
		protected.Get("/auth/me", h.me)
	})
}

// registerRequest — тело POST /api/v1/auth/register.
type registerRequest struct {
	Email         string `json:"email"`
	Password      string `json:"password"`
	FullName      string `json:"full_name"`
	WorkspaceName string `json:"workspace_name"`
}

// register обрабатывает регистрацию: создаёт пользователя с дефолтным
// рабочим пространством и возвращает JWT.
func (h *Handler) register(w http.ResponseWriter, r *http.Request) {
	if h.auth == nil {
		h.writeError(w, r, errAuthUnavailable)

		return
	}

	var req registerRequest
	if err := decodeJSON(w, r, &req); err != nil {
		h.writeError(w, r, err)

		return
	}

	pair, err := h.auth.Register(r.Context(), auth.RegisterParams{
		Email:         req.Email,
		Password:      req.Password,
		FullName:      req.FullName,
		WorkspaceName: req.WorkspaceName,
	})
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	h.writeJSON(w, r, http.StatusCreated, tokenResponse(pair))
}

// loginRequest — тело POST /api/v1/auth/login.
type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// login обрабатывает вход и возвращает JWT.
func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	if h.auth == nil {
		h.writeError(w, r, errAuthUnavailable)

		return
	}

	var req loginRequest
	if err := decodeJSON(w, r, &req); err != nil {
		h.writeError(w, r, err)

		return
	}

	pair, err := h.auth.Login(r.Context(), req.Email, req.Password)
	if err != nil {
		h.writeError(w, r, err)

		return
	}

	h.writeJSON(w, r, http.StatusOK, tokenResponse(pair))
}

// meResponse — ответ GET /api/v1/auth/me.
type meResponse struct {
	UserID      string `json:"user_id"`
	WorkspaceID string `json:"workspace_id"`
	Email       string `json:"email"`
}

// me возвращает данные текущего пользователя из токена.
//
// Ручка нужна фронтенду: после перезагрузки страницы токен есть в localStorage,
// и клиент должен узнать workspace_id, не декодируя JWT самостоятельно.
func (h *Handler) me(w http.ResponseWriter, r *http.Request) {
	claims, ok := claimsFromContext(r.Context())
	if !ok {
		h.writeAuthError(w, r, auth.ErrInvalidToken)

		return
	}

	h.writeJSON(w, r, http.StatusOK, meResponse{
		UserID:      claims.UserID,
		WorkspaceID: claims.WorkspaceID,
		Email:       claims.Email,
	})
}

// tokenResponse приводит TokenPair к виду, ожидаемому фронтендом.
//
// Поле user_id дублируется на верхнем уровне: клиенту так удобнее, а
// вложенный объект user сохранён для обратной совместимости.
func tokenResponse(pair *auth.TokenPair) map[string]any {
	return map[string]any{
		"token":        pair.Token,
		"expires_at":   pair.ExpiresAt.UTC().Format(timeLayout),
		"user_id":      pair.User.ID,
		"workspace_id": pair.User.WorkspaceID,
		"email":        pair.User.Email,
		"user": map[string]any{
			"id":           pair.User.ID,
			"email":        pair.User.Email,
			"full_name":    pair.User.FullName,
			"workspace_id": pair.User.WorkspaceID,
			"created_at":   pair.User.CreatedAt.UTC().Format(timeLayout),
		},
	}
}

// timeLayout — единый формат времени в API (RFC 3339).
const timeLayout = "2006-01-02T15:04:05Z07:00"
