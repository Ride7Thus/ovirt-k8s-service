package link

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/yamux"
	"github.com/sirupsen/logrus"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// ErrNone tells that no control plane VM of the cluster is connected.
var ErrNone = errors.New("no control plane VM of the cluster is connected to the service")

const (
	// maxNodeName is the length of a DNS name
	maxNodeName = 253
	// settling is how long the VMs have to connect again after a start of the service; until then a cluster
	// without a connection is no news
	settling = 15 * time.Second
)

// Hub has the connections of the control plane VMs of all clusters.
type Hub struct {
	secrets pki.Secrets
	logger  *logrus.Logger
	// settled is when the VMs that run have connected
	settled time.Time

	mu       sync.Mutex
	sessions map[uuid.UUID][]*session
}

type session struct {
	*yamux.Session
	node  string
	since time.Time
}

// Connection is a control plane VM that is connected.
type Connection struct {
	Node  string
	Since time.Time
}

// NewHub makes a Hub without connections.
func NewHub(secrets pki.Secrets, logger *logrus.Logger) *Hub {
	return &Hub{secrets: secrets, logger: logger, settled: time.Now().Add(settling), sessions: map[uuid.UUID][]*session{}}
}

// ServeHTTP takes the connection of a control plane VM and returns when that has ended.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cluster, err := uuid.Parse(strings.TrimPrefix(r.URL.Path, Path))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	node := r.Header.Get(nodeHeader)
	if r.Method != http.MethodGet || r.Header.Get("Upgrade") != protocol || node == "" || len(node) > maxNodeName {
		if r.ProtoMajor == 1 {
			// HTTP/2 has no such header
			w.Header().Set("Upgrade", protocol)
		}
		http.Error(w, "this is for the control plane VMs of a cluster", http.StatusUpgradeRequired)
		return
	}
	if err := h.check(r, cluster); err != nil {
		if errors.Is(err, errRefused) {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		h.logger.WithError(err).WithField("cluster_id", cluster).Error("a control plane VM could not be checked")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	log := h.logger.WithFields(logrus.Fields{"cluster_id": cluster, "node": fmt.Sprintf("%q", node)})
	conn, buffer, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "HTTP/1.1 is needed", http.StatusHTTPVersionNotSupported)
		return
	}
	defer func() { _ = conn.Close() }()
	// the server had its own for the request
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return
	}
	answer := "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + protocol + "\r\n\r\n"
	if _, err := io.WriteString(conn, answer); err != nil {
		return
	}
	// this side is the one that opens streams
	multiplexed, err := yamux.Client(buffered{conn, buffer.Reader}, settings(h.logger))
	if err != nil {
		log.WithError(err).Error("the connection of a control plane VM")
		return
	}
	s := &session{Session: multiplexed, node: node, since: time.Now()}
	h.add(cluster, s)
	log.Info("a control plane VM has connected")
	<-s.CloseChan()
	h.remove(cluster, s)
	log.Info("a control plane VM has disconnected")
}

var errRefused = errors.New("not signed in")

func (h *Hub) check(r *http.Request, cluster uuid.UUID) error {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return errRefused
	}
	bundle, err := pki.Load(r.Context(), h.secrets, cluster)
	if errors.Is(err, store.ErrNotFound) {
		return errRefused
	}
	if err != nil {
		return err
	}
	if err := bundle.CheckServiceAccountToken(secret.New(token), Audience, Account, time.Now()); err != nil {
		return fmt.Errorf("%w: %w", errRefused, err)
	}
	return nil
}

// add puts the newest first. A VM has one connection: the service may not know yet that the one before is dead.
func (h *Hub) add(cluster uuid.UUID, s *session) {
	h.mu.Lock()
	var before []*session
	kept := []*session{s}
	for _, other := range h.sessions[cluster] {
		if other.node == s.node {
			before = append(before, other)
		} else {
			kept = append(kept, other)
		}
	}
	h.sessions[cluster] = kept
	h.mu.Unlock()
	for _, other := range before {
		_ = other.Close()
	}
}

func (h *Hub) remove(cluster uuid.UUID, s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	// a slice that Dial may be reading is not changed
	left := slices.DeleteFunc(slices.Clone(h.sessions[cluster]), func(other *session) bool { return other == s })
	if len(left) == 0 {
		delete(h.sessions, cluster)
		return
	}
	h.sessions[cluster] = left
}

func (h *Hub) of(cluster uuid.UUID) []*session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[cluster]
}

// Connections returns the control plane VMs of a cluster that are connected.
func (h *Hub) Connections(cluster uuid.UUID) []Connection {
	var all []Connection
	for _, s := range h.of(cluster) {
		all = append(all, Connection{Node: s.node, Since: s.since})
	}
	return all
}

// Close ends all connections.
func (h *Hub) Close() {
	h.mu.Lock()
	var all []*session
	for _, sessions := range h.sessions {
		all = append(all, sessions...)
	}
	h.mu.Unlock()
	for _, s := range all {
		_ = s.Close()
	}
}

// Dialer connects to the Kubernetes API of a cluster, as rest.Config.Dial: which address is asked for
// does not matter.
func (h *Hub) Dialer(cluster uuid.UUID) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, _, _ string) (net.Conn, error) { return h.Dial(ctx, cluster) }
}

// Dial connects to the Kubernetes API of one of the control plane VMs: of the first that has one.
func (h *Hub) Dial(ctx context.Context, cluster uuid.UUID) (net.Conn, error) {
	for len(h.of(cluster)) == 0 && time.Now().Before(h.settled) {
		select {
		case <-ctx.Done():
			return nil, ErrNone
		case <-time.After(50 * time.Millisecond):
		}
	}
	errs := []error{ErrNone}
	for _, s := range h.of(cluster) {
		conn, err := s.dial(ctx)
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		if errs[0] == ErrNone { //nolint:errorlint // the very one
			errs = nil
		}
		errs = append(errs, fmt.Errorf("through the node %s: %w", s.node, err))
	}
	return nil, errors.Join(errs...)
}

func (s *session) dial(ctx context.Context) (net.Conn, error) {
	stream, err := s.OpenStream()
	if err != nil {
		return nil, err
	}
	_ = stream.SetReadDeadline(time.Now().Add(answerTimeout))
	stop := context.AfterFunc(ctx, func() { _ = stream.SetDeadline(time.Unix(1, 0)) })
	answer := make([]byte, 1)
	_, err = io.ReadFull(stream, answer)
	if !stop() && err == nil {
		err = context.Cause(ctx)
	}
	if err == nil && answer[0] != connected {
		err = errors.New("its API does not answer")
	}
	if err == nil {
		err = stream.SetDeadline(time.Time{})
	}
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	return stream, nil
}

// Serve passes the connections of a listener on to the Kubernetes API of a cluster, for a program that
// can only connect to an address. It returns when ctx is done; the listener is closed then.
func (h *Hub) Serve(ctx context.Context, listener net.Listener, cluster uuid.UUID) {
	defer context.AfterFunc(ctx, func() { _ = listener.Close() })()
	for {
		conn, err := listener.Accept()
		if err != nil {
			_ = listener.Close()
			return
		}
		go func() {
			api, err := h.Dial(ctx, cluster)
			if err != nil {
				_ = conn.Close()
				return
			}
			defer context.AfterFunc(ctx, func() { _ = api.Close(); _ = conn.Close() })()
			join(conn, api)
		}()
	}
}
