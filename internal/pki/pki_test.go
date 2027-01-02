package pki

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v4"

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
	if m.values == nil {
		m.values = map[string]secret.Text{}
	}
	if old, ok := m.values[cluster.String()+name]; ok {
		return old, nil
	}
	m.values[cluster.String()+name] = value
	return value, nil
}

func bundle(t *testing.T) *Bundle {
	t.Helper()
	b, err := Ensure(t.Context(), &memory{}, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A cluster whose authorities change is lost, so whoever comes second gets the first ones.
func TestEnsureMakesThemOnce(t *testing.T) {
	secrets, cluster := &memory{}, uuid.New()
	if _, err := Load(t.Context(), secrets, cluster); err != store.ErrNotFound { //nolint:errorlint // unwrapped
		t.Errorf("before: %v", err)
	}
	hashes := make([]string, 8)
	var wait sync.WaitGroup
	for i := range hashes {
		wait.Go(func() {
			b, err := Ensure(t.Context(), secrets, cluster)
			if err != nil {
				t.Error(err)
				return
			}
			hashes[i] = b.CAHash()
		})
	}
	wait.Wait()
	loaded, err := Load(t.Context(), secrets, cluster)
	if err != nil {
		t.Fatal(err)
	}
	for _, hash := range hashes {
		if hash != loaded.CAHash() {
			t.Errorf("%s instead of %s", hash, loaded.CAHash())
		}
	}
	other, err := Ensure(t.Context(), secrets, uuid.New())
	if err != nil || other.CAHash() == loaded.CAHash() {
		t.Errorf("two clusters have the same authority, %v", err)
	}
}

func TestDamagedSecret(t *testing.T) {
	good := bundle(t)
	mixed := *good
	mixed.cluster.pair.Private = good.etcd.pair.Private
	for name, value := range map[string]secret.Text{
		"no JSON": secret.New("hidden"), "empty": secret.New("{}"), "the key of another one": mixed.encode(),
	} {
		if _, err := decode(value, uuid.New()); err == nil || strings.Contains(err.Error(), "hidden") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFiles(t *testing.T) {
	b := bundle(t)
	want := map[string]string{
		"ca.crt": "0644", "ca.key": "0600", "front-proxy-ca.crt": "0644", "front-proxy-ca.key": "0600",
		"etcd/ca.crt": "0644", "etcd/ca.key": "0600", "sa.pub": "0644", "sa.key": "0600",
	}
	files := b.ControlPlaneFiles()
	if len(files) != len(want) {
		t.Errorf("%d files", len(files))
	}
	for _, f := range files {
		name := strings.TrimPrefix(f.Path, "/etc/kubernetes/pki/")
		if want[name] != f.Mode {
			t.Errorf("%s has the mode %s", f.Path, f.Mode)
		}
		if private := strings.Contains(f.Content.Reveal(), "PRIVATE KEY"); private != (f.Mode == "0600") {
			t.Errorf("%s: private %t, mode %s", f.Path, private, f.Mode)
		}
	}
	// what a worker gets
	if worker := b.CAHash() + b.CACertificate(); strings.Contains(worker, "PRIVATE KEY") {
		t.Error("a worker gets a private key")
	}
	if !strings.HasPrefix(b.CAHash(), "sha256:") || len(b.CAHash()) != len("sha256:")+64 {
		t.Errorf("hash %s", b.CAHash())
	}
}

func TestKeysDoNotPrint(t *testing.T) {
	b := bundle(t)
	encoded, err := json.Marshal(map[string]any{"bundle": b})
	if err != nil {
		t.Fatal(err)
	}
	file, _, err := b.AdminKubeconfig("prod", "https://192.0.2.1:6443", "admin@internal", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf("%v %+v %#v %s %v %+v", b, b, b, encoded, b.ControlPlaneFiles(), file)
	for _, part := range []string{"PRIVATE KEY", "client-key-data", b.cluster.pair.Private[40:80]} {
		if strings.Contains(text, part) {
			t.Errorf("%q is printed", part)
		}
	}
}

func certificateOf(t *testing.T, file secret.Text) (tls.Certificate, kubeconfig) {
	t.Helper()
	var config kubeconfig
	if err := yaml.Unmarshal([]byte(file.Reveal()), &config); err != nil {
		t.Fatal(err)
	}
	user := config.Users[0].User
	certificate, err := base64.StdEncoding.DecodeString(user.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	key, err := base64.StdEncoding.DecodeString(user.Key)
	if err != nil {
		t.Fatal(err)
	}
	both, err := tls.X509KeyPair(certificate, key)
	if err != nil {
		t.Fatal(err)
	}
	return both, config
}

func TestAdminKubeconfig(t *testing.T) {
	b := bundle(t)
	before := time.Now()
	file, expires, err := b.AdminKubeconfig("prod", "https://192.0.2.1:6443", "admin@internal", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if left := expires.Sub(before); left < 24*time.Hour-2*time.Second || left > 24*time.Hour+2*time.Second {
		t.Errorf("valid for %s", left)
	}
	pair, config := certificateOf(t, file)
	leaf := pair.Leaf
	if leaf.Subject.CommonName != "ovks:admin@internal" || len(leaf.Subject.Organization) != 1 ||
		leaf.Subject.Organization[0] != "ovks:admins" || !leaf.NotAfter.Equal(expires) || leaf.IsCA {
		t.Errorf("subject %s, until %s, CA %t", leaf.Subject, leaf.NotAfter, leaf.IsCA)
	}
	if config.CurrentContext != "prod" || config.Clusters[0].Cluster.Server != "https://192.0.2.1:6443" ||
		config.Contexts[0].Context.User != config.Users[0].Name {
		t.Errorf("%s, %s", config.CurrentContext, config.Clusters[0].Cluster.Server)
	}
	if ca, err := base64.StdEncoding.DecodeString(config.Clusters[0].Cluster.Authority); err != nil || string(ca) != b.CACertificate() {
		t.Errorf("another authority, %v", err)
	}

	if _, _, err := b.AdminKubeconfig("prod", "https://192.0.2.1:6443", "", time.Hour); err == nil {
		t.Error("a kubeconfig for nobody")
	}
	if _, err := b.ClientCertificate("x", nil, 0); err == nil {
		t.Error("a certificate without a lifetime")
	}
	// never longer than the authority itself
	_, expires, err = b.AdminKubeconfig("prod", "https://192.0.2.1:6443", "x", 2*authorityValidity)
	if err != nil || !expires.Equal(b.cluster.certificate.NotAfter) {
		t.Errorf("until %s, %v", expires, err)
	}
}

// The server checks as the Kubernetes API does. The one of a real API is in kubernetes_test.go.
func TestExpiredAndForeignCertificates(t *testing.T) {
	b, other := bundle(t), bundle(t)
	pool := x509.NewCertPool()
	pool.AddCert(b.cluster.certificate)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS13}
	server.Config.ErrorLog = nil
	server.StartTLS()
	t.Cleanup(server.Close)

	try := func(from *Bundle, ttl time.Duration, wait time.Duration) error {
		file, _, err := from.AdminKubeconfig("prod", server.URL, "admin@internal", ttl)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(wait)
		pair, _ := certificateOf(t, file)
		transport := server.Client().Transport.(*http.Transport).Clone()
		transport.TLSClientConfig.Certificates = []tls.Certificate{pair}
		defer transport.CloseIdleConnections()
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := transport.RoundTrip(r)
		if err == nil {
			_ = response.Body.Close()
		}
		return err
	}
	if err := try(b, time.Hour, 0); err != nil {
		t.Errorf("a good one: %v", err)
	}
	if err := try(b, time.Second, 1100*time.Millisecond); err == nil {
		t.Error("an expired one is accepted")
	}
	if err := try(other, time.Hour, 0); err == nil {
		t.Error("the one of another cluster is accepted")
	}
}
