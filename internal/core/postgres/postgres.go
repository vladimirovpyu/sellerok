// Package postgres инкапсулирует работу с PostgreSQL через pgxpool.
// Тяжёлые ORM не используются: только чистый SQL и пул соединений
// (см. SPEC.md, раздел 2).
package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core/config"
)

// Pool — обёртка над pgxpool.Pool с логированием и удобным закрытием.
type Pool struct {
	*pgxpool.Pool

	logger *slog.Logger
}

// Connect создаёт пул соединений, проверяет доступность БД и возвращает обёртку.
// Все ошибки оборачиваются с контекстом, чтобы в логах был понятен этап сбоя.
func Connect(ctx context.Context, cfg *config.Config, logger *slog.Logger) (*Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("postgres: parse DATABASE_URL: %w", err)
	}

	poolCfg.MaxConns = cfg.DBMaxConns
	poolCfg.MinConns = cfg.DBMinConns
	// HealthCheckPeriod контролирует фоновую проверку «мёртвых» соединений.
	poolCfg.HealthCheckPeriod = time.Minute

	connectCtx, cancel := context.WithTimeout(ctx, cfg.DBConnectTimeout)
	defer cancel()

	pool, err := pgxpool.NewWithConfig(connectCtx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: create connection pool: %w", err)
	}

	if err := pool.Ping(connectCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: ping database: %w", err)
	}

	logger.InfoContext(ctx, "postgres connection pool established",
		slog.Int("max_conns", int(cfg.DBMaxConns)),
		slog.Int("min_conns", int(cfg.DBMinConns)),
	)

	return &Pool{Pool: pool, logger: logger}, nil
}

// Close закрывает пул соединений; безопасен при nil-получателе.
func (p *Pool) Close() {
	if p == nil || p.Pool == nil {
		return
	}

	p.Pool.Close()
	p.logger.Info("postgres connection pool closed")
}

// Ping проверяет доступность БД (используется в /healthz).
func (p *Pool) Ping(ctx context.Context) error {
	if err := p.Pool.Ping(ctx); err != nil {
		return fmt.Errorf("postgres: ping: %w", err)
	}

	return nil
}
