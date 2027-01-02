package link

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

type values map[string]secret.Text

func (v values) ServiceValue(_ context.Context, name string, create func() (secret.Text, error)) (secret.Text, error) {
	if stored, ok := v[name]; ok {
		return stored, nil
	}
	made, err := create()
	v[name] = made
	return made, err
}

// shake connects with the authority and returns the certificate of the server.
func shake(t *testing.T, i *Identity, authority, name string) (*x509.Certificate, error) {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(authority)) {
		t.Fatal("no certificate")
	}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", i.TLS())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		if conn, err := listener.Accept(); err == nil {
			_ = conn.(*tls.Conn).HandshakeContext(t.Context())
			_ = conn.Close()
		}
	}()
	dialer := tls.Dialer{Config: &tls.Config{RootCAs: pool, ServerName: name, MinVersion: tls.VersionTLS12, Time: i.now}}
	conn, err := dialer.DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return conn.(*tls.Conn).ConnectionState().PeerCertificates[0], nil
}

// The VMs have the certificate of the authority for good: it stays when the service starts again.
func TestIdentity(t *testing.T) {
	stored := values{}
	first, err := LoadIdentity(t.Context(), stored)
	if err != nil {
		t.Fatal(err)
	}
	again, err := LoadIdentity(t.Context(), stored)
	if err != nil {
		t.Fatal(err)
	}
	if again.Authority() != first.Authority() || strings.Contains(first.Authority(), "PRIVATE") {
		t.Fatal("another authority, or its key")
	}
	one, err := shake(t, again, first.Authority(), Name)
	if err != nil {
		t.Fatal(err)
	}
	if same, err := shake(t, again, first.Authority(), Name); err != nil || !same.Equal(one) {
		t.Errorf("a certificate for each connection, %v", err)
	}
	if _, err := shake(t, again, first.Authority(), "engine.example.com"); err == nil {
		t.Error("it is for every name")
	}
	stranger, err := LoadIdentity(t.Context(), values{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shake(t, stranger, first.Authority(), Name); err == nil {
		t.Error("another service passes for this one")
	}

	// a service that runs for years
	later := time.Now().Add(3 * 365 * 24 * time.Hour)
	again.now = func() time.Time { return later }
	if next, err := shake(t, again, first.Authority(), Name); err != nil || next.Equal(one) {
		t.Errorf("after three years: %v", err)
	}
}

func TestBrokenIdentity(t *testing.T) {
	if _, err := LoadIdentity(t.Context(), values{authoritySecret: secret.New("hunter2")}); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Error(err)
	}
}

// A local port leads to the API of the cluster, for a program that cannot dial by itself.
func TestServe(t *testing.T) {
	w := newWorld(t)
	cluster, key := w.cluster()
	api := w.api("one")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan struct{})
	go func() {
		w.client(cluster, key, "cp-1", api.Listener.Addr().String()).Run(ctx)
		close(done)
	}()
	for len(w.hub.Connections(cluster)) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() { w.hub.Serve(ctx, listener, cluster); close(served) }()
	dialer := tls.Dialer{Config: &tls.Config{RootCAs: poolOf(api.Certificate()), ServerName: "example.com"}}
	conn, err := dialer.DialContext(ctx, "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	stop()
	<-done
	<-served
}

// The service has started again: a request is there before the VMs are.
func TestSettling(t *testing.T) {
	w := newWorld(t)
	w.hub.settled = time.Now().Add(time.Minute)
	cluster, key := w.cluster()
	api := w.api("one")
	time.AfterFunc(200*time.Millisecond, func() { go w.client(cluster, key, "cp-1", api.Listener.Addr().String()).Run(t.Context()) })
	conn, err := w.hub.Dial(t.Context(), cluster)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	other, _ := w.cluster()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := w.hub.Dial(ctx, other); !errors.Is(err, ErrNone) {
		t.Error(err)
	}
}

func poolOf(c *x509.Certificate) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(c)
	return pool
}
