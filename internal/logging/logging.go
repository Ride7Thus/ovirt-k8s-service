// Package logging sets up the JSON log of the service.
package logging

import (
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

var levels = map[string]logrus.Level{
	"debug": logrus.DebugLevel, "info": logrus.InfoLevel, "warn": logrus.WarnLevel, "error": logrus.ErrorLevel,
}

// New returns a logger that writes JSON lines of the level (debug, info, warn, error) and above.
func New(w io.Writer, level string) (*logrus.Logger, error) {
	l, known := levels[strings.ToLower(level)]
	if !known {
		return nil, fmt.Errorf("log level %q: use debug, info, warn or error", level)
	}
	logger := logrus.New()
	logger.SetOutput(w)
	logger.SetLevel(l)
	logger.SetFormatter(&logrus.JSONFormatter{TimestampFormat: time.RFC3339Nano, DisableHTMLEscape: true})
	return logger, nil
}

// Discard returns a logger that writes nothing, for tests.
func Discard() *logrus.Logger {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	return logger
}

// Standard returns a logger of the standard library whose every message, with all its lines, is
// one warning of logger.
func Standard(logger *logrus.Logger) *log.Logger { return log.New(warnings{logger}, "", 0) }

type warnings struct{ logger *logrus.Logger }

func (w warnings) Write(message []byte) (int, error) {
	w.logger.Warn(strings.TrimSpace(string(message)))
	return len(message), nil
}
