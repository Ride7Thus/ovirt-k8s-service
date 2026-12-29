package store

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// told returns what waits for the engine, "<severity> <message>", and forgets it.
func (s *Store) told(t *testing.T) []string {
	t.Helper()
	rows, err := s.EngineEvents(t.Context(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for _, row := range rows {
		if row.Time.IsZero() || row.CustomID < 0 {
			t.Errorf("%+v", row)
		}
		list = append(list, row.Severity+" "+row.Message)
		if err := s.RemoveEngineEvent(t.Context(), row.ID); err != nil {
			t.Fatal(err)
		}
	}
	return list
}

func (s *Store) tells(t *testing.T, want ...string) {
	t.Helper()
	if got := s.told(t); !slices.Equal(got, want) {
		t.Errorf("the engine is told\n %q, want\n %q", got, want)
	}
}

func TestClusterForTheEngine(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	const user = "admin@internal"
	id := s.addCluster(t, "prod")
	s.told(t)

	change := func(change func(*Cluster)) {
		t.Helper()
		if _, err := s.ChangeCluster(t.Context(), id, user, change); err != nil {
			t.Fatal(err)
		}
	}
	change(func(c *Cluster) { c.DeletionProtection = true })
	change(func(c *Cluster) {
		c.DeletionProtection, c.Tags, c.SSHAuthorizedKeys = false, map[string]string{"a": "b"}, []string{"ssh-ed25519 AAAA"}
	})
	change(func(*Cluster) {})
	s.tells(t, "normal Kubernetes cluster prod: Settings were changed: the deletion protection is on (admin@internal)",
		"normal Kubernetes cluster prod: Settings were changed: the deletion protection is off, the SSH keys of new nodes, the tags (admin@internal)")

	cluster, err := s.Cluster(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	down := openapi.HealthIssue{Code: openapi.HealthIssueCodeAPIUnreachable, Message: "no answer", ResourceIds: []string{}}
	leaves := openapi.HealthIssue{Code: openapi.HealthIssueCodeControlPlaneUnhealthy, Message: "save the data", ResourceIds: []string{}}
	for _, issues := range [][]openapi.HealthIssue{{down}, {down, leaves}, {leaves}, nil} {
		if err := s.SetClusterIssues(t.Context(), cluster, issues); err != nil {
			t.Fatal(err)
		}
	}
	s.tells(t, "warning Kubernetes cluster prod: no answer", "error Kubernetes cluster prod: save the data",
		"normal Kubernetes cluster prod: The cluster is healthy again")

	// not one that is not being deleted
	if err := s.RemoveCluster(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	s.tells(t)
	if _, err := s.DeleteCluster(t.Context(), id, user, false); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveCluster(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Cluster(t.Context(), id); !errors.Is(err, ErrNotFound) {
		t.Errorf("the cluster is still there: %v", err)
	}
	s.tells(t, "normal Kubernetes cluster prod: The deletion of the cluster was asked for (admin@internal)",
		"normal Kubernetes cluster prod: The cluster is deleted")
}

func TestNodeForTheEngine(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	id := s.addCluster(t, "prod")
	group := NodeGroup{ID: uuid.New(), ClusterID: id, KubernetesVersion: "1.37", OS: "rocky-9", Name: "a", Status: openapi.NodeGroupStatusACTIVE}
	s.insert(t, &group)
	node := Node{
		VMID: uuid.New(), ClusterID: id, NodeGroupID: &group.ID, Name: "prod-a-1", Role: openapi.NodeRoleWorker,
		BootstrapState: openapi.NodeBootstrapStateWaiting, BootstrapKeyHash: []byte{1},
	}
	s.insert(t, &node)
	s.told(t)
	set := func(ready bool, state string) {
		t.Helper()
		if err := s.SetNodeFacts(t.Context(), &node, NodeFacts{Ready: &ready, LifecycleState: &state}); err != nil {
			t.Fatal(err)
		}
	}
	set(false, "Pending:Wait")
	set(true, "InService")
	set(true, "InService")
	set(false, "InService")
	set(true, "InService")
	set(false, "Terminating:Wait")
	for range 2 {
		if err := s.RemoveNode(t.Context(), node.VMID); err != nil {
			t.Fatal(err)
		}
	}
	const ready, prefix = "normal Kubernetes cluster prod: The node prod-a-1 is ready", " Kubernetes cluster prod: The node prod-a-1 "
	s.tells(t, ready, "warning"+prefix+"is not ready any more", ready, "normal"+prefix+"is deleted")
}

func TestCatalogForTheEngine(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	const user = "admin@internal"
	template := uuid.New()
	row := &KubernetesVersion{
		Version: "1.37", Status: openapi.KubernetesVersionStatusAvailable, DefaultOS: "rocky-9",
		Images: []KubernetesVersionImage{{OS: "rocky-9", Patch: "1.37.4", TemplateID: template}},
	}
	if err := s.AddVersion(t.Context(), row, user); err != nil {
		t.Fatal(err)
	}
	if err := s.PutVersionImage(t.Context(), &KubernetesVersionImage{Version: "1.37", OS: "debian-13", Patch: "1.37.4", TemplateID: template}, user); err != nil {
		t.Fatal(err)
	}
	row.DefaultOS = "debian-13"
	if err := s.UpdateVersion(t.Context(), row, user); err != nil {
		t.Fatal(err)
	}
	const about = "normal Kubernetes version 1.37: "
	s.tells(t, about+"Added to the catalog: 1.37.4 with rocky-9 (admin@internal)",
		about+"New clusters and node groups with debian-13 get the image of 1.37.4, the template "+template.String()+" (admin@internal)",
		about+"Changed in the catalog: "+string(row.Status)+", by default with debian-13 (admin@internal)")

	// what is refused is not told
	row.DefaultOS = "none"
	for want, err := range map[error]error{
		ErrExists:   s.AddVersion(t.Context(), &KubernetesVersion{Version: "1.37", Status: row.Status, DefaultOS: "a", Images: []KubernetesVersionImage{{OS: "a"}}}, user),
		ErrNoImage:  s.UpdateVersion(t.Context(), row, user),
		ErrInUse:    s.DeleteVersionImage(t.Context(), "1.37", "debian-13", user),
		ErrNotFound: s.DeleteVersion(t.Context(), "1.36", user),
	} {
		if !errors.Is(err, want) {
			t.Errorf("%v, want %v", err, want)
		}
	}
	s.tells(t)

	if err := s.DeleteVersionImage(t.Context(), "1.37", "rocky-9", user); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteVersion(t.Context(), "1.37", user); err != nil {
		t.Fatal(err)
	}
	s.tells(t, about+"The image with rocky-9 was removed from the catalog (admin@internal)", about+"Removed from the catalog (admin@internal)")
}
