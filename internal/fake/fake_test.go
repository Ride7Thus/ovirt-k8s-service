package fake

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// recorder is a test that takes note of its errors.
type recorder struct {
	testing.TB
	errors []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func send(t *testing.T, method, address, token, body string) (int, string) {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, address, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Auth-Token", token)
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(answer)
}

// A fake that lets everything pass would be worth nothing.
func TestViolationsAreFound(t *testing.T) {
	record := &recorder{TB: t}
	engine, provider := NewEngine(record), NewOVN(record)
	service := NewAutoscaling(record, engine, provider)
	engine.tokens["token"], provider.tokens["token"] = Username, true

	tests := map[string]struct{ method, address, body, complaint string }{
		"a field of the wrong type": {http.MethodPost, service.URL + "/v2/launch-templates",
			`{"name": 1, "version": {"template_id": "0000000a-000a-000a-000a-000000000398"}}`, "the request is not in the contract"},
		"a field missing": {http.MethodPost, service.URL + "/v2/groups",
			`{"name": "x"}`, "the request is not in the contract"},
		"an unknown attribute": {http.MethodPost, provider.URL + "/octavia/v2/lbaas/loadbalancers",
			`{"loadbalancer": {"vip_subnet_id": "x", "nonsense": 1}}`, "the request is not in the contract"},
		"a value that is not possible": {http.MethodPost, provider.URL + "/octavia/v2/lbaas/loadbalancers",
			`{"loadbalancer": {"listeners": [{"protocol": "HTTP", "protocol_port": 80}]}}`, "the request is not in the contract"},
		"an unknown path":           {http.MethodGet, service.URL + "/v2/nonsense", "", "is not in the contract"},
		"an operation nobody wrote": {http.MethodGet, service.URL + "/v2/cluster-profiles", "", "is not written"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			record.errors = nil
			status, _ := send(t, test.method, test.address, "token", test.body)
			if status < 400 || len(record.errors) != 1 || !strings.Contains(record.errors[0], test.complaint) {
				t.Errorf("answered %d, complaints: %v", status, record.errors)
			}
		})
	}

	t.Run("an answer", func(t *testing.T) {
		record.errors = nil
		provider.networks.add(object{"id": "no UUID"})
		send(t, http.MethodGet, provider.URL+"/neutron/v2.0/networks", "token", "")
		if len(record.errors) != 1 || !strings.Contains(record.errors[0], "the answer is not in the contract") {
			t.Errorf("complaints: %v", record.errors)
		}
	})
}
