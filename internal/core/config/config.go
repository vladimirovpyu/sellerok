// Package config читает конфигурацию приложения исключительно из переменных
// окружения (см. SPEC.md, раздел 5) и валидирует её до старта сервисов.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/sellerok/sellerok/internal/core/crypto"
)

// Config — полная конфигурация процесса API.
type Config struct {
	// Env — окружение: development, staging, production.
	Env string
	// LogLevel — уровень логирования slog: debug, info, warn, error.
	LogLevel string
	// HTTPAddr — адрес прослушивания HTTP, например ":8080".
	HTTPAddr string
	// DatabaseURL — строка подключения PostgreSQL (pgx).
	DatabaseURL string

	// DBMaxConns — максимальный размер пула соединений.
	DBMaxConns int32
	// DBMinConns — минимальный размер пула соединений.
	DBMinConns int32
	// DBConnectTimeout — таймаут установления соединения и ping при старте.
	DBConnectTimeout time.Duration

	// ShutdownTimeout — таймаут graceful shutdown HTTP-сервера.
	ShutdownTimeout time.Duration

	// PluginWorkspaceID — необязательный идентификатор рабочего пространства,
	// для которого при старте инициализируются и монтируются активные плагины.
	// Пустое значение означает, что плагины не активируются на старте.
	PluginWorkspaceID string

	// EncryptionKey — мастер-ключ AES-256 для шифрования секретов маркетплейсов
	// (ENCRYPTION_KEY). 64 hex-символа или ровно 32 сырых байта.
	EncryptionKey string

	// SyncInterval — период опроса готовых курсоров синхронизации.
	SyncInterval time.Duration
	// SyncBatchLimit — размер страницы при запросе к API маркетплейса.
	SyncBatchLimit int
	// SyncMaxPages — максимум страниц за один проход по курсору.
	SyncMaxPages int
	// SyncRetryBackoff — базовая пауза перед повтором после сбоя.
	SyncRetryBackoff time.Duration
	// SyncOrdersLookback — окно выборки заказов при первичной синхронизации.
	SyncOrdersLookback time.Duration
	// SyncEnabled — включает фоновый воркер синхронизации.
	SyncEnabled bool

	// DispatcherEnabled — включает диспетчер событий (доставку плагинам).
	DispatcherEnabled bool
	// DispatcherInterval — период опроса событий.
	DispatcherInterval time.Duration
	// DispatcherBatchSize — размер пачки событий за один проход.
	DispatcherBatchSize int
	// DispatcherLockTimeout — время аренды события диспетчером.
	DispatcherLockTimeout time.Duration
	// DispatcherStaleExecution — порог «зависшего» выполнения плагина.
	DispatcherStaleExecution time.Duration
	// DispatcherRetryBackoff — базовая пауза перед повтором события.
	DispatcherRetryBackoff time.Duration

	// JWTSecret — секрет подписи JWT-токенов (минимум 32 байта).
	JWTSecret string
	// JWTTokenTTL — срок жизни токена.
	JWTTokenTTL time.Duration
}

