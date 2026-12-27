package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// oneCluster is a store with one cluster.
type oneCluster struct {
	cluster  store.Cluster
	secret   secret.Text
	events   []store.Event
	eventErr error
}

func (c *oneCluster) Cluster(_ context.Context, id uuid.UUID) (*store.Cluster, error) {
	if id != c.cluster.ID {
		return nil, store.ErrNotFound
	}
	return &c.cluster, nil
}

func (c *oneCluster) ClusterSecret(context.Context, uuid.UUID, string) (secret.Text, error) {
	if !c.secret.IsSet() {
		return secret.Text{}, store.ErrNotFound
	}
	return c.secret, nil
}

func (c *oneCluster) AddClusterSecret(_ context.Context, _ uuid.UUID, _ string, value secret.Text) (secret.Text, error) {
	c.secret = value
	return value, nil
}

func (c *oneCluster) AddEvent(_ context.Context, event store.Event) error {
	c.events = append(c.events, event)
	return c.eventErr
}

func TestCreateKubeconfig(t *testing.T) {
	endpoint, seen := "https://192.0.2.1:6443", time.Now()
	clusters := &oneCluster{cluster: store.Cluster{ID: uuid.New(), Name: "prod"}}
	if _, err := pki.Ensure(t.Context(), clusters, clusters.cluster.ID); err != nil {
		t.Fatal(err)
	}
	h := info(true, nil)
	h.Clusters = clusters
	asUser := map[string]Authenticator{"userToken": func(r *http.Request) (*http.Request, error) {
		return r.WithContext(WithUser(r.Context(), "admin@internal")), nil
	}}
	var logs strings.Builder
	handler := newTest(t, &logs, asUser, h)
	path := "/v1/clusters/" + clusters.cluster.ID.String() + "/kubeconfig"

	if answer := call(t, handler, http.MethodPost, path, "{}"); answer.Code != http.StatusConflict {
		t.Errorf("before the API is up: %d %s", answer.Code, answer.Body)
	}
	clusters.cluster.Endpoint, clusters.cluster.APISeenAt = &endpoint, &seen
	if answer := call(t, handler, http.MethodPost, strings.Replace(path, clusters.cluster.ID.String(), id, 1), "{}"); answer.Code != http.StatusNotFound {
		t.Errorf("no cluster: %d %s", answer.Code, answer.Body)
	}
	for body, hours := range map[string]time.Duration{"{}": 24, `{"ttl_hours": 2}`: 2} {
		clusters.events = nil
		answer := call(t, handler, http.MethodPost, path, body)
		var got openapi.Kubeconfig
		if err := json.Unmarshal(answer.Body.Bytes(), &got); err != nil || answer.Code != http.StatusCreated {
			t.Fatalf("%d %v", answer.Code, err)
		}
		if left := time.Until(got.ExpiresAt); left > hours*time.Hour || left < hours*time.Hour-time.Minute {
			t.Errorf("%s: valid for %s", body, left)
		}
		if !strings.Contains(got.Kubeconfig, "server: "+endpoint) {
			t.Error("the kubeconfig has another server")
		}
		if len(clusters.events) != 1 || clusters.events[0].Reason != "KubeconfigIssued" || *clusters.events[0].UserName != "admin@internal" {
			t.Errorf("events %+v", clusters.events)
		}
	}
	if answer := call(t, handler, http.MethodPost, path, `{"ttl_hours": 169}`); answer.Code != http.StatusUnprocessableEntity {
		t.Errorf("too long: %d", answer.Code)
	}
	if strings.Contains(logs.String(), "client-key-data") {
		t.Error("the kubeconfig is in the log")
	}

	// without a trace nobody gets one
	clusters.eventErr = errors.New("no database")
	if answer := call(t, handler, http.MethodPost, path, "{}"); answer.Code != http.StatusInternalServerError ||
		strings.Contains(answer.Body.String(), "kubeconfig") {
		t.Errorf("the event is not stored: %d", answer.Code)
	}
	clusters.eventErr = nil
	if answer := call(t, newTest(t, io.Discard, open(), h), http.MethodPost, path, "{}"); answer.Code != http.StatusInternalServerError {
		t.Errorf("no user: %d", answer.Code)
	}
}
