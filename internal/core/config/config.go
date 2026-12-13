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
