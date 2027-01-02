package link

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// memory keeps the secrets like the store.
type memory struct {
	mu     sync.Mutex
	values map[string]secret.Text
}

func (m *memory) ClusterSecret(_ context.Context, cluster uuid.UUID, name string) (secret.Text, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[cluster.String()+name]
	if !ok {
		return secret.Text{}, store.ErrNotFound
	}
	return value, nil
}

func (m *memory) AddClusterSecret(_ context.Context, cluster uuid.UUID, name string, value secret.Text) (secret.Text, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[cluster.String()+name] = value
	return value, nil
}

type world struct {
	t       *testing.T
	secrets *memory
	hub     *Hub
	server  *httptest.Server
	logger  *logrus.Logger
}

func newWorld(t *testing.T) *world {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	w := &world{t: t, secrets: &memory{values: map[string]secret.Text{}}, logger: logger}
	w.hub = NewHub(w.secrets, logger)
	w.hub.settled = time.Time{}
	w.server = httptest.NewUnstartedServer(w.hub)
	// as the real one: who can, gets HTTP/2
	w.server.EnableHTTP2 = true
	w.server.StartTLS()
	t.Cleanup(w.server.Close)
	t.Cleanup(w.hub.Close)
	return w
}

// cluster makes the keys of a cluster and returns the file with the one of the service accounts.
func (w *world) cluster() (uuid.UUID, string) {
	w.t.Helper()
	id := uuid.New()
	bundle, err := pki.Ensure(w.t.Context(), w.secrets, id)
	if err != nil {
		w.t.Fatal(err)
	}
	for _, f := range bundle.ControlPlaneFiles() {
		if strings.HasSuffix(f.Path, "sa.key") {
			path := filepath.Join(w.t.TempDir(), "sa.key")
			if err := os.WriteFile(path, []byte(f.Content.Reveal()), 0o600); err != nil {
				w.t.Fatal(err)
			}
			return id, path
		}
	}
	w.t.Fatal("no sa.key")
	return id, ""
}

// api is the Kubernetes API of a VM: it answers with its name.
func (w *world) api(name string) *httptest.Server {
	s := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(out, name+" "+string(body))
	}))
	w.t.Cleanup(s.Close)
	return s
}

func (w *world) client(cluster uuid.UUID, key, node, api string) *Client {
	pool := x509.NewCertPool()
	pool.AddCert(w.server.Certificate())
	return &Client{
		Address: w.server.Listener.Addr().String(), Name: "example.com", Authorities: pool,
		Cluster: cluster, Node: node, KeyFile: key, API: api, Logger: w.logger, pause: 10 * time.Millisecond,
	}
}

// start runs a client and returns what stops it.
func (w *world) start(c *Client) func() {
	ctx, cancel := context.WithCancel(w.t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.Run(ctx) }()
	stop := func() { cancel(); <-done }
	w.t.Cleanup(stop)
	return stop
}

func (w *world) connected(cluster uuid.UUID, n int) {
	w.t.Helper()
	for end := time.Now().Add(5 * time.Second); len(w.hub.Connections(cluster)) != n; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			w.t.Fatalf("connected: %v, not %d", w.hub.Connections(cluster), n)
		}
	}
}

