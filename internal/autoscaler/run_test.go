package autoscaler

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/autoscaler/protos"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

type buffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

// startRunner runs a runner until stop, or the end of the test.
func startRunner(t *testing.T, r *Runner) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Error("the runner does not end")
		}
	}
	t.Cleanup(stop)
	return stop
}

func until(t *testing.T, what string, limit time.Duration, fits func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); !fits(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not reached: %s", what)
		}
	}
}

// program is a script in place of cluster-autoscaler, with a runner for it.
func program(t *testing.T, m *memory, script string) (*Runner, *buffer) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "program")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil { // #nosec G306 -- a program
		t.Fatal(err)
	}
	log := &buffer{}
	logger := logrus.New()
	logger.SetOutput(log)
	logger.SetLevel(logrus.DebugLevel)
	r := New(m, m, Settings{Program: path, ScaleDownAfter: time.Minute}, logger)
	r.every, r.firstPause = 20*time.Millisecond, time.Millisecond
	r.allow = func(context.Context, string, *pki.Bundle) error { return nil }
	return r, log
}

func lines(path string) []string {
	data, _ := os.ReadFile(path)
	return strings.Fields(string(data))
}

// There is one for every cluster that works and has a node group for it, as long as it has.
func TestOneForEachCluster(t *testing.T) {
	m, out := &memory{}, t.TempDir()
	a, b, plain := m.addCluster("https://a:6443"), m.addCluster("https://b:6443"), m.addCluster("https://c:6443")
	for _, id := range []uuid.UUID{a, b, plain} {
		if _, err := pki.Ensure(t.Context(), m, id); err != nil {
			t.Fatal(err)
		}
	}
	ga := m.addGroup(a, store.NodeGroup{Name: "g", MaxSize: 1})
	m.addGroup(b, store.NodeGroup{Name: "g", MaxSize: 1})
	m.addGroup(b, store.NodeGroup{Name: "h", MaxSize: 1})
	fixed := m.addGroup(plain, store.NodeGroup{Name: "g", MaxSize: 1})
	set := func(id uuid.UUID, on bool) {
		if err := m.change(id, func(g *store.NodeGroup) { g.Autoscaling = on }); err != nil {
			t.Error(err)
		}
	}
	set(fixed, false)
	started, ended, about := filepath.Join(out, "started"), filepath.Join(out, "ended"), filepath.Join(out, "about")
	r, _ := program(t, m, `
trap 'echo x >> `+ended+`; exit 0' TERM
{ env; pwd; ls -ln; cat kubeconfig; printf '%s\n' "$@"; } > `+about+`.$$
echo x >> `+started+`
while :; do sleep 0.05; done
`)
	t.Setenv("OVIRT_K8S_SERVICE__ENGINE__PASSWORD", "hunter2")
	stop := startRunner(t, r)
	until(t, "two", 10*time.Second, func() bool { return len(lines(started)) == 2 })
	set(ga, false)
	until(t, "one ends", 10*time.Second, func() bool { return len(lines(ended)) == 1 })
	set(ga, true)
	until(t, "and is back", 10*time.Second, func() bool { return len(lines(started)) == 3 })
	stop()
	if n := len(lines(ended)); n != 3 {
		t.Errorf("%d have ended", n)
	}
	files, _ := filepath.Glob(about + ".*")
	for _, path := range files {
		data, _ := os.ReadFile(path)
		text := string(data)
		if strings.Contains(text, "hunter2") || !strings.Contains(text, "--cloud-provider=externalgrpc") || !strings.Contains(text, "server: https://") {
			t.Error(text)
		}
		_, dir, _ := strings.Cut(text, "HOME=")
		dir, _, _ = strings.Cut(dir, "\n")
		// #nosec G703 -- the directory of the test
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) || !strings.Contains(dir, "ovks-autoscaler-") {
			t.Errorf("%s with the keys is still there: %v", dir, err)
		}
	}
	if len(files) != 3 {
		t.Errorf("%v", files)
	}
}

