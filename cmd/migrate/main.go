// Command migrate — применение SQL-миграций ядра.
//
// Использует goose как библиотеку (github.com/pressly/goose/v3), а не CLI:
// CLI тянет драйверы всех поддерживаемых СУБД (ClickHouse, SQLite, MSSQL, YDB),
// что раздувает образ и усложняет сборку. Здесь нужен только PostgreSQL.
//
// Конфигурация читается из ENV (SPEC.md, раздел 5):
//
//	DATABASE_URL    — строка подключения (обязательна для команд, работающих с БД)
//	MIGRATIONS_DIR  — каталог с миграциями (по умолчанию /migrations/core)
//	MIGRATIONS_TABLE— имя таблицы версий (по умолчанию goose_db_version)
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	// Драйвер PostgreSQL для database/sql, необходимый goose.
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

// defaultMigrationsDir — каталог миграций внутри образа migrate.
const defaultMigrationsDir = "/migrations/core"

// migrationTimeout ограничивает общее время применения миграций.
const migrationTimeout = 5 * time.Minute

func main() {
	if err := run(); err != nil {
		// Единая точка вывода ошибки: код возврата 1 сигнализирует
		// docker-compose, что зависимый сервис app стартовать не должен.
		fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
		os.Exit(1)
	}
}

// run разбирает аргументы и выполняет запрошенную команду goose.
func run() error {
	if len(os.Args) < 2 {
		return errors.New("usage: migrate <up|up-to|down|down-to|status|version|create> [args]")
	}

	command := strings.TrimSpace(os.Args[1])
	args := os.Args[2:]

	migrationsDir := strings.TrimSpace(os.Getenv("MIGRATIONS_DIR"))
	if migrationsDir == "" {
		migrationsDir = defaultMigrationsDir
	}

	if table := strings.TrimSpace(os.Getenv("MIGRATIONS_TABLE")); table != "" {
		goose.SetTableName(table)
	}

	goose.SetLogger(slogLogger{logger: slog.New(slog.NewTextHandler(os.Stdout, nil))})

	// "create" только пишет файл и не обращается к БД: соединение не нужно,
	// поэтому команда работает без DATABASE_URL (удобно локально).
	if command == "create" {
		if len(args) < 1 || strings.TrimSpace(args[0]) == "" {
			return errors.New("usage: migrate create <name> [sql|go]")
		}

		migrationType := "sql"
		if len(args) >= 2 {
			migrationType = strings.TrimSpace(args[1])
		}

		if err := goose.Create(nil, migrationsDir, args[0], migrationType); err != nil {
			return fmt.Errorf("create migration: %w", err)
		}

		return nil
	}

	databaseURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if databaseURL == "" {
		return errors.New("DATABASE_URL is required")
	}

	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			fmt.Fprintf(os.Stderr, "migrate: close database: %v\n", closeErr)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), migrationTimeout)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}

	if err := goose.RunContext(ctx, command, db, migrationsDir, args...); err != nil {
		return fmt.Errorf("goose %s: %w", command, err)
	}

	return nil
}

// slogLogger адаптирует log/slog к интерфейсу goose.Logger,
// чтобы вывод миграций был структурированным и единообразным с приложением.
type slogLogger struct {
	logger *slog.Logger
}

// Printf логирует обычное сообщение миграции.
func (l slogLogger) Printf(format string, v ...interface{}) {
	l.logger.Info(strings.TrimSpace(fmt.Sprintf(format, v...)))
}

// Fatalf логирует критическую ошибку и завершает процесс,
// сохраняя семантику стандартного логгера goose.
func (l slogLogger) Fatalf(format string, v ...interface{}) {
	l.logger.Error(strings.TrimSpace(fmt.Sprintf(format, v...)))
	os.Exit(1)
}
