package httpapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/bootstrap"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

// nodes answers with an error, or a configuration without one.
type nodes struct {
	err   error
	token string
}

func (n *nodes) Bootstrap(_ context.Context, _ uuid.UUID, _, token secret.Text) (*openapi.BootstrapConfig, error) {
	n.token = token.Reveal()
	return &openapi.BootstrapConfig{Action: openapi.BootstrapActionJoin, NodeName: "n"}, n.err
}

func (n *nodes) Snapshot(_ context.Context, _ uuid.UUID, _, token secret.Text) (io.ReadCloser, int64, error) {
	n.token = token.Reveal()
	return io.NopCloser(strings.NewReader("all data")), 8, n.err
}

func (n *nodes) Report(_ context.Context, _ openapi.NodeReport, token secret.Text) error {
	n.token = token.Reveal()
	return n.err
}

func TestNodes(t *testing.T) {
	const vm = `{"vm_id":"3f0c1c52-9d2b-4a7e-8f61-0d6f5b1c2a34","bootstrap_key":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`
	var logs bytes.Buffer
	logger, err := logging.New(&logs, "debug")
	if err != nil {
		t.Fatal(err)
	}
	service := &nodes{}
	h := info(true, nil)
	h.Nodes, h.Logger = service, logger
	handler := newTest(t, &logs, map[string]Authenticator{"instanceToken": InstanceToken}, h)
	send := func(path, body, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("X-Auth-Token", token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	for _, c := range []struct {
		err               error
		bootstrap, report int
		retry             string
	}{
		{nil, 200, 204, ""},
		{&bootstrap.WaitError{After: 10 * time.Second}, 202, 0, "10"},
		{&bootstrap.TooManyError{After: 200 * time.Millisecond}, 429, 429, "1"},
		{bootstrap.ErrUnauthorized, 401, 401, ""},
		{&bootstrap.ForbiddenError{Reason: "no"}, 403, 403, ""},
		{&bootstrap.UnavailableError{What: "the engine", Err: errors.New("dial 192.0.2.1")}, 502, 502, ""},
		{errors.New("broken"), 500, 500, ""},
	} {
		service.err = c.err
		for path, want := range map[string]int{"/node/v1/bootstrap": c.bootstrap, "/node/v1/report": c.report} {
			body := vm + "}"
			if path == "/node/v1/report" {
				body = vm + `,"state":"Running","step":"kubeadm"}`
			}
			if want == 0 {
				continue
			}
			service.token = ""
			answer := send(path, body, "hidden-token")
			if answer.Code != want || answer.Header().Get("Retry-After") != c.retry || service.token != "hidden-token" {
				t.Errorf("%s, %v: %d %v %s", path, c.err, answer.Code, answer.Header(), answer.Body)
			}
			if strings.Contains(answer.Body.String(), "192.0.2.1") {
				t.Errorf("%s tells the inside: %s", path, answer.Body)
			}
		}
	}
	if answer := send("/node/v1/bootstrap", vm+"}", ""); answer.Code != http.StatusUnauthorized {
		t.Errorf("without a token: %d", answer.Code)
	}
	if text := logs.String(); strings.Contains(text, "hidden-token") || strings.Contains(text, "0123456789abcdef") || !strings.Contains(text, "192.0.2.1") {
		t.Errorf("the log: %s", text)
	}
}
