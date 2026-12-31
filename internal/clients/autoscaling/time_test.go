package autoscaling

import (
	"encoding/json"
	"testing"
	"time"
)

func TestTime(t *testing.T) {
	want := time.Date(2026, 12, 26, 21, 32, 35, 201966000, time.UTC)
	for _, text := range []string{
		`"2026-12-26T21:32:35.201966"`, `"2026-12-26T21:32:35.201966Z"`, `"2026-12-26T22:32:35.201966+01:00"`,
	} {
		var got Time
		if err := json.Unmarshal([]byte(text), &got); err != nil || !got.Equal(want) {
			t.Errorf("%s: %v, %v", text, got, err)
		}
	}
	var got Time
	if err := json.Unmarshal([]byte(`"2026-12-26T21:32:35"`), &got); err != nil || !got.Equal(want.Truncate(time.Second)) {
		t.Errorf("whole seconds: %v, %v", got, err)
	}
	if err := json.Unmarshal([]byte(`"yesterday"`), &got); err == nil {
		t.Error("read a time that is none")
	}
	if text, err := json.Marshal(Time{want}); err != nil || string(text) != `"2026-12-26T21:32:35.201966"` {
		t.Errorf("written as %s, %v", text, err)
	}
}
