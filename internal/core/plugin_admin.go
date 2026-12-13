package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Ошибки управления плагинами.
var (
	// ErrWorkspaceNotFound — рабочее пространство не существует.
	ErrWorkspaceNotFound = errors.New("core: workspace not found")
	// ErrPluginNotAvailable — плагин не зарегистрирован в каталоге БД.
	ErrPluginNotAvailable = errors.New("core: plugin is not available")
	// ErrInvalidPluginConfig — конфигурация не прошла проверку.
	ErrInvalidPluginConfig = errors.New("core: invalid plugin config")
)

// PluginStatus описывает состояние плагина для конкретного рабочего пространства.
type PluginStatus struct {
	// Code — машинный идентификатор плагина.
	Code string `json:"code"`
	// Name — отображаемое имя (из каталога БД, с откатом на реестр).
	Name string `json:"name"`
	// Version — версия.
	Version string `json:"version"`
	// Description — описание возможностей.
	Description string `json:"description"`
	// Registered — реализация присутствует в текущем бинарнике.
	Registered bool `json:"registered"`
	// IsPublic — плагин виден всем кабинетам в каталоге.
	IsPublic bool `json:"is_public"`
	// Enabled — плагин включён для рабочего пространства.
	Enabled bool `json:"enabled"`
	// Config — сохранённая конфигурация (секреты не маскируются на этом уровне).
	Config json.RawMessage `json:"config,omitempty"`
	// ExpiresAt — момент автоматического отключения, если задан.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// ActivatedAt — момент включения.
	ActivatedAt *time.Time `json:"activated_at,omitempty"`
}

// EnsureCatalog синхронизирует каталог plugins с реализациями в бинарнике.
//
// Плагины, зарегистрированные в Registry, должны присутствовать в таблице
// plugins: plugin_executions.plugin_id ссылается на неё, а workspace_plugins
// хранит активацию по этому же идентификатору. Без такой синхронизации
// включение плагина через API было бы невозможно.
func (r *Registry) EnsureCatalog(ctx context.Context) error {
	if r.db == nil {
		return fmt.Errorf("core: ensure plugin catalog: database is not configured")
	}

	for _, plugin := range r.All() {
		name := plugin.Name()
		if name == "" {
			name = plugin.Code()
		}

		description := ""
		if withDescription, ok := plugin.(PluginMetadata); ok {
			description = withDescription.Description()
		}

		version := plugin.Version()
		if version == "" {
			version = "0.1.0"
		}

		// Реестр — источник истины по метаданным реализации, поэтому имя,
		// версия и описание обновляются при каждом старте.
		//
		// is_public = true: плагины, встроенные в бинарник, показываются в
		// каталоге всем кабинетам. Приватные (заказные) модули выставляются
		// в false вручную и видны только тем, кто их уже подключил.
		const query = `
			INSERT INTO plugins (code, name, version, description, is_available, is_public)
			VALUES ($1, $2, $3, $4, true, true)
			ON CONFLICT (code) DO UPDATE SET
				name         = EXCLUDED.name,
				version      = EXCLUDED.version,
				description  = EXCLUDED.description,
				is_available = true,
				updated_at   = now()`

		if _, err := r.db.Exec(ctx, query, plugin.Code(), name, version, nullableString(description)); err != nil {
			return fmt.Errorf("core: upsert plugin %q in catalog: %w", plugin.Code(), err)
		}
	}

	r.logger.InfoContext(ctx, "plugin catalog synchronized",
		slog.Int("registered", len(r.All())))

	return nil
}

