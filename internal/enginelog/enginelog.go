// Package enginelog sends the events of the service to the event log of the engine, where the
// administrators of oVirt look.
package enginelog

import (
	"context"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	// origin tells in the engine whose the events are; it has at most 25 characters
	origin = "ovirt-k8s-service"
	// keep is how long an event waits for an engine that does not take it
	keep = 7 * 24 * time.Hour
	// late is when an event tells its own time: the engine has the one when it got it
	late = 2 * time.Minute
	// batch is how many events are read at once
	batch = 100

	every    = 5 * time.Second
	maxPause = 5 * time.Minute
)

// Sender sends the events. Only one instance of the service may do it at a time.
type Sender struct {
	Store  *store.Store
	Engine *engine.Client
	Logger *logrus.Logger
}

// Run sends until ctx is done.
func (s *Sender) Run(ctx context.Context) {
	pause := every
	for {
		if err := s.Send(ctx); err == nil {
			pause = every
		} else if ctx.Err() == nil {
			// a longer pause each time, and a line in the log for each: a few in an hour
			pause = min(2*pause, maxPause)
			s.Logger.WithError(err).Warn("the events do not get to the engine, trying again")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// Send sends all events there are, the oldest first. An error: the rest has to wait.
func (s *Sender) Send(ctx context.Context) error {
	dropped, err := s.Store.DropEngineEvents(ctx, time.Now().Add(-keep))
	if err != nil {
		return err
	}
	if dropped > 0 {
		s.Logger.WithField("events", dropped).Warn("events are given up: the engine has not taken them for a week")
	}
	for {
		rows, err := s.Store.EngineEvents(ctx, batch)
		if err != nil {
			return err
		}
		for i := range rows {
			if err := s.send(ctx, &rows[i]); err != nil {
				return err
			}
			if err := s.Store.RemoveEngineEvent(ctx, rows[i].ID); err != nil {
				return err
			}
		}
		if len(rows) < batch {
			return nil
		}
	}
}

// send returns nil when the engine has the event, or never will.
func (s *Sender) send(ctx context.Context, row *store.EngineEvent) error {
	event := engine.Event{
		Origin: origin, CustomID: row.CustomID, Severity: row.Severity, Description: row.Message,
	}
	if time.Since(row.Time) > late {
		event.Description += ", at " + row.Time.UTC().Format("2006-01-02 15:04 MST")
	}
	if row.VMID != nil {
		event.VM = row.VMID.String()
	}
	if row.OvirtClusterID != nil {
		event.Cluster = row.OvirtClusterID.String()
	}
	err := s.Engine.AddEvent(ctx, event)
	if clients.IsRefused(err) {
		s.Logger.WithError(err).WithField("event", row.Message).Warn("the engine does not take an event")
		return nil
	}
	return err
}
