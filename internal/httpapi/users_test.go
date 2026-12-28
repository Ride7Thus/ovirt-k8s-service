package httpapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/auth"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

type listServer struct {
	handlers
	user string
}

func (s *listServer) ListClusters(ctx context.Context, _ openapi.ListClustersRequestObject) (openapi.ListClustersResponseObject, error) {
	s.user = userOf(ctx)
	return openapi.ListClusters200JSONResponse{}, nil
}

func TestSignIn(t *testing.T) {
	server := fake.NewEngine(t)
	server.AddAccount("plain@internal", "pw", fake.UserRole)
	web, err := clients.NewHTTP("", clients.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	users := auth.New(engine.New(server.URL, "", secret.Text{}, web), config.Auth{RoleID: fake.SuperUser})
	h := &listServer{handlers: info(true, nil)}
	h.Users = users
	var logs bytes.Buffer
	handler := newTest(t, &logs, map[string]Authenticator{"userBearer": UserToken(users), "userToken": UserToken(users)}, h)

	list := func(header, value string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/clusters", nil)
		if header != "" {
			r.Header.Set(header, value)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	// a token of another SSO client, WebAdmin for one
	admin, _, err := engine.New(server.URL, "", secret.Text{}, web).SignIn(t.Context(), fake.Username, fake.Password)
	if err != nil {
		t.Fatal(err)
	}
	plain, _, err := engine.New(server.URL, "", secret.Text{}, web).SignIn(t.Context(), "plain@internal", secret.New("pw"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		header, value string
		status        int
	}{
		{"", "", http.StatusUnauthorized},
		{"Authorization", "Basic " + admin.Reveal(), http.StatusUnauthorized},
		{"Authorization", "Bearer made-up", http.StatusUnauthorized},
		{"Authorization", "Bearer " + plain.Reveal(), http.StatusForbidden},
		{"X-Auth-Token", plain.Reveal(), http.StatusForbidden},
		{"Authorization", "Bearer " + admin.Reveal(), http.StatusOK},
		{"X-Auth-Token", admin.Reveal(), http.StatusOK},
	} {
		h.user = ""
		answer := list(c.header, c.value)
		if answer.Code != c.status || (h.user == fake.Username+"-authz") != (c.status == http.StatusOK) {
			t.Errorf("%s: %d %s, user %q", c.header, answer.Code, answer.Body, h.user)
		}
	}
	if answer := call(t, handler, http.MethodGet, "/v1/info", ""); answer.Code != http.StatusUnauthorized {
		t.Errorf("info without a token: %d", answer.Code)
	}

	signIn := func(body string) *httptest.ResponseRecorder {
		return call(t, handler, http.MethodPost, "/v1/tokens", body)
	}
	end := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	server.SetTokenEnd(end)
	answer := signIn(`{"username": "` + fake.Username + `", "password": "` + fake.Password.Reveal() + `"}`)
	if answer.Code != http.StatusCreated || !strings.Contains(answer.Body.String(), `"expires_at":"2027-01-02T03:04:05Z"`) {
		t.Errorf("sign in: %d", answer.Code)
	}
	if answer := signIn(`{"username": "plain@internal", "password": "pw"}`); answer.Code != http.StatusForbidden {
		t.Errorf("without the role: %d %s", answer.Code, answer.Body)
	}
	if answer := signIn(`{"username": "plain@internal", "password": "wr0ng"}`); answer.Code != http.StatusUnauthorized {
		t.Errorf("wrong password: %d %s", answer.Code, answer.Body)
	}
	server.Fail("signIn", fake.Status(http.StatusInternalServerError))
	if answer := signIn(`{"username": "plain@internal", "password": "pw"}`); answer.Code != http.StatusBadGateway {
		t.Errorf("no engine: %d %s", answer.Code, answer.Body)
	}
	for _, private := range []string{admin.Reveal(), plain.Reveal(), "wr0ng", fake.Password.Reveal()} {
		if strings.Contains(logs.String(), private) {
			t.Error("a password or a token is in the log")
		}
	}
	if answer := call(t, newTest(t, io.Discard, nil, info(true, nil)), http.MethodPost, "/v1/tokens", `{"username": "a", "password": "b"}`); answer.Code != http.StatusBadGateway {
		t.Errorf("without an engine: %d", answer.Code)
	}
}