// ListPlugins возвращает все доступные плагины каталога вместе с их статусом
// для указанного рабочего пространства. Порядок детерминирован (по коду).
func (r *Registry) ListPlugins(ctx context.Context, workspaceID string) ([]PluginStatus, error) {
	if r.db == nil {
		return nil, fmt.Errorf("core: list plugins: database is not configured")
	}

	if _, err := uuid.Parse(workspaceID); err != nil {
		return nil, fmt.Errorf("core: list plugins: invalid workspace_id %q: %w", workspaceID, err)
	}

	exists, err := r.workspaceExists(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrWorkspaceNotFound, workspaceID)
	}

	const query = `
		SELECT
			p.code,
			p.name,
			p.version,
			coalesce(p.description, ''),
			p.is_public,
			wp.is_enabled,
			wp.expires_at,
			wp.activated_at,
			wp.config
		FROM plugins AS p
		LEFT JOIN workspace_plugins AS wp
		       ON wp.plugin_id = p.id
		      AND wp.workspace_id = $1
		WHERE p.is_available = true
		ORDER BY p.code`

	rows, err := r.db.Query(ctx, query, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("core: list plugins: %w", err)
	}
	defer rows.Close()

	statuses := make([]PluginStatus, 0, 8)
	for rows.Next() {
		var (
			status      PluginStatus
			enabled     *bool
			expiresAt   *time.Time
			activatedAt *time.Time
			config      []byte
		)

		if err := rows.Scan(
			&status.Code, &status.Name, &status.Version, &status.Description,
			&status.IsPublic,
			&enabled, &expiresAt, &activatedAt, &config,
		); err != nil {
			return nil, fmt.Errorf("core: scan plugin status: %w", err)
		}

		// Строка каталога есть, а активации нет — плагин не включён.
		if enabled != nil {
			status.Enabled = *enabled
		}
		status.ExpiresAt = expiresAt
		status.ActivatedAt = activatedAt

		if len(config) > 0 {
			status.Config = json.RawMessage(config)
		}

		implementation, registered := r.Get(status.Code)
		status.Registered = registered

		// Для зарегистрированных плагинов метаданные берём из реализации:
		// они точнее каталога и не зависят от состояния БД.
		if registered {
			if name := implementation.Name(); name != "" {
				status.Name = name
			}
			if version := implementation.Version(); version != "" {
				status.Version = version
			}
			if withDescription, ok := implementation.(PluginMetadata); ok {
				if description := withDescription.Description(); description != "" {
					status.Description = description
				}
			}
		}

		// Просроченная активация фактически выключена.
		if status.Enabled && expiresAt != nil && !expiresAt.After(time.Now()) {
			status.Enabled = false
		}

		statuses = append(statuses, status)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core: iterate plugin statuses: %w", err)
	}

	return statuses, nil
}

// EnablePluginParams — параметры включения плагина.
type EnablePluginParams struct {
	WorkspaceID string
	PluginCode  string
	// Config — JSON-конфигурация плагина; пустое значение трактуется как {}.
	Config json.RawMessage
	// ExpiresAt — необязательный момент автоматического отключения.
	ExpiresAt *time.Time
	// ActivatedBy — пользователь, выполнивший включение (необязательно).
	ActivatedBy string
}

// EnablePlugin включает плагин для рабочего пространства, сохраняя конфигурацию.
//
// Конфигурация проверяется самим плагином через ConfigValidator: ядро не знает
// схем конкретных плагинов (SPEC.md, раздел 3.1).
func (r *Registry) EnablePlugin(ctx context.Context, params EnablePluginParams) (*PluginStatus, error) {
	if r.db == nil {
		return nil, fmt.Errorf("core: enable plugin: database is not configured")
	}

	workspaceID := strings.TrimSpace(params.WorkspaceID)
	if _, err := uuid.Parse(workspaceID); err != nil {
		return nil, fmt.Errorf("core: enable plugin: invalid workspace_id %q: %w", workspaceID, err)
	}

	code := strings.TrimSpace(params.PluginCode)
	if !pluginCodePattern.MatchString(code) {
		return nil, fmt.Errorf("core: enable plugin: invalid plugin code %q", code)
	}

	config := params.Config
	if len(config) == 0 {
		config = json.RawMessage(`{}`)
	}
	if !json.Valid(config) {
		return nil, fmt.Errorf("%w: config must be valid JSON", ErrInvalidPluginConfig)
	}

	// Рабочее пространство проверяется ДО конфигурации: маршрут адресует именно
	// его, поэтому отсутствие ресурса (404) должно иметь приоритет над
	// ошибкой данных (400).
	exists, err := r.workspaceExists(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrWorkspaceNotFound, workspaceID)
	}

	// Плагин должен быть реализован в этом бинарнике: иначе включение создало бы
	// активацию, которую некому обрабатывать.
	implementation, registered := r.Get(code)
	if !registered {
		return nil, fmt.Errorf("%w: %s", ErrPluginNotRegistered, code)
	}

	if validator, ok := implementation.(ConfigValidator); ok {
		if err := validator.ValidateConfig(config); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrInvalidPluginConfig, code, err)
		}
	}

	var activatedBy *string
	if trimmed := strings.TrimSpace(params.ActivatedBy); trimmed != "" {
		if _, err := uuid.Parse(trimmed); err != nil {
			return nil, fmt.Errorf("core: enable plugin: activated_by must be a valid UUID")
		}
		activatedBy = &trimmed
	}

	// Включение идемпотентно: повторный вызов обновляет конфигурацию и срок.
	const query = `
		INSERT INTO workspace_plugins (
			workspace_id, plugin_id, is_enabled, config, activated_by, activated_at, expires_at
		)
		SELECT $1, p.id, true, $3, $4, now(), $5
		FROM plugins AS p
		WHERE p.code = $2 AND p.is_available = true
		ON CONFLICT (workspace_id, plugin_id) DO UPDATE SET
			is_enabled   = true,
			config       = EXCLUDED.config,
			activated_by = EXCLUDED.activated_by,
			activated_at = now(),
			expires_at   = EXCLUDED.expires_at,
			updated_at   = now()
		RETURNING plugin_id`

	var pluginID string
	err = r.db.QueryRow(ctx, query,
		workspaceID, code, config, activatedBy, params.ExpiresAt,
	).Scan(&pluginID)

	if errors.Is(err, pgx.ErrNoRows) {
		// Строки нет: плагин отсутствует в каталоге или помечен недоступным.
		return nil, fmt.Errorf("%w: %s", ErrPluginNotAvailable, code)
	}
	if err != nil {
		return nil, fmt.Errorf("core: enable plugin %q: %w", code, err)
	}

	r.logger.InfoContext(ctx, "plugin enabled for workspace",
		slog.String("plugin_code", code),
		slog.String("workspace_id", workspaceID),
	)

	// Собираем ответ по свежему состоянию, чтобы отразить итоговые значения.
	statuses, err := r.ListPlugins(ctx, workspaceID)
	if err != nil {
		return nil, err
	}

	for index := range statuses {
		if statuses[index].Code == code {
			return &statuses[index], nil
		}
	}

	return nil, fmt.Errorf("%w: %s", ErrPluginNotAvailable, code)
}

