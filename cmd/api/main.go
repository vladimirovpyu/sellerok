// Command api — точка входа бэкенда Sellerok.
//
// Порядок работы: чтение конфигурации из ENV, настройка логирования, подключение
// к PostgreSQL, инициализация сервисов ядра (шифрование, кабинеты, клиенты
// маркетплейсов), сборка HTTP-роутера, запуск фонового воркера синхронизации
// и корректный graceful shutdown (см. SPEC.md, разделы 2 и 3).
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
	"golang.org/x/sync/errgroup"

	"github.com/sellerok/sellerok/internal/core"
	"github.com/sellerok/sellerok/internal/core/accounts"
	"github.com/sellerok/sellerok/internal/core/auth"
	"github.com/sellerok/sellerok/internal/core/config"
	"github.com/sellerok/sellerok/internal/core/crypto"
	"github.com/sellerok/sellerok/internal/core/dispatcher"
	corehttp "github.com/sellerok/sellerok/internal/core/http"
	"github.com/sellerok/sellerok/internal/core/logging"
	"github.com/sellerok/sellerok/internal/core/marketplace"
	"github.com/sellerok/sellerok/internal/core/marketplace/ozon"
	"github.com/sellerok/sellerok/internal/core/postgres"
	"github.com/sellerok/sellerok/internal/core/syncer"
	tgnotifier "github.com/sellerok/sellerok/internal/plugins/tg_notifier"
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

	// Мастер-ключ шифрования: без него нельзя ни сохранить подключение,
	// ни расшифровать уже сохранённые секреты.
	cipher, err := crypto.NewFromEnv()
	if err != nil {
		return fmt.Errorf("initialize encryption: %w", err)
	}

	accountsService := accounts.NewService(db.Pool, cipher, logger)

	// Сервис авторизации: bcrypt + JWT. workspace_id попадает в подписанный
	// токен, поэтому клиент не может подменить его в URL.
	authService, err := auth.NewService(db.Pool, auth.Config{
		JWTSecret: cfg.JWTSecret,
		TokenTTL:  cfg.JWTTokenTTL,
	}, logger)
	if err != nil {
		return fmt.Errorf("initialize auth service: %w", err)
	}

	marketplaceRegistry, err := buildMarketplaceRegistry()
	if err != nil {
		return err
	}

	logger.Info("marketplace clients registered",
		slog.Any("kinds", marketplaceRegistry.Kinds()),
	)

	// Реестр плагинов ядра (SPEC.md, раздел 3.3).
	pluginRegistry := core.NewRegistry(db.Pool, logger)

	// Регистрация реализаций плагинов. Это единственное место, где ядро
	// соприкасается с плагинами: пакет internal/core их не импортирует,
	// зависимости направлены строго от плагина к ядру (SPEC.md, раздел 3.1).
	if err := pluginRegistry.Register(tgnotifier.New()); err != nil {
		return fmt.Errorf("register tg_notifier plugin: %w", err)
	}

	// Каталог plugins в БД пополняется зарегистрированными реализациями:
	// без этого включение плагина через API было бы невозможно, так как
	// workspace_plugins ссылается на plugins.id.
	if err := pluginRegistry.EnsureCatalog(ctx); err != nil {
		return fmt.Errorf("synchronize plugin catalog: %w", err)
	}

	// Инициализация плагинов для конкретного рабочего пространства.
	//
	// Диспетчер событий вызывает обработчики по мере поступления событий и сам
	// передаёт зависимости, поэтому предварительная инициализация нужна только
	// для того, чтобы проверить конфигурацию конкретного клиента на старте.
	if cfg.PluginWorkspaceID != "" {
		initialized, err := pluginRegistry.InitActive(ctx, cfg.PluginWorkspaceID)
		if err != nil {
			return fmt.Errorf("initialize active plugins: %w", err)
		}

		logger.Info("active plugins loaded",
			slog.String("workspace_id", cfg.PluginWorkspaceID),
			slog.Any("plugins", initialized),
		)
	}

	apiHandler := corehttp.NewHandler(accountsService, pluginRegistry, authService, logger)
	router := buildRouter(cfg, db, pluginRegistry, apiHandler, logger)

	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	syncWorker := syncer.NewWorker(db.Pool, marketplaceRegistry, accountsService, syncer.Config{
		Interval:       cfg.SyncInterval,
		BatchLimit:     cfg.SyncBatchLimit,
		MaxPages:       cfg.SyncMaxPages,
		RetryBackoff:   cfg.SyncRetryBackoff,
		OrdersLookback: cfg.SyncOrdersLookback,
	}, logger)

	// errgroup связывает жизненный цикл сервера и воркера: сбой или завершение
	// любого компонента отменяет общий контекст и останавливает остальные.
	group, groupCtx := errgroup.WithContext(ctx)

	group.Go(func() error {
		logger.Info("http server listening", slog.String("addr", cfg.HTTPAddr))
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}

		return nil
	})

	if cfg.SyncEnabled {
		group.Go(func() error {
			if err := syncWorker.Run(groupCtx); err != nil {
				return fmt.Errorf("syncer: %w", err)
			}

			return nil
		})
	} else {
		logger.Warn("background synchronization is disabled by configuration")
	}

	// Диспетчер событий доставляет domain_events активным плагинам.
	if cfg.DispatcherEnabled {
		eventDispatcher := dispatcher.New(db.Pool, pluginRegistry, dispatcher.Config{
			Interval:       cfg.DispatcherInterval,
			BatchSize:      cfg.DispatcherBatchSize,
			LockTimeout:    cfg.DispatcherLockTimeout,
			StaleExecution: cfg.DispatcherStaleExecution,
			RetryBackoff:   cfg.DispatcherRetryBackoff,
		}, logger)

		group.Go(func() error {
			if err := eventDispatcher.Run(groupCtx); err != nil {
				return fmt.Errorf("dispatcher: %w", err)
			}

			return nil
		})
	} else {
		logger.Warn("event dispatcher is disabled by configuration")
	}

	// Остановка сервера по сигналу или сбою воркера. Контекст очистки не зависит
	// от уже отменённого groupCtx, иначе graceful shutdown оборвался бы сразу.
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)

		<-groupCtx.Done()

		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()

		logger.Info("shutting down, draining connections")
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", slog.String("error", err.Error()))
		}
	}()

	if err := group.Wait(); err != nil {
		// Дожидаемся завершения остановки сервера, чтобы не потерять логи.
		<-shutdownDone

		return err
	}
	<-shutdownDone

	closeCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()

	if err := pluginRegistry.Close(closeCtx); err != nil {
		return fmt.Errorf("close plugins: %w", err)
	}

	logger.Info("sellerok api stopped cleanly")

	return nil
}

