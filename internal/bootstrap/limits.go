package bootstrap

import (
	"crypto/sha256"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/time/rate"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// a node asks every ten seconds and reports its steps
	nodeRate  = rate.Limit(1)
	nodeBurst = 10
	// all nodes together: every request is two or three to ovirt-autoscaling and the engine
	allRate  = rate.Limit(50)
	allBurst = 100
	// forgetAfter is when an idle node has its whole burst again
	forgetAfter = time.Minute
)

// limits keep a node, or somebody in the network of the nodes, from flooding the services behind.
type limits struct {
	now func() time.Time
	all *rate.Limiter

	mu    sync.Mutex
	nodes map[[sha256.Size]byte]*nodeLimit
	swept time.Time
}

type nodeLimit struct {
	limiter *rate.Limiter
	used    time.Time
}

func newLimits() *limits {
	return &limits{now: time.Now, all: rate.NewLimiter(allRate, allBurst), nodes: map[[sha256.Size]byte]*nodeLimit{}}
}

// wait returns 0 when a request may go on, or after how long to ask again. The token counts too:
// who does not know it cannot use up the requests of a VM.
func (l *limits) wait(vm uuid.UUID, token secret.Text) time.Duration {
	key := sha256.Sum256(append(vm[:], token.Reveal()...))
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.swept) >= forgetAfter {
		for k, node := range l.nodes {
			if now.Sub(node.used) >= forgetAfter {
				delete(l.nodes, k)
			}
		}
		l.swept = now
	}
	if after := take(l.all, now); after > 0 {
		return after
	}
	node := l.nodes[key]
	if node == nil {
		node = &nodeLimit{limiter: rate.NewLimiter(nodeRate, nodeBurst)}
		l.nodes[key] = node
	}
	node.used = now
	return take(node.limiter, now)
}

func take(limiter *rate.Limiter, now time.Time) time.Duration {
	reservation := limiter.ReserveN(now, 1)
	after := reservation.DelayFrom(now)
	if after > 0 {
		reservation.CancelAt(now)
	}
	return after
}
