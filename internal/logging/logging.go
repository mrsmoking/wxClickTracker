// Package logging configures the process-wide structured JSON logger.
package logging

import (
	"io"
	"log/slog"
	"os"
)

// New returns a JSON slog.Logger writing to stdout at the given level and
// installs it as the default logger. service is attached to every record.
func New(service, level string) *slog.Logger {
	return newWithWriter(os.Stdout, service, level)
}

func newWithWriter(w io.Writer, service, level string) *slog.Logger {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(level)); err != nil {
		lvl = slog.LevelInfo
	}
	h := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lvl})
	l := slog.New(h).With("service", service)
	slog.SetDefault(l)
	return l
}
