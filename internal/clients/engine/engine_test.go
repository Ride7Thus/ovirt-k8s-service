package engine_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

func start(t *testing.T) (*fake.Engine, *engine.Client) {
	t.Helper()
	server := fake.NewEngine(t)
	web, err := clients.NewHTTP("", clients.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	return server, engine.New(server.URL+"/", fake.Username, fake.Password, web)
}

func TestRead(t *testing.T) {
	server, client := start(t)
	version, err := client.Version(t.Context())
	if err != nil || version != "4.5.6-1.el9" {
		t.Errorf("version %q, %v", version, err)
	}
	id := server.AddTemplate("ovks-1.37")
	template, err := client.Template(t.Context(), id)
	if err != nil || template.ID != id || template.Name != "ovks-1.37" || template.Status != "ok" {
		t.Errorf("template %+v, %v", template, err)
	}
	domains, err := client.StorageDomains(t.Context())
	if err != nil || len(domains) != 1 {
		t.Fatalf("%+v, %v", domains, err)
	}
	if disks, err := client.TemplateDisks(t.Context(), id); err != nil || len(disks.Domains) != 1 || disks.Domains[0] != domains[0].ID ||
		disks.Largest != fake.TemplateDisk {
		t.Errorf("the disks of the template: %+v, %v", disks, err)
	}
	if disks, err := client.TemplateDisks(t.Context(), uuid.NewString()); err != nil || len(disks.Domains) > 0 || disks.Largest != 0 {
		t.Errorf("the disks of no template: %+v, %v", disks, err)
	}
	id = server.AddVnicProfile("nodes", "k8s")
	profile, err := client.VnicProfile(t.Context(), id)
	if err != nil || profile.ID != id || profile.Name != "nodes" || profile.NetworkName != "k8s" {
		t.Errorf("profile %+v, %v", profile, err)
	}
	server.Launch(uuid.NewString(), "dev-cp-1")
	server.Launch(uuid.NewString(), "other")
	for prefix, n := range map[string]int{"": 2, "dev-": 1, "none-": 0} {
		if nics, err := client.NICs(t.Context(), prefix); err != nil || len(nics) != n {
			t.Errorf("the NICs of %q: %v, %v", prefix, nics, err)
		}
	}
	if _, err := client.Template(t.Context(), uuid.NewString()); !clients.IsNotFound(err) {
		t.Errorf("no template: %v", err)
	}
}

// The web server of the engine is there some seconds before the engine: nothing is gone then.
func TestStartingEngine(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/sso/") {
			_, _ = w.Write([]byte(`{"access_token":"x"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("<html><head><title>Error</title></head><body>404 - Not Found</body></html>"))
	}))
	t.Cleanup(server.Close)
	client := engine.New(server.URL, fake.Username, fake.Password, server.Client())
	_, err := client.Disk(t.Context(), uuid.NewString())
	var refusal *clients.Error
	if !errors.As(err, &refusal) || refusal.Status != http.StatusNotFound || clients.IsNotFound(err) || clients.IsRefused(err) {
		t.Errorf("%v", err)
	}
}

func TestExpiredToken(t *testing.T) {
	server, client := start(t)
	for range 2 {
		if _, err := client.Version(t.Context()); err != nil {
			t.Fatal(err)
		}
		server.ExpireTokens()
	}
	if signIns := len(server.Changes()); signIns != 2 {
		t.Errorf("signed in %d times", signIns)
	}
}

func TestWrongPassword(t *testing.T) {
	_, client := start(t)
	_, _, err := client.SignIn(t.Context(), fake.Username, secret.New("another"))
	if !clients.IsForbidden(err) || !strings.Contains(err.Error(), "Cannot authenticate user") {
		t.Errorf("got %v", err)
	}
	if strings.Contains(err.Error(), "another") {
		t.Error("the password is in the error")
	}
}

func TestErrorText(t *testing.T) {
	server, client := start(t)
	server.Fail("getApi", fake.Status(http.StatusInternalServerError))
	_, err := client.Version(t.Context())
	if err == nil || err.Error() != "engine answered 500: made to fail" {
		t.Errorf("got %v", err)
	}
	// a page in HTML, as for all requests without a good token
	server.AddAccount("a'b@internal", "pw")
	token, _, err := client.SignIn(t.Context(), "a'b@internal", secret.New("pw"))
	if err != nil {
		t.Fatal(err)
	}
	want := "engine answered 401: The user a'b@internal-authz with profile [internal] is not authorized to perform login"
	if _, err := client.As(token).Self(t.Context()); err == nil || err.Error() != want {
		t.Errorf("got %v", err)
	}
}

// The engine loses a task when it has no host at its end, and the disk stays locked: the administrator is told.
func TestLostTask(t *testing.T) {
	var deleted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleted.Store(true)
		}
		if strings.HasPrefix(r.URL.Path, "/sso/") {
			_, _ = w.Write([]byte(`{"access_token":"x"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"1","status":"locked"}`))
	}))
	defer server.Close()
	web, err := clients.NewHTTP("", clients.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	var said string
	importer := &engine.Importer{
		Client: engine.New(server.URL, fake.Username, fake.Password, web), Web: web, Pause: time.Millisecond,
		Say: func(format string, values ...any) {
			said += fmt.Sprintf(format, values...)
			interrupt()
		},
	}
	if _, err := importer.Import(ctx, engine.Image{Name: "image"}); !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
	if !strings.Contains(said, `says "locked"`) || !strings.Contains(said, "restart ovirt-engine") {
		t.Errorf("%q", said)
	}
	if !deleted.Load() {
		t.Error("the disk is left behind")
	}
}
