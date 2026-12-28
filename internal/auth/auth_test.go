package auth

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

func start(t *testing.T, settings config.Auth) (*fake.Engine, *Users) {
	t.Helper()
	server := fake.NewEngine(t)
	web, err := clients.NewHTTP("", clients.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	return server, New(engine.New(server.URL, "", secret.Text{}, web), settings)
}

func TestRoles(t *testing.T) {
	system := config.Auth{RoleID: fake.SuperUser}
	server, users := start(t, system)
	server.AddAccount("plain@internal", "pw", fake.UserRole)
	server.AddAccount("nobody@internal", "pw")
	server.AddAccount("other@internal", "pw", fake.SuperUser)
	pw := secret.New("pw")
	for login, want := range map[string]error{"plain@internal": ErrRole, "nobody@internal": ErrRole, "other@internal": nil} {
		if _, _, err := users.SignIn(t.Context(), login, pw); !errors.Is(err, want) {
			t.Errorf("%s: %v", login, err)
		}
	}
	if _, _, err := users.SignIn(t.Context(), "other@internal", secret.New("wrong")); !errors.Is(err, ErrPassword) {
		t.Errorf("wrong password: %v", err)
	}
	token, until, err := users.SignIn(t.Context(), fake.Username, fake.Password)
	if err != nil || until != nil {
		t.Fatalf("until %v, %v", until, err)
	}
	if name, err := users.Check(t.Context(), token); err != nil || name != fake.Username+"-authz" {
		t.Errorf("%q, %v", name, err)
	}
	if _, err := users.Check(t.Context(), secret.New("made-up")); !errors.Is(err, ErrToken) {
		t.Errorf("made-up token: %v", err)
	}
}

func TestRoleOnAnObject(t *testing.T) {
	for _, anywhere := range []bool{false, true} {
		// the role is one that lets its owner see the users, as an administrative one does
		server, users := start(t, config.Auth{RoleID: fake.UserRole, AnyObject: anywhere})
		server.AddAccount("team@internal", "pw", fake.SuperUser)
		server.GrantOnObject("team@internal", fake.UserRole)
		_, _, err := users.SignIn(t.Context(), "team@internal", secret.New("pw"))
		if anywhere && err != nil || !anywhere && !errors.Is(err, ErrRole) {
			t.Errorf("anywhere %t: %v", anywhere, err)
		}
	}
}

func TestCache(t *testing.T) {
	server, users := start(t, config.Auth{RoleID: fake.SuperUser, CacheTime: time.Minute})
	now := time.Now()
	users.now = func() time.Time { return now }
	token, _, err := users.SignIn(t.Context(), fake.Username, fake.Password)
	if err != nil {
		t.Fatal(err)
	}
	server.ExpireTokens()
	now = now.Add(59 * time.Second)
	if _, err := users.Check(t.Context(), token); err != nil {
		t.Errorf("within a minute: %v", err)
	}
	now = now.Add(time.Second)
	if _, err := users.Check(t.Context(), token); !errors.Is(err, ErrToken) {
		t.Errorf("after a minute: %v", err)
	}
	// the next one let in clears out what has ended
	if _, _, err := users.SignIn(t.Context(), fake.Username, fake.Password); err != nil || len(users.known) != 1 {
		t.Errorf("%d kept, %v", len(users.known), err)
	}
}

// A broken engine is not the fault of the user, and lets nobody in.
func TestBrokenEngine(t *testing.T) {
	server, users := start(t, config.Auth{RoleID: fake.SuperUser})
	for _, operation := range []string{"signIn", "getApi", "getUser", "listUserRoles"} {
		server.Fail(operation, fake.Status(http.StatusInternalServerError))
		_, _, err := users.SignIn(t.Context(), fake.Username, fake.Password)
		if err == nil || errors.Is(err, ErrPassword) || errors.Is(err, ErrRole) || errors.Is(err, ErrToken) || clients.Describe(err) == "" {
			t.Errorf("%s: %v", operation, err)
		}
	}
}
