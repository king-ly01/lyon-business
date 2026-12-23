package logging

import (
	"log/slog"
	"os"

	"github.com/king-ly01/lyon-business/internal/osport"
	"path/filepath"
	"strings"
	"sync"

	"github.com/king-ly01/lyon-business/internal/config"
)

const maxLogBytes = 10 * 1024 * 1024

var (
	mu     sync.Mutex
	logger *slog.Logger
)

func parseLevel() (slog.Level, bool) {
	raw := strings.ToLower(strings.TrimSpace(osport.Getenv("LOG_LEVEL")))
	switch raw {
	case "off", "none", "0":
		return slog.LevelInfo, false
	case "debug", "trace":
		return slog.LevelDebug, true
	case "warn", "warning":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	default:
		return slog.LevelInfo, true
	}
}

func logPath() string {
	if p := strings.TrimSpace(osport.Getenv("LOG_FILE")); p != "" {
		return p
	}
	dir, err := config.ConfigDir()
	if err != nil || strings.TrimSpace(dir) == "" {
		return ""
	}
	return filepath.Join(dir, "logs", "lyon-business.jsonl")
}

func getLogger() *slog.Logger {
	mu.Lock()
	defer mu.Unlock()
	if logger != nil {
		return logger
	}
	level, ok := parseLevel()
	if !ok {
		return nil
	}
	p := logPath()
	if p == "" {
		return nil
	}
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	if st, err := os.Stat(p); err == nil && st.Size() >= maxLogBytes {
		_ = os.Rename(p, p+".1")
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil
	}
	logger = slog.New(slog.NewJSONHandler(f, &slog.HandlerOptions{Level: level}))
	return logger
}

// Info records a structured JSONL diagnostic log entry.
func Info(msg string, args ...any) {
	if l := getLogger(); l != nil {
		l.Info(msg, args...)
	}
}

// Warn records a structured JSONL warning entry.
func Warn(msg string, args ...any) {
	if l := getLogger(); l != nil {
		l.Warn(msg, args...)
	}
}

// Error records a structured JSONL error entry.
func Error(msg string, args ...any) {
	if l := getLogger(); l != nil {
		l.Error(msg, args...)
	}
}