// buildMarketplaceRegistry создаёт реестр клиентов маркетплейсов.
//
// Реализации регистрируются здесь, в точке входа: пакет marketplace не должен
// импортировать пакеты конкретных площадок, иначе ядро начнёт зависеть от них
// (SPEC.md, раздел 3.1).
func buildMarketplaceRegistry() (*marketplace.Registry, error) {
	registry := marketplace.NewRegistry()

	if err := registry.Register(
		marketplace.KindOzon,
		func(creds marketplace.Credentials) (marketplace.Client, error) {
			return ozon.New(creds)
		},
	); err != nil {
		return nil, fmt.Errorf("register ozon marketplace client: %w", err)
	}

	return registry, nil
}

// buildRouter собирает HTTP-маршрутизатор приложения.
func buildRouter(
	cfg *config.Config,
	db *postgres.Pool,
	pluginRegistry *core.Registry,
	apiHandler *corehttp.Handler,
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

	// Базовые ручки ядра: рабочие пространства и подключения к маркетплейсам.
	apiHandler.Routes(router)

	// Плагины монтируются под /api/v1/p/<code> только при заданном workspace.
	if cfg.PluginWorkspaceID != "" {
		router.Route("/api/v1/p", func(pluginRouter chi.Router) {
			// Фоновый контекст: регистрация маршрутов должна завершиться
			// до старта сервера, а не отменяться вместе с запросом.
			mountCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			if _, err := pluginRegistry.MountRoutes(mountCtx, pluginRouter, cfg.PluginWorkspaceID); err != nil {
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