// Load собирает конфигурацию из ENV и проверяет обязательные поля.
// Возвращает ошибку с указанием конкретной переменной, если значение некорректно.
func Load() (*Config, error) {
	cfg := &Config{
		Env:               envString("APP_ENV", "development"),
		LogLevel:          envString("LOG_LEVEL", "info"),
		HTTPAddr:          envString("HTTP_ADDR", ":8080"),
		DatabaseURL:       strings.TrimSpace(os.Getenv("DATABASE_URL")),
		PluginWorkspaceID: envString("PLUGIN_WORKSPACE_ID", ""),
		EncryptionKey:     strings.TrimSpace(os.Getenv("ENCRYPTION_KEY")),
		JWTSecret:         strings.TrimSpace(os.Getenv("JWT_SECRET")),
	}

	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("config: DATABASE_URL is required but not set")
	}

	var err error
	if cfg.DBMaxConns, err = envInt32("DB_MAX_CONNS", 10); err != nil {
		return nil, err
	}
	if cfg.DBMinConns, err = envInt32("DB_MIN_CONNS", 1); err != nil {
		return nil, err
	}
	if cfg.DBConnectTimeout, err = envDuration("DB_CONNECT_TIMEOUT", 5*time.Second); err != nil {
		return nil, err
	}
	if cfg.ShutdownTimeout, err = envDuration("SHUTDOWN_TIMEOUT", 15*time.Second); err != nil {
		return nil, err
	}
	if cfg.SyncInterval, err = envDuration("SYNC_INTERVAL", 90*time.Second); err != nil {
		return nil, err
	}
	if cfg.SyncRetryBackoff, err = envDuration("SYNC_RETRY_BACKOFF", 5*time.Minute); err != nil {
		return nil, err
	}
	if cfg.SyncOrdersLookback, err = envDuration("SYNC_ORDERS_LOOKBACK", 24*time.Hour); err != nil {
		return nil, err
	}
	if cfg.SyncBatchLimit, err = envInt("SYNC_BATCH_LIMIT", 100); err != nil {
		return nil, err
	}
	if cfg.SyncMaxPages, err = envInt("SYNC_MAX_PAGES", 50); err != nil {
		return nil, err
	}
	if cfg.SyncEnabled, err = envBool("SYNC_ENABLED", true); err != nil {
		return nil, err
	}
	if cfg.DispatcherEnabled, err = envBool("DISPATCHER_ENABLED", true); err != nil {
		return nil, err
	}
	if cfg.DispatcherInterval, err = envDuration("DISPATCHER_INTERVAL", 2*time.Second); err != nil {
		return nil, err
	}
	if cfg.DispatcherLockTimeout, err = envDuration("DISPATCHER_LOCK_TIMEOUT", 5*time.Minute); err != nil {
		return nil, err
	}
	if cfg.DispatcherStaleExecution, err = envDuration("DISPATCHER_STALE_EXECUTION", 10*time.Minute); err != nil {
		return nil, err
	}
	if cfg.DispatcherRetryBackoff, err = envDuration("DISPATCHER_RETRY_BACKOFF", 30*time.Second); err != nil {
		return nil, err
	}
	if cfg.DispatcherBatchSize, err = envInt("DISPATCHER_BATCH_SIZE", 50); err != nil {
		return nil, err
	}
	if cfg.JWTTokenTTL, err = envDuration("JWT_TOKEN_TTL", 24*time.Hour); err != nil {
		return nil, err
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

// validate проверяет логическую согласованность значений.
func (c *Config) validate() error {
	if c.DBMaxConns < 1 {
		return fmt.Errorf("config: DB_MAX_CONNS must be >= 1, got %d", c.DBMaxConns)
	}
	if c.DBMinConns < 0 {
		return fmt.Errorf("config: DB_MIN_CONNS must be >= 0, got %d", c.DBMinConns)
	}
	if c.DBMinConns > c.DBMaxConns {
		return fmt.Errorf(
			"config: DB_MIN_CONNS (%d) must not exceed DB_MAX_CONNS (%d)",
			c.DBMinConns, c.DBMaxConns,
		)
	}
	if c.DBConnectTimeout <= 0 {
		return fmt.Errorf("config: DB_CONNECT_TIMEOUT must be positive, got %s", c.DBConnectTimeout)
	}
	if c.ShutdownTimeout <= 0 {
		return fmt.Errorf("config: SHUTDOWN_TIMEOUT must be positive, got %s", c.ShutdownTimeout)
	}
	if strings.TrimSpace(c.HTTPAddr) == "" {
		return fmt.Errorf("config: HTTP_ADDR must not be blank")
	}
	if c.PluginWorkspaceID != "" {
		if _, err := uuid.Parse(c.PluginWorkspaceID); err != nil {
			return fmt.Errorf("config: PLUGIN_WORKSPACE_ID must be a valid UUID: %w", err)
		}
	}

	// Мастер-ключ обязателен: без него нельзя ни сохранить подключение,
	// ни расшифровать уже сохранённые секреты.
	if c.EncryptionKey == "" {
		return fmt.Errorf("config: ENCRYPTION_KEY is required but not set")
	}
	if _, err := crypto.ParseKey(c.EncryptionKey); err != nil {
		return fmt.Errorf("config: ENCRYPTION_KEY is invalid: %w", err)
	}

	if c.SyncInterval <= 0 {
		return fmt.Errorf("config: SYNC_INTERVAL must be positive, got %s", c.SyncInterval)
	}
	if c.SyncBatchLimit < 1 {
		return fmt.Errorf("config: SYNC_BATCH_LIMIT must be >= 1, got %d", c.SyncBatchLimit)
	}
	if c.SyncMaxPages < 1 {
		return fmt.Errorf("config: SYNC_MAX_PAGES must be >= 1, got %d", c.SyncMaxPages)
	}
	if c.SyncRetryBackoff <= 0 {
		return fmt.Errorf("config: SYNC_RETRY_BACKOFF must be positive, got %s", c.SyncRetryBackoff)
	}
	if c.SyncOrdersLookback <= 0 {
		return fmt.Errorf("config: SYNC_ORDERS_LOOKBACK must be positive, got %s", c.SyncOrdersLookback)
	}

	if c.DispatcherInterval <= 0 {
		return fmt.Errorf("config: DISPATCHER_INTERVAL must be positive, got %s", c.DispatcherInterval)
	}
	if c.DispatcherBatchSize < 1 {
		return fmt.Errorf("config: DISPATCHER_BATCH_SIZE must be >= 1, got %d", c.DispatcherBatchSize)
	}
	if c.DispatcherLockTimeout <= 0 {
		return fmt.Errorf("config: DISPATCHER_LOCK_TIMEOUT must be positive, got %s", c.DispatcherLockTimeout)
	}
	if c.DispatcherStaleExecution <= 0 {
		return fmt.Errorf("config: DISPATCHER_STALE_EXECUTION must be positive, got %s", c.DispatcherStaleExecution)
	}
	if c.DispatcherRetryBackoff <= 0 {
		return fmt.Errorf("config: DISPATCHER_RETRY_BACKOFF must be positive, got %s", c.DispatcherRetryBackoff)
	}

	// Секрет подписи токенов обязателен: со слабым секретом любой сможет
	// подделать JWT и получить доступ к чужому кабинету.
	if c.JWTSecret == "" {
		return fmt.Errorf("config: JWT_SECRET is required but not set")
	}
	if len(c.JWTSecret) < 32 {
		return fmt.Errorf("config: JWT_SECRET must be at least 32 bytes, got %d", len(c.JWTSecret))
	}
	if c.JWTTokenTTL <= 0 {
		return fmt.Errorf("config: JWT_TOKEN_TTL must be positive, got %s", c.JWTTokenTTL)
	}

	return nil
}

// IsProduction сообщает, работает ли приложение в продакшене.
func (c *Config) IsProduction() bool {
	return strings.EqualFold(c.Env, "production")
}

// envString возвращает значение переменной или defaultValue, если она не задана.
func envString(key, defaultValue string) string {
	if value, ok := os.LookupEnv(key); ok {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}

	return defaultValue
}

// envInt32 читает целочисленную переменную окружения.
func envInt32(key string, defaultValue int32) (int32, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return defaultValue, nil
	}

	parsed, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 32)
	if err != nil {
		return 0, fmt.Errorf("config: %s must be a valid integer: %w", key, err)
	}

	return int32(parsed), nil
}

// envDuration читает переменную окружения как time.Duration (например "5s", "1m").
func envDuration(key string, defaultValue time.Duration) (time.Duration, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return defaultValue, nil
	}

	parsed, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("config: %s must be a valid duration (e.g. \"5s\"): %w", key, err)
	}

	return parsed, nil
}

// envInt читает целочисленную переменную окружения.
func envInt(key string, defaultValue int) (int, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return defaultValue, nil
	}

	parsed, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("config: %s must be a valid integer: %w", key, err)
	}

	return parsed, nil
}

// envBool читает булеву переменную окружения.
func envBool(key string, defaultValue bool) (bool, error) {
	raw, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return defaultValue, nil
	}

	parsed, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, fmt.Errorf("config: %s must be a valid boolean (true/false): %w", key, err)
	}

	return parsed, nil
}
