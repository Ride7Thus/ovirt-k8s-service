package setup

import (
	"context"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

type kept struct{}

func (kept) ClusterSecret(context.Context, uuid.UUID, string) (secret.Text, error) {
	return secret.Text{}, store.ErrNotFound
}

func (kept) AddClusterSecret(_ context.Context, _ uuid.UUID, _ string, value secret.Text) (secret.Text, error) {
	return value, nil
}

// A host of its own knows nothing of the engine but what it is told.
func TestSeparateHost(t *testing.T) {
	engine := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ovirt-engine/api" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer engine.Close()
	engine.Config.ErrorLog = logging.Standard(logging.Discard())
	s := newSetup(t)
	const ca = "/root/ca.pem"
	put(t, s.host(ca), "a comment\n"+string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: engine.Certificate().Raw})))
	args := []string{"host", "--engine-url", engine.URL + "/ovirt-engine/", "--public-host", strings.TrimPrefix(engine.URL, "https://"), "--engine-ca-file"}

	authorities, err := pki.Ensure(t.Context(), kept{}, uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	put(t, s.host(ca+".other"), authorities.CACertificate())
	if err := s.Run(t.Context(), append(args, ca+".other")); err == nil || !strings.Contains(err.Error(), "the engine: ") {
		t.Errorf("another authority: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(s.Dir, "conf.d", "*")); len(left) > 0 {
		t.Errorf("written before it was checked: %v", left)
	}

	if err := s.Run(t.Context(), append(args, ca)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(s.out.String(), "WARNING") {
		t.Error(s.out.String())
	}
	c := s.load(t)
	trusted := filepath.Join(s.PKIDir, engineCA)
	if c.Engine.URL != engine.URL+"/ovirt-engine" || c.Engine.CAFile != trusted || c.API.PublicCAFile != trusted ||
		c.API.PublicURL != engine.URL+"/ovirt-k8s-service-api" || c.Autoscaling.URL != engine.URL+"/ovirt-autoscaling-api" ||
		c.ProviderOVN.KeystoneURL != "https://127.0.0.1:35357/v2.0" {
		t.Errorf("%+v", c)
	}
	mode(t, trusted, 0o640)

	// the Apache of this host has a certificate of another authority
	if err := s.Run(t.Context(), append(args, ca, "--public-ca-file", ca+".other")); err != nil {
		t.Fatal(err)
	}
	if c := s.load(t); c.API.PublicCAFile != filepath.Join(s.PKIDir, publicCA) || c.Engine.CAFile != trusted {
		t.Errorf("%+v", c)
	}
	if out := s.out.String(); !strings.Contains(out, "WARNING: the nodes would not trust") || !strings.Contains(out, "notification-ca-file") {
		t.Error(out)
	}

	// its Apache does not run yet
	closed, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	s.out.Reset()
	if err := s.Run(t.Context(), append(args, ca, "--public-host", closed.Addr().String())); err != nil {
		t.Fatal(err)
	}
	if out := s.out.String(); !strings.Contains(out, "start its Apache") || strings.Contains(out, "would not trust") {
		t.Error(out)
	}

	put(t, s.host(engineConfDir+"/10-setup-protocols.conf"), "")
	if err := s.Run(t.Context(), append(args, ca)); err == nil || !strings.Contains(err.Error(), "this is the host of the engine") {
		t.Errorf("on the host of the engine: %v", err)
	}
}

// The user is made on the host of the engine, by hand.
func TestGivenPassword(t *testing.T) {
	server := fake.NewEngine(t)
	server.AddLogin(principal, "given")
	s := newSetup(t, "OVIRT_K8S_SERVICE__ENGINE__URL="+server.URL)
	run := func(args ...string) error {
		return s.Run(t.Context(), append([]string{"engine-user", "--admin-user", fake.Username}, args...))
	}
	s.answers = []secret.Text{secret.New("mistyped")}
	if err := run(); err == nil {
		t.Error("a password the engine does not take")
	}
	if _, err := os.Stat(filepath.Join(s.Dir, engineSecret)); err == nil {
		t.Error("it was written")
	}
	s.answers = []secret.Text{secret.New("given"), fake.Password}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil { // nothing is asked for any more
		t.Error(err)
	}
	server.AddLogin(principal, "newer")
	put(t, s.host("/root/password"), "newer\n")
	if err := run("--rotate", "--password-file", "password"); err == nil {
		t.Error("a file of the container")
	}
	if err := run("--rotate", "--password-file", "/root/password"); err != nil {
		t.Fatal(err)
	}
	if c := s.load(t); c.Engine.Password.Reveal() != "newer" || c.Engine.Username != principal {
		t.Errorf("%s", c.Engine.Username)
	}
	mode(t, filepath.Join(s.Dir, engineSecret), 0o640)
}