// The API of a cluster is away while its control plane is replaced: that is not told, however long it takes.
func TestAPIAway(t *testing.T) {
	t.Parallel()
	m := &memory{}
	cluster := m.addCluster("https://a:6443")
	if _, err := pki.Ensure(t.Context(), m, cluster); err != nil {
		t.Fatal(err)
	}
	m.addGroup(cluster, store.NodeGroup{Name: "g", MaxSize: 1})
	started := filepath.Join(t.TempDir(), "started")
	r, _ := program(t, m, "echo x >> "+started+"\nexec sleep 60\n")
	var asked atomic.Int32
	r.allow = func(context.Context, string, *pki.Bundle) error {
		if asked.Add(1) <= 2*tellAfter {
			return &awayError{errors.New("connection refused")}
		}
		return nil
	}
	stop := startRunner(t, r)
	until(t, "it runs", 20*time.Second, func() bool { return len(lines(started)) == 1 })
	stop()
	if len(m.events) != 0 {
		t.Errorf("%+v", m.events)
	}
}

// What cannot run is tried again, and told once.
func TestFailure(t *testing.T) {
	t.Parallel()
	m := &memory{}
	cluster := m.addCluster("https://a:6443")
	if _, err := pki.Ensure(t.Context(), m, cluster); err != nil {
		t.Fatal(err)
	}
	m.addGroup(cluster, store.NodeGroup{Name: "g", MaxSize: 1})
	count := filepath.Join(t.TempDir(), "count")
	r, log := program(t, m, "echo x >> "+count+"\necho 'I1229 fine' >&2\necho 'F1229 no such flag' >&2\nexit 3\n")
	stop := startRunner(t, r)
	until(t, "many times", 20*time.Second, func() bool { return len(lines(count)) > tellAfter+2 })
	stop()
	if len(m.events) != 1 || m.events[0].Type != openapi.EventTypeWarning || !strings.Contains(m.events[0].Message, "no such flag") {
		t.Errorf("%+v", m.events)
	}
	if text := log.String(); !strings.Contains(text, `level=warning msg="F1229 no such flag"`) || !strings.Contains(text, `level=debug msg="I1229 fine"`) {
		t.Error(text)
	}
}

// Who has no certificate of this authority gets nothing, and the cluster is the one in it.
func TestCertificates(t *testing.T) {
	t.Parallel()
	m := &memory{}
	mine, other := m.addCluster(""), m.addCluster("")
	g, theirs := m.addGroup(mine, store.NodeGroup{Name: "g", MaxSize: 2}), m.addGroup(other, store.NodeGroup{Name: "g", MaxSize: 2})
	r, _ := program(t, m, "")
	own, address, stop, err := r.listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	stranger, err := newAuthority()
	if err != nil {
		t.Fatal(err)
	}
	size := func(id uuid.UUID, by func(*tls.Config)) error {
		config := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: x509.NewCertPool()}
		config.RootCAs.AddCert(own.certificate)
		by(config)
		connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(config)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = connection.Close() }()
		_, err = protos.NewCloudProviderClient(connection).NodeGroupTargetSize(t.Context(), &protos.NodeGroupTargetSizeRequest{Id: id.String()})
		return err
	}
	signed := func(by *authority) func(*tls.Config) {
		return func(config *tls.Config) {
			public, private, err := by.client(mine, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			pair, err := tls.X509KeyPair(public, private)
			if err != nil {
				t.Fatal(err)
			}
			config.Certificates = []tls.Certificate{pair}
		}
	}
	expect(t, "its own", size(g, signed(own)), codes.OK)
	expect(t, "of another cluster", size(theirs, signed(own)), codes.NotFound)
	expect(t, "no certificate", size(g, func(*tls.Config) {}), codes.Unavailable)
	expect(t, "of another authority", size(g, signed(stranger)), codes.Unavailable)
	if host, _, err := net.SplitHostPort(address); err != nil || host != "127.0.0.1" {
		t.Error(address)
	}
}
