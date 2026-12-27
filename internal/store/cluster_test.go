package store

import (
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

func TestClusterAndEvents(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	id := s.addCluster(t, "prod")
	if cluster, err := s.Cluster(t.Context(), id); err != nil || cluster.Name != "prod" {
		t.Errorf("%+v, %v", cluster, err)
	}
	if _, err := s.Cluster(t.Context(), uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Errorf("no cluster: %v", err)
	}
	user := "admin@internal"
	if err := s.AddEvent(t.Context(), Event{
		ClusterID: id, Type: openapi.EventTypeNormal, Reason: "Test", Message: "a test", UserName: &user,
	}); err != nil {
		t.Fatal(err)
	}
	var events []Event
	if err := s.db.WithContext(t.Context()).Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Time.IsZero() || *events[0].UserName != user {
		t.Errorf("%+v", events)
	}
}

func TestAddClusterSecretKeepsTheFirst(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	id := s.addCluster(t, "prod")
	got := make([]string, 6)
	var wait sync.WaitGroup
	for i := range got {
		wait.Go(func() {
			value, err := s.AddClusterSecret(t.Context(), id, "pki", secret.New(uuid.NewString()))
			if err != nil {
				t.Error(err)
			}
			got[i] = value.Reveal()
		})
	}
	wait.Wait()
	for _, value := range got {
		if value == "" || value != got[0] {
			t.Errorf("two secrets: %q, %q", value, got[0])
		}
	}
}
