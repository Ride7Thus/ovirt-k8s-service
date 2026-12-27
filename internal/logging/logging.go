// Package logging sets up the JSON log of the service.
package logging

import (
	"fmt"
	"io"
	"log/slog"
)

// New returns a logger that writes JSON lines of the level (debug, info, warn, error) and above.
func New(w io.Writer, level string) (*slog.Logger, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("log level %q: use debug, info, warn or error", level)
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: l})), nil
}