// workspaceExists проверяет существование неудалённого рабочего пространства.
func (r *Registry) workspaceExists(ctx context.Context, workspaceID string) (bool, error) {
	const query = `
		SELECT EXISTS (
			SELECT 1 FROM workspaces WHERE id = $1 AND deleted_at IS NULL
		)`

	var exists bool
	if err := r.db.QueryRow(ctx, query, workspaceID).Scan(&exists); err != nil {
		return false, fmt.Errorf("core: check workspace exists: %w", err)
	}

	return exists, nil
}

// nullableString превращает пустую строку в NULL.
func nullableString(value string) *string {
	if value == "" {
		return nil
	}

	return &value
}

// DisablePlugin выключает плагин для рабочего пространства, сохраняя
// конфигурацию: повторное включение вернёт прежние настройки.
//
// Отключение идемпотентно. Если активации нет вовсе — возвращается ошибка
// ErrPluginNotAvailable, чтобы клиент не считал операцию успешной.
func (r *Registry) DisablePlugin(ctx context.Context, workspaceID, pluginCode string) (*PluginStatus, error) {
	if r.db == nil {
		return nil, fmt.Errorf("core: disable plugin: database is not configured")
	}

	workspaceID = strings.TrimSpace(workspaceID)
	if _, err := uuid.Parse(workspaceID); err != nil {
		return nil, fmt.Errorf("core: disable plugin: invalid workspace_id %q: %w", workspaceID, err)
	}

	code := strings.TrimSpace(pluginCode)
	if !pluginCodePattern.MatchString(code) {
		return nil, fmt.Errorf("core: disable plugin: invalid plugin code %q", code)
	}

	const query = `
		UPDATE workspace_plugins AS wp
		SET is_enabled = false,
		    updated_at = now()
		FROM plugins AS p
		WHERE wp.plugin_id = p.id
		  AND wp.workspace_id = $1
		  AND p.code = $2
		RETURNING wp.plugin_id`

	var pluginID string
	err := r.db.QueryRow(ctx, query, workspaceID, code).Scan(&pluginID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s is not activated in this workspace", ErrPluginNotAvailable, code)
	}
	if err != nil {
		return nil, fmt.Errorf("core: disable plugin %q: %w", code, err)
	}

	r.logger.InfoContext(ctx, "plugin disabled for workspace",
		slog.String("plugin_code", code),
		slog.String("workspace_id", workspaceID),
	)

	statuses, err := r.ListPlugins(ctx, workspaceID)
	if err != nil {
		return nil, err
	}

	for index := range statuses {
		if statuses[index].Code == code {
			return &statuses[index], nil
		}
	}

	return nil, fmt.Errorf("%w: %s", ErrPluginNotAvailable, code)
}
