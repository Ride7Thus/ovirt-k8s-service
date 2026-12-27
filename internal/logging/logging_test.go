package logging_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
)

func TestLevelsAndFormat(t *testing.T) {
	var out bytes.Buffer
	logger, err := logging.New(&out, "WARN")
	if err != nil {
		t.Fatal(err)
	}
	logger.Info("hidden")
	logger.WithError(errors.New("<cause>")).Warn("shown")
	logging.Standard(logger).Print("http: panic\nstack\n")

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines: %q", lines)
	}
	for i, want := range []map[string]string{
		{"level": "warning", "msg": "shown", "error": "<cause>"},
		{"level": "warning", "msg": "http: panic\nstack"},
	} {
		var got map[string]string
		if err := json.Unmarshal([]byte(lines[i]), &got); err != nil {
			t.Fatal(err)
		}
		if got["time"] == "" {
			t.Errorf("no time: %s", lines[i])
		}
		for key, value := range want {
			if got[key] != value {
				t.Errorf("%s is %q, want %q", key, got[key], value)
			}
		}
	}
	for _, level := range []string{"", "trace", "fatal", "loud"} {
		if _, err := logging.New(&out, level); err == nil {
			t.Errorf("the level %q is taken", level)
		}
	}
}
