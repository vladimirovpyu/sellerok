// Package logging настраивает структурированное JSON-логирование на базе
// стандартного log/slog (см. SPEC.md, раздел 2).
package logging

import (
	"log/slog"
	"os"
	"strings"
)

// New создаёт логгер с JSON-хендлером в stdout.
// level — один из debug, info, warn, error (неизвестное значение трактуется как info).
// env попадает в каждую запись как атрибут "env", что упрощает фильтрацию в продакшене.
func New(level, env string) *slog.Logger {
	handler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLevel(level),
	})

	return slog.New(handler).With(slog.String("env", env))
}

// parseLevel переводит строковое значение из ENV в slog.Level.
func parseLevel(level string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
