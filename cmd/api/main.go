// Command api — точка входа бэкенда Sellerok.
//
// Порядок работы: чтение конфигурации из ENV, настройка логирования, подключение
// к PostgreSQL, сборка HTTP-роутера, инициализация менеджера плагинов и запуск
// сервера с корректным graceful shutdown (см. SPEC.md, разделы 2 и 3).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/sellerok/sellerok/internal/core"
	"github.com/sellerok/sellerok/internal/core/config"
	"github.com/sellerok/sellerok/internal/core/logging"
	"github.com/sellerok/sellerok/internal/core/postgres"
)

// version подставляется при сборке через -ldflags "-X main.version=...".
var version = "dev"

func main() {
	// main вызывает run и переводит ошибку в код возврата: так работают
	// defer-очистки, чего не позволяют прямые вызовы os.Exit в теле.
	if err := run(); err != nil {
		// Логгер может быть ещё не создан, поэтому пишем в stderr напрямую.
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}
}

// run содержит основную логику приложения и возвращает ошибку вместо паники.
func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	logger := logging.New(cfg.LogLevel, cfg.Env)
	logger.Info("starting sellerok api",
		slog.String("version", version),
		slog.String("http_addr", cfg.HTTPAddr),
	)

	// Корневой контекст отменяется по SIGINT/SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := postgres.Connect(ctx, cfg, logger)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer db.Close()

	registry := core.NewRegistry(db.Pool, logger)

	// Инициализация плагинов выполняется только если задано рабочее пространство:
	// активация плагинов имеет смысл в контексте конкретного workspace_id.
	if cfg.PluginWorkspaceID != "" {
		initialized, err := registry.InitActive(ctx, cfg.PluginWorkspaceID)
		if err != nil {
			return fmt.Errorf("initialize active plugins: %w", err)
		}

		logger.Info("active plugins loaded",
			slog.String("workspace_id", cfg.PluginWorkspaceID),
			slog.Any("plugins", initialized),
		)
	}

	router := buildRouter(cfg, db, registry, logger)

	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Ошибки сервера передаются в канал, чтобы не блокировать ожидание сигнала.
	serverErr := make(chan error, 1)
	go func() {
		logger.Info("http server listening", slog.String("addr", cfg.HTTPAddr))
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- fmt.Errorf("http server: %w", err)
		}
	}()

	select {
	case err := <-serverErr:
		return err
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining connections")
	}

	// Контекст для очистки не должен зависеть от уже отменённого ctx,
	// иначе graceful shutdown оборвётся немедленно.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}

	if err := registry.Close(shutdownCtx); err != nil {
		return fmt.Errorf("close plugins: %w", err)
	}

	logger.Info("sellerok api stopped cleanly")

	return nil
}

// buildRouter собирает HTTP-маршрутизатор приложения.
func buildRouter(
	cfg *config.Config,
	db *postgres.Pool,
	registry *core.Registry,
	logger *slog.Logger,
) http.Handler {
	router := chi.NewRouter()

	router.Use(middleware.RequestID)
	router.Use(middleware.RealIP)
	router.Use(middleware.Recoverer)
	router.Use(requestLogger(logger))

	// /healthz проверяет и процесс, и доступность БД: для docker healthcheck
	// важно, что приложение действительно готово обслуживать запросы.
	router.Get("/healthz", healthzHandler(db))

	// Плагины монтируются под /api/v1/p/<code> только при заданном workspace.
	if cfg.PluginWorkspaceID != "" {
		router.Route("/api/v1/p", func(pluginRouter chi.Router) {
			// Фоновый контекст: регистрация маршрутов должна завершиться
			// до старта сервера, а не отменяться вместе с запросом.
			mountCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			if _, err := registry.MountRoutes(mountCtx, pluginRouter, cfg.PluginWorkspaceID); err != nil {
				// Ошибка монтирования не должна молча оставить приложение
				// без маршрутов плагинов — сообщаем максимально громко.
				logger.Error("failed to mount plugin routes",
					slog.String("error", err.Error()),
				)
			}
		})
	}

	return router
}

// healthzHandler отвечает 200, когда БД доступна, и 503 в противном случае.
func healthzHandler(db *postgres.Pool) http.HandlerFunc {
	type response struct {
		Status   string `json:"status"`
		Database string `json:"database"`
		Version  string `json:"version"`
	}

	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		payload := response{Status: "ok", Database: "up", Version: version}
		status := http.StatusOK

		if err := db.Ping(ctx); err != nil {
			payload.Status = "degraded"
			payload.Database = "down"
			status = http.StatusServiceUnavailable

			slog.ErrorContext(ctx, "healthz database check failed", slog.String("error", err.Error()))
		}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)

		if err := json.NewEncoder(w).Encode(payload); err != nil {
			slog.ErrorContext(ctx, "healthz response encoding failed", slog.String("error", err.Error()))
		}
	}
}

// requestLogger логирует каждый HTTP-запрос структурированно.
func requestLogger(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			wrapped := middleware.NewWrapResponseWriter(w, r.ProtoMajor)

			next.ServeHTTP(wrapped, r)

			logger.Info("http request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", wrapped.Status()),
				slog.Int("bytes", wrapped.BytesWritten()),
				slog.Duration("duration", time.Since(start)),
				slog.String("request_id", middleware.GetReqID(r.Context())),
			)
		})
	}
}
