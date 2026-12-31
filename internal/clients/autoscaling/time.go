package autoscaling

import (
	"encoding/json"
	"fmt"
	"time"
)

// Time is created_at or updated_at. ovirt-autoscaling sends them without a time zone, unlike all its
// other times: "2026-12-26T21:32:35.201966" is what the clock of its database showed. Compare them
// with each other only.
type Time struct{ time.Time }

const withoutZone = "2006-01-02T15:04:05.999999"

// UnmarshalJSON reads a time with a zone as well.
func (t *Time) UnmarshalJSON(data []byte) error {
	var text *string
	if err := json.Unmarshal(data, &text); err != nil || text == nil {
		return err
	}
	at, err := time.Parse(time.RFC3339, *text)
	if err != nil {
		if at, err = time.Parse(withoutZone, *text); err != nil {
			return fmt.Errorf("%q is not a time", *text)
		}
	}
	t.Time = at
	return nil
}

// MarshalJSON writes it as ovirt-autoscaling does; only its double in the tests needs that.
func (t Time) MarshalJSON() ([]byte, error) {
	return json.Marshal(t.UTC().Format(withoutZone))
}