// ask sends a request to the API of a cluster as the service does.
func (w *world) ask(cluster uuid.UUID, api *httptest.Server, body string) (string, error) {
	pool := x509.NewCertPool()
	pool.AddCert(api.Certificate())
	transport := &http.Transport{
		DialContext: w.hub.Dialer(cluster), DisableKeepAlives: true,
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
	request, err := http.NewRequestWithContext(w.t.Context(), http.MethodPost, "https://example.com:6443/", strings.NewReader(body))
	if err != nil {
		return "", err
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(response.Body)
	return string(answer), err
}

func TestRequests(t *testing.T) {
	w := newWorld(t)
	cluster, key := w.cluster()
	api := w.api("one")
	w.start(w.client(cluster, key, "one", api.Listener.Addr().String()))
	w.connected(cluster, 1)
	// more than a window of a stream
	long := strings.Repeat("0123456789abcdef", 1<<16)
	var all sync.WaitGroup
	for range 20 {
		all.Go(func() {
			if got, err := w.ask(cluster, api, long); err != nil || got != "one "+long {
				t.Errorf("%d bytes, %v", len(got), err)
			}
		})
	}
	all.Wait()
	other, _ := w.cluster()
	if _, err := w.ask(other, api, ""); !errors.Is(err, ErrNone) {
		t.Errorf("another cluster: %v", err)
	}
}

func TestAnotherControlPlaneTakesOver(t *testing.T) {
	w := newWorld(t)
	cluster, key := w.cluster()
	one := w.api("one")
	w.start(w.client(cluster, key, "one", one.Listener.Addr().String()))
	w.connected(cluster, 1)
	// the newest is asked first, and its API is down
	down := w.api("two")
	address := down.Listener.Addr().String()
	down.Close()
	stop := w.start(w.client(cluster, key, "two", address))
	w.connected(cluster, 2)
	if got, err := w.ask(cluster, one, "x"); err != nil || got != "one x" {
		t.Errorf("%q, %v", got, err)
	}
	stop()
	w.connected(cluster, 1)
	if got, err := w.ask(cluster, one, "x"); err != nil || got != "one x" {
		t.Errorf("%q, %v", got, err)
	}
}

func TestNoAPIAnswers(t *testing.T) {
	w := newWorld(t)
	cluster, key := w.cluster()
	api := w.api("one")
	address := api.Listener.Addr().String()
	w.start(w.client(cluster, key, "one", address))
	w.connected(cluster, 1)
	api.Close()
	_, err := w.hub.Dial(t.Context(), cluster)
	if err == nil || errors.Is(err, ErrNone) || !strings.Contains(err.Error(), "through the node one") {
		t.Errorf("%v", err)
	}
}

func TestConnectsAgain(t *testing.T) {
	w := newWorld(t)
	cluster, key := w.cluster()
	api := w.api("one")
	w.start(w.client(cluster, key, "one", api.Listener.Addr().String()))
	w.connected(cluster, 1)
	first := w.hub.Connections(cluster)[0].Since
	w.hub.Close()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if all := w.hub.Connections(cluster); len(all) == 1 && all[0].Since.After(first) {
			break
		}
		if time.Now().After(end) {
			t.Fatal("it does not come back")
		}
	}
	if got, err := w.ask(cluster, api, "x"); err != nil || got != "one x" {
		t.Errorf("%q, %v", got, err)
	}
}

func TestOneConnectionOfAVM(t *testing.T) {
	w := newWorld(t)
	cluster, key := w.cluster()
	api := w.api("one")
	c := w.client(cluster, key, "one", api.Listener.Addr().String())
	// dead for the VM, but the service does not know
	old, err := c.connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	w.connected(cluster, 1)
	w.start(c)
	_ = old.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.Copy(io.Discard, old); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Errorf("the one before stays: %v", err)
	}
	w.connected(cluster, 1)
	if got, err := w.ask(cluster, api, "x"); err != nil || got != "one x" {
		t.Errorf("%q, %v", got, err)
	}
}

func TestRefused(t *testing.T) {
	w := newWorld(t)
	cluster, key := w.cluster()
	_, foreign := w.cluster()
	try := func(c *Client) error {
		conn, err := c.connect(t.Context())
		if err == nil {
			_ = conn.Close()
		}
		return err
	}
	if err := try(w.client(cluster, key, "one", "")); err != nil {
		t.Errorf("its own key: %v", err)
	}
	if err := try(w.client(cluster, foreign, "one", "")); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("the key of another cluster: %v", err)
	}
	if err := try(w.client(uuid.New(), key, "one", "")); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("no such cluster: %v", err)
	}
	if err := try(w.client(cluster, key, "", "")); err == nil || !strings.Contains(err.Error(), "426") {
		t.Errorf("no name: %v", err)
	}
	c := w.client(cluster, key, "one", "")
	c.Name = "other.test"
	if err := try(c); err == nil {
		t.Error("the certificate is for another name")
	}
	c = w.client(cluster, key, "one", "")
	c.Authorities = x509.NewCertPool()
	if err := try(c); err == nil {
		t.Error("the certificate is from someone else")
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, w.server.URL+Path+cluster.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := w.server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUpgradeRequired {
		t.Errorf("a browser: %s", response.Status)
	}
}

func TestDialEndsWithItsContext(t *testing.T) {
	w := newWorld(t)
	cluster, key := w.cluster()
	c := w.client(cluster, key, "one", "")
	// nobody there takes the streams
	conn, err := c.connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	w.connected(cluster, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := w.hub.Dial(ctx, cluster); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > time.Second {
		t.Errorf("%v after %s", err, time.Since(started))
	}
}
