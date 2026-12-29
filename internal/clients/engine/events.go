package engine

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
)

// Event is an external event for the log of the engine.
type Event struct {
	// Origin and CustomID tell it from all others
	Origin   string
	CustomID int32
	// Severity is normal, warning, error or alert
	Severity    string
	Description string
	// VM and Cluster, an oVirt one, are the objects it is shown with, "" for none; they may be deleted
	VM, Cluster string
}

// AddEvent writes an event. It is no error when the engine has it already. The time is when the
// engine gets it: it would ignore another one.
func (c *Client) AddEvent(ctx context.Context, event Event) error {
	body := object{
		"origin": event.Origin, "custom_id": event.CustomID, "severity": event.Severity, "description": event.Description,
	}
	if event.VM != "" {
		body["vm"] = object{"id": event.VM}
	}
	if event.Cluster != "" {
		body["cluster"] = object{"id": event.Cluster}
	}
	err := c.api.JSON(ctx, http.MethodPost, c.base+"/api/events", body, nil)
	// a 400 like any other refusal: only the text tells
	var refusal *clients.Error
	if errors.As(err, &refusal) && strings.Contains(refusal.Message, "this custom id already exists") {
		return nil
	}
	return err
}
