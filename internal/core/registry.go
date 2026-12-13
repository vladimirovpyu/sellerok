package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrPluginNotRegistered возвращается, когда запрошен незарегистрированный плагин.
var ErrPluginNotRegistered = errors.New("core: plugin is not registered")

// ErrPluginAlreadyRegistered возвращается при попытке повторной регистрации кода.
var ErrPluginAlreadyRegistered = errors.New("core: plugin already registered")

// pluginCodePattern ограничивает код плагина символами [a-z0-9_-],
// как того требует CHECK-ограничение plugins_code_format в схеме БД.
var pluginCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,62}$`)

// Registry хранит зарегистрированные плагины и определяет, какие из них
// активированы для конкретного рабочего пространства.
//
// Источник истины по активации — таблицы workspace_plugins (флаг is_enabled)
// и plugins (реестр кодов). Плагин считается активным, если связка существует,
// is_enabled = true и срок действия (expires_at) не истёк.
//
// Registry безопасен для конкурентного использования.
type Registry struct {
	mu      sync.RWMutex
	plugins map[string]Plugin
	db      *pgxpool.Pool
	logger  *slog.Logger
}

// NewRegistry создаёт пустой реестр.
// db может быть nil — тогда доступны только операции над локальным списком,
// а проверки активации вернут ошибку.
func NewRegistry(db *pgxpool.Pool, logger *slog.Logger) *Registry {
	if logger == nil {
		logger = slog.Default()
	}

	return &Registry{
		plugins: make(map[string]Plugin),
		db:      db,
		logger:  logger,
	}
}

// Register добавляет плагин в реестр.
// Возвращает ErrPluginAlreadyRegistered при дублировании кода
// и ошибку валидации, если код не соответствует формату.
func (r *Registry) Register(plugin Plugin) error {
	if plugin == nil {
		return errors.New("core: register plugin: plugin is nil")
	}

	code := plugin.Code()
	if !pluginCodePattern.MatchString(code) {
		return fmt.Errorf(
			"core: register plugin: invalid code %q: must match %s",
			code, pluginCodePattern.String(),
		)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.plugins[code]; exists {
		return fmt.Errorf("%w: %q", ErrPluginAlreadyRegistered, code)
	}

	r.plugins[code] = plugin
	r.logger.Info("plugin registered",
		slog.String("plugin_code", code),
		slog.String("plugin_version", plugin.Version()),
	)

	return nil
}

// Get возвращает плагин по коду.
func (r *Registry) Get(code string) (Plugin, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	plugin, ok := r.plugins[code]

	return plugin, ok
}

// All возвращает все зарегистрированные плагины, упорядоченные по коду.
// Порядок детерминирован, чтобы монтирование маршрутов было воспроизводимым.
func (r *Registry) All() []Plugin {
	r.mu.RLock()
	defer r.mu.RUnlock()

	codes := make([]string, 0, len(r.plugins))
	for code := range r.plugins {
		codes = append(codes, code)
	}
	sort.Strings(codes)

	plugins := make([]Plugin, 0, len(codes))
	for _, code := range codes {
		plugins = append(plugins, r.plugins[code])
	}

	return plugins
}

// IsActive сообщает, активирован ли плагин с указанным кодом
// для переданного рабочего пространства.
//
// Учитываются оба условия SPEC.md (раздел 4): is_enabled = true и непрошедший
// expires_at. Отсутствие строки в workspace_plugins означает «не активирован»
// и возвращает (false, nil) без ошибки.
func (r *Registry) IsActive(ctx context.Context, workspaceID, pluginCode string) (bool, error) {
	if r.db == nil {
		return false, errors.New("core: check plugin activation: database is not configured")
	}

	if _, err := uuid.Parse(workspaceID); err != nil {
		return false, fmt.Errorf("core: check plugin activation: invalid workspace_id %q: %w", workspaceID, err)
	}

	if !pluginCodePattern.MatchString(pluginCode) {
		return false, fmt.Errorf("core: check plugin activation: invalid plugin code %q", pluginCode)
	}

	const query = `
		SELECT wp.is_enabled
		FROM workspace_plugins AS wp
		JOIN plugins AS p ON p.id = wp.plugin_id
		WHERE wp.workspace_id = $1
		  AND p.code = $2
		  AND wp.is_enabled = true
		  AND (wp.expires_at IS NULL OR wp.expires_at > now())
		LIMIT 1`

	var enabled bool
	err := r.db.QueryRow(ctx, query, workspaceID, pluginCode).Scan(&enabled)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Строки нет, флаг снят или срок истёк — плагин не активен.
		return false, nil
	case err != nil:
		return false, fmt.Errorf(
			"core: check plugin activation (workspace=%s, plugin=%s): %w",
			workspaceID, pluginCode, err,
		)
	}

	return enabled, nil
}

// ActivePlugins возвращает зарегистрированные в реестре плагины, которые
// активированы для рабочего пространства. Плагины, известные БД, но не
// зарегистрированные в бинарнике, пропускаются: для них нет кода реализации.
func (r *Registry) ActivePlugins(ctx context.Context, workspaceID string) ([]Plugin, error) {
	if r.db == nil {
		return nil, errors.New("core: list active plugins: database is not configured")
	}

	if _, err := uuid.Parse(workspaceID); err != nil {
		return nil, fmt.Errorf("core: list active plugins: invalid workspace_id %q: %w", workspaceID, err)
	}

	const query = `
		SELECT p.code
		FROM workspace_plugins AS wp
		JOIN plugins AS p ON p.id = wp.plugin_id
		WHERE wp.workspace_id = $1
		  AND wp.is_enabled = true
		  AND (wp.expires_at IS NULL OR wp.expires_at > now())
		ORDER BY p.code`

	rows, err := r.db.Query(ctx, query, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("core: list active plugins (workspace=%s): %w", workspaceID, err)
	}
	defer rows.Close()

	active := make([]Plugin, 0, len(r.plugins))
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, fmt.Errorf("core: scan active plugin code: %w", err)
		}

		if plugin, ok := r.Get(code); ok {
			active = append(active, plugin)
			continue
		}

		r.logger.WarnContext(ctx, "plugin is active in database but not registered in binary",
			slog.String("plugin_code", code),
			slog.String("workspace_id", workspaceID),
		)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("core: iterate active plugins: %w", err)
	}

	return active, nil
}

// InitActive инициализирует все активные для рабочего пространства плагины
// и возвращает их коды. Плагины инициализируются в детерминированном порядке.
// Если инициализация плагина завершилась ошибкой, уже инициализированные
// плагины закрываются, чтобы не оставлять ресурсы открытыми.
func (r *Registry) InitActive(ctx context.Context, workspaceID string) ([]string, error) {
	plugins, err := r.ActivePlugins(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("core: init active plugins: %w", err)
	}

	initialized := make([]string, 0, len(plugins))
	for _, plugin := range plugins {
		deps := Dependencies{
			Logger: r.logger.With(
				slog.String("plugin_code", plugin.Code()),
				slog.String("workspace_id", workspaceID),
			),
			DB:          r.db,
			WorkspaceID: workspaceID,
		}

		if err := plugin.Init(ctx, deps); err != nil {
			r.closeAll(ctx, initialized)

			return nil, fmt.Errorf("core: init plugin %q: %w", plugin.Code(), err)
		}

		initialized = append(initialized, plugin.Code())
	}

	if len(initialized) > 0 {
		r.logger.InfoContext(ctx, "plugins initialized",
			slog.String("workspace_id", workspaceID),
			slog.Any("plugins", initialized),
		)
	}

	return initialized, nil
}

// closeAll закрывает перечисленные плагины, поддерживающие PluginCloser.
// Ошибки закрытия логируются, но не прерывают процесс остановки.
func (r *Registry) closeAll(ctx context.Context, codes []string) {
	for _, code := range codes {
		plugin, ok := r.Get(code)
		if !ok {
			continue
		}

		closer, ok := plugin.(PluginCloser)
		if !ok {
			continue
		}

		if err := closer.Close(ctx); err != nil {
			r.logger.ErrorContext(ctx, "failed to close plugin",
				slog.String("plugin_code", code),
				slog.String("error", err.Error()),
			)
		}
	}
}

// Close освобождает ресурсы всех зарегистрированных плагинов.
// Вызывается при graceful shutdown приложения.
func (r *Registry) Close(ctx context.Context) error {
	r.mu.RLock()
	codes := make([]string, 0, len(r.plugins))
	for code := range r.plugins {
		codes = append(codes, code)
	}
	r.mu.RUnlock()

	sort.Strings(codes)
	r.closeAll(ctx, codes)

	return nil
}

// MountRoutes монтирует маршруты активных для workspaceID плагинов под
// переданным роутером: каждый плагин получает префикс /{code}.
// Возвращает коды смонтированных плагинов.
func (r *Registry) MountRoutes(ctx context.Context, router chi.Router, workspaceID string) ([]string, error) {
	plugins, err := r.ActivePlugins(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("core: mount plugin routes: %w", err)
	}

	mounted := make([]string, 0, len(plugins))
	for _, plugin := range plugins {
		code := plugin.Code()
		plugin := plugin

		router.Group(func(pluginRouter chi.Router) {
			if withMiddleware, ok := plugin.(PluginMiddleware); ok {
				if middleware := withMiddleware.Middleware(); middleware != nil {
					pluginRouter.Use(middleware)
				}
			}

			pluginRouter.Route("/"+code, func(scoped chi.Router) {
				plugin.RegisterRoutes(scoped)
			})
		})

		mounted = append(mounted, code)
	}

	if len(mounted) > 0 {
		r.logger.InfoContext(ctx, "plugin routes mounted",
			slog.String("workspace_id", workspaceID),
			slog.Any("plugins", mounted),
		)
	}

	return mounted, nil
}
