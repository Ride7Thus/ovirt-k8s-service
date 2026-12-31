package engine_test

import (
	"net/http"
	"strings"
	"testing"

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
	if ids, err := client.TemplateDomains(t.Context(), id); err != nil || len(ids) != 1 || ids[0] != domains[0].ID {
		t.Errorf("the disks of the template are in %v, %v", ids, err)
	}
	if ids, err := client.TemplateDomains(t.Context(), uuid.NewString()); err != nil || len(ids) > 0 {
		t.Errorf("the disks of no template: %v, %v", ids, err)
	}
	id = server.AddVnicProfile("nodes", "k8s")
	profile, err := client.VnicProfile(t.Context(), id)
	if err != nil || profile.ID != id || profile.Name != "nodes" || profile.NetworkName != "k8s" {
		t.Errorf("profile %+v, %v", profile, err)
	}
	if _, err := client.Template(t.Context(), uuid.NewString()); !clients.IsNotFound(err) {
		t.Errorf("no template: %v", err)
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
