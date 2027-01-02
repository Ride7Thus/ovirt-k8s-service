package controller

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

// ages is since when this instance knows the objects of ovirt-autoscaling. Their created_at does not
// tell: it has the time zone of the database there, whatever that is.
type ages struct {
	mu    sync.Mutex
	since map[uuid.UUID]*sight
}

type sight struct{ first, last time.Time }

// unseen is after how long without a look an object is taken for gone.
const unseen = 24 * time.Hour

// of is how long an object has been known, 0 the first time.
func (a *ages) of(id uuid.UUID, now time.Time) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	known := a.since[id]
	if known == nil {
		for other, s := range a.since {
			if now.Sub(s.last) > unseen {
				delete(a.since, other)
			}
		}
		if a.since == nil {
			a.since = map[uuid.UUID]*sight{}
		}
		known = &sight{first: now}
		a.since[id] = known
	}
	known.last = now
	return now.Sub(known.first)
}

// drop is for what is over: the next time counts from 0 again.
func (a *ages) drop(id uuid.UUID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.since, id)
}

// forget is for a new start: nothing times out for the time another instance was the active one.
func (a *ages) forget() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.since = nil
}
