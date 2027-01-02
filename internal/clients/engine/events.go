package engine

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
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

// cannotRun is the type of the event for a VM that the engine does not start.
const cannotRun = "54"

// refusal finds the reasons in "Failed to run VM x due to a failed validation: [a, b] (User: y)."
var refusal = regexp.MustCompile(`(?s)failed validation: \[(.+)\] \(User`)

// WhyNotRunning returns why the engine did not start a VM the last time, "" when it does not tell.
func (c *Client) WhyNotRunning(ctx context.Context, name string) (string, error) {
	var answer struct {
		Events []struct {
			Description string `json:"description"`
		} `json:"event"`
	}
	search := url.Values{"search": {"vm.name=" + name + " and type=" + cannotRun + " sortby time desc"}, "max": {"1"}}
	if err := c.get(ctx, "/events?"+search.Encode(), &answer); err != nil || len(answer.Events) == 0 {
		return "", err
	}
	found := refusal.FindStringSubmatch(answer.Events[0].Description)
	if found == nil {
		return "", nil
	}
	// the engine joins its sentences with commas
	return strings.ReplaceAll(strings.ReplaceAll(found[1], ":, ", ": "), "., ", ". "), nil
}
