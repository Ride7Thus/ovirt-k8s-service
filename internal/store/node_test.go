package store

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

func claimOf(cluster uuid.UUID, group *uuid.UUID) NodeClaim {
	vm := uuid.New()
	return NodeClaim{
		VMID: vm, ClusterID: cluster, NodeGroupID: group, Name: "n-" + vm.String()[:8], LifecycleState: "Pending", KeyHash: vm[:],
	}
}

func (s *Store) claim(t *testing.T, claim NodeClaim) NodeTurn {
	t.Helper()
	turn, err := s.ClaimNode(t.Context(), claim)
	if err != nil {
		t.Fatal(err)
	}
	return turn
}

func (s *Store) node(t *testing.T, vm uuid.UUID) Node {
	t.Helper()
	var node Node
	if err := s.take(t.Context(), &node, "vm_id = ?", vm); err != nil {
		t.Fatal(err)
	}
	return node
}

func (s *Store) set(t *testing.T, row any, column string, value any) {
	t.Helper()
	if err := s.db.WithContext(t.Context()).Model(row).Update(column, value).Error; err != nil {
		t.Fatal(err)
	}
}

func (s *Store) reasons(t *testing.T) []string {
	t.Helper()
	var reasons []string
	if err := s.db.WithContext(t.Context()).Model(&Event{}).Order("id").Pluck("reason", &reasons).Error; err != nil {
		t.Fatal(err)
	}
	return reasons
}

// Two nodes with the init role would be two clusters.
func TestOneInit(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	id := s.addCluster(t, "prod")
	claims, turns := make([]NodeClaim, 8), make([]NodeTurn, 8)
	var wait sync.WaitGroup
	for i := range claims {
		claims[i] = claimOf(id, nil)
		wait.Go(func() {
			var err error
			if turns[i], err = s.ClaimNode(t.Context(), claims[i]); err != nil {
				t.Error(err)
			}
		})
	}
	wait.Wait()
	first := slices.IndexFunc(turns, func(turn NodeTurn) bool { return turn.Action == openapi.BootstrapActionInit })
	if first < 0 {
		t.Fatalf("nobody starts the cluster: %+v", turns)
	}
	for i, turn := range turns {
		if i != first && (turn.Action != "" || turn.InitVM == nil || *turn.InitVM != claims[first].VMID) {
			t.Errorf("%+v", turn)
		}
	}
	if turn := s.claim(t, claims[first]); turn.Action != openapi.BootstrapActionInit {
		t.Errorf("asked again: %+v", turn)
	}
	if node := s.node(t, claims[first].VMID); !node.IsInit || node.BootstrapState != openapi.NodeBootstrapStateIssued ||
		*node.LifecycleState != "Pending" {
		t.Errorf("%+v", node)
	}
}

func TestInitMoves(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	id := s.addCluster(t, "prod")
	first, second := claimOf(id, nil), claimOf(id, nil)
	s.claim(t, first)
	if err := s.ReleaseInit(t.Context(), id, second.VMID); err != nil { // it does not have the role
		t.Fatal(err)
	}
	if turn := s.claim(t, second); turn.InitVM == nil {
		t.Fatalf("%+v", turn)
	}
	if err := s.ReleaseInit(t.Context(), id, first.VMID); err != nil {
		t.Fatal(err)
	}
	if turn := s.claim(t, second); turn.Action != openapi.BootstrapActionInit {
		t.Errorf("%+v", turn)
	}

	// the API has answered: never again
	s.set(t, &Cluster{ID: id}, "api_seen_at", time.Now())
	if err := s.ReleaseInit(t.Context(), id, second.VMID); err != nil {
		t.Fatal(err)
	}
	if !s.node(t, second.VMID).IsInit {
		t.Error("the init role was taken after the API had answered")
	}
	if got := s.reasons(t); !slices.Equal(got, []string{"InitNodeLost"}) {
		t.Errorf("events %v", got)
	}
}

// The first of several control plane nodes goes as the others do, and nobody starts the cluster again. The
// only one stays until another one has its data, and the first one while the cluster is not there yet.
func TestRemoveTheFirstNode(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	for _, c := range []struct {
		name     string
		replicas int
		seen     bool
		left     int
	}{{"one", 1, true, 1}, {"early", 3, false, 1}, {"three", 3, true, 0}} {
		id := s.addCluster(t, c.name)
		s.set(t, &Cluster{ID: id}, "control_plane_replicas", c.replicas)
		if c.seen {
			s.set(t, &Cluster{ID: id}, "api_seen_at", time.Now())
		}
		// the role is given only before the API answers
		first := claimOf(id, nil)
		s.insert(t, &Node{VMID: first.VMID, ClusterID: id, Name: c.name + "-cp-1", Role: openapi.NodeRoleControlPlane, IsInit: true,
			BootstrapState: openapi.NodeBootstrapStateReady})
		if err := s.RemoveNode(t.Context(), first.VMID); err != nil {
			t.Fatal(err)
		}
		if nodes, err := s.Nodes(t.Context(), id); err != nil || len(nodes) != c.left {
			t.Errorf("%s: %+v %v", c.name, nodes, err)
		}
		if c.left == 0 {
			if turn := s.claim(t, claimOf(id, nil)); turn.Action != openapi.BootstrapActionJoinControlPlane {
				t.Errorf("%+v", turn)
			}
		}
	}
}

// With its data on a disk of its own the only control plane node may be another VM.
func TestInitMovesWithTheData(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	id := s.addCluster(t, "prod")
	first, second, third := claimOf(id, nil), claimOf(id, nil), claimOf(id, nil)
	s.claim(t, first)
	s.set(t, &Cluster{ID: id}, "api_seen_at", time.Now())
	if turn := s.claim(t, second); turn != (NodeTurn{}) {
		t.Errorf("there is no data disk: %+v", turn)
	}
	s.insert(t, &Resource{ClusterID: id, Kind: ResourceDataDisk, Name: "data", Step: "x"})
	if err := s.ReleaseInit(t.Context(), id, first.VMID); err != nil || !s.node(t, first.VMID).IsInit {
		t.Errorf("the data disk is not made yet: %v", err)
	}
	if err := s.db.WithContext(t.Context()).Model(&Resource{}).Where("kind = ?", ResourceDataDisk).Update("external_id", "x").Error; err != nil {
		t.Fatal(err)
	}
	if turn := s.claim(t, second); turn.Action != "" || turn.InitVM == nil || *turn.InitVM != first.VMID {
		t.Errorf("%+v", turn)
	}
	for _, move := range []struct {
		status   openapi.ClusterStatus
		from, to NodeClaim
		kind     openapi.EventType
	}{
		{openapi.ClusterStatusACTIVE, first, second, openapi.EventTypeWarning},
		{openapi.ClusterStatusUPDATING, second, third, openapi.EventTypeNormal},
	} {
		s.set(t, &Cluster{ID: id}, "status", move.status)
		if err := s.ReleaseInit(t.Context(), id, move.from.VMID); err != nil {
			t.Fatal(err)
		}
		if turn := s.claim(t, move.to); turn.Action != openapi.BootstrapActionInit {
			t.Errorf("%+v", turn)
		}
		events, err := s.Events(t.Context(), id, 1)
		if err != nil || events[0].Reason != "ControlPlaneReplaced" || events[0].Type != move.kind {
			t.Errorf("%v %+v", err, events)
		}
	}

	// three have the data of each other
	s.set(t, &Cluster{ID: id}, "control_plane_replicas", 3)
	if err := s.ReleaseInit(t.Context(), id, third.VMID); err != nil || !s.node(t, third.VMID).IsInit {
		t.Error("the init role was taken from one of three")
	}
}

func TestJoining(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	id := s.addCluster(t, "prod")
	group := NodeGroup{ID: uuid.New(), ClusterID: id, KubernetesVersion: "1.37", OS: "rocky-9", Name: "g", MaxSize: 1, Status: openapi.NodeGroupStatusACTIVE}
	s.insert(t, &group)
	first, second, third, worker := claimOf(id, nil), claimOf(id, nil), claimOf(id, nil), claimOf(id, &group.ID)
	s.claim(t, first)
	if turn := s.claim(t, worker); turn != (NodeTurn{}) {
		t.Errorf("a worker before the API: %+v", turn)
	}
	s.set(t, &Cluster{ID: id}, "api_seen_at", time.Now())
	s.set(t, &Cluster{ID: id}, "status", openapi.ClusterStatusUPDATING)
	if turn := s.claim(t, worker); turn != (NodeTurn{}) {
		t.Errorf("a worker while the control plane is replaced: %+v", turn)
	}
	s.set(t, &Cluster{ID: id}, "status", openapi.ClusterStatusACTIVE)
	if turn := s.claim(t, worker); turn.Action != openapi.BootstrapActionJoin {
		t.Errorf("a worker: %+v", turn)
	}
	if turn := s.claim(t, second); turn != (NodeTurn{}) {
		t.Errorf("before the first one is ready: %+v", turn)
	}
	s.set(t, &Node{VMID: first.VMID}, "bootstrap_state", openapi.NodeBootstrapStateReady)
	if turn := s.claim(t, second); turn != (NodeTurn{}) {
		t.Errorf("beside the only one: %+v", turn)
	}
	s.set(t, &Cluster{ID: id}, "control_plane_replicas", 3)
	if turn := s.claim(t, second); turn.Action != openapi.BootstrapActionJoinControlPlane {
		t.Errorf("the second one: %+v", turn)
	}
	for _, state := range []openapi.NodeBootstrapState{openapi.NodeBootstrapStateIssued, openapi.NodeBootstrapStateRunning, openapi.NodeBootstrapStateFailed} {
		s.set(t, &Node{VMID: second.VMID}, "bootstrap_state", state)
		if turn := s.claim(t, third); turn != (NodeTurn{}) {
			t.Errorf("while the other one is %s: %+v", state, turn)
		}
	}
	if _, err := s.ClaimNode(t.Context(), first); !errors.Is(err, ErrNodeReady) {
		t.Errorf("a node that is ready: %v", err)
	}
	for _, status := range []openapi.ClusterStatus{openapi.ClusterStatusDELETING, openapi.ClusterStatusFAILED} {
		s.set(t, &Cluster{ID: id}, "status", status)
		if _, err := s.ClaimNode(t.Context(), claimOf(id, nil)); !errors.Is(err, ErrClusterClosed) {
			t.Errorf("%s: %v", status, err)
		}
	}
	if _, err := s.ClaimNode(t.Context(), claimOf(uuid.New(), nil)); !errors.Is(err, ErrNotFound) {
		t.Errorf("no cluster: %v", err)
	}
}

func TestSecondKey(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	claim := claimOf(s.addCluster(t, "prod"), nil)
	s.claim(t, claim)
	other := claim
	other.KeyHash = []byte("another")
	for range 2 {
		if _, err := s.ClaimNode(t.Context(), other); !errors.Is(err, ErrNodeRejected) {
			t.Errorf("another key: %v", err)
		}
	}
	// nobody knows which of the two is the VM
	if _, err := s.ClaimNode(t.Context(), claim); !errors.Is(err, ErrNodeRejected) {
		t.Errorf("the first key: %v", err)
	}
	if err := s.ReportNode(t.Context(), NodeReport{VMID: claim.VMID, KeyHash: claim.KeyHash, State: openapi.NodeReportStateRunning}); !errors.Is(err, ErrNodeRejected) {
		t.Errorf("a report: %v", err)
	}
	if got := s.reasons(t); !slices.Equal(got, []string{"NodeIdentityRejected"}) {
		t.Errorf("events %v", got)
	}
}

func TestReports(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	claim := claimOf(s.addCluster(t, "prod"), nil)
	report := func(state openapi.NodeReportState, message string) error {
		return s.ReportNode(t.Context(), NodeReport{VMID: claim.VMID, KeyHash: claim.KeyHash, State: state, Message: message})
	}
	if err := report(openapi.NodeReportStateRunning, "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("before the claim: %v", err)
	}
	s.claim(t, claim)
	for _, step := range []struct {
		report openapi.NodeReportState
		state  openapi.NodeBootstrapState
		done   bool
	}{
		{openapi.NodeReportStateRunning, openapi.NodeBootstrapStateRunning, false},
		{openapi.NodeReportStateFailed, openapi.NodeBootstrapStateFailed, false},
		{openapi.NodeReportStateFailed, openapi.NodeBootstrapStateFailed, false},
		{openapi.NodeReportStateSucceeded, openapi.NodeBootstrapStateRunning, true},
		{openapi.NodeReportStateRunning, openapi.NodeBootstrapStateRunning, true},
	} {
		if err := report(step.report, "kubeadm"); err != nil {
			t.Fatal(err)
		}
		if node := s.node(t, claim.VMID); node.BootstrapState != step.state || (node.BootstrappedAt != nil) != step.done ||
			*node.BootstrapMessage != "kubeadm" {
			t.Errorf("after %s: %+v", step.report, node)
		}
	}
	s.set(t, &Node{VMID: claim.VMID}, "bootstrap_state", openapi.NodeBootstrapStateReady)
	if err := report(openapi.NodeReportStateFailed, "late"); err != nil || s.node(t, claim.VMID).BootstrapState != openapi.NodeBootstrapStateReady {
		t.Errorf("a late report: %v", err)
	}
	if got := s.reasons(t); !slices.Equal(got, []string{"NodeBootstrapFailed"}) {
		t.Errorf("events %v", got)
	}
}

func TestGroupOwner(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	id := s.addCluster(t, "prod")
	group := NodeGroup{ID: uuid.New(), ClusterID: id, KubernetesVersion: "1.37", OS: "rocky-9", Name: "g", MaxSize: 1, Labels: map[string]string{"a": "b"}, Status: openapi.NodeGroupStatusACTIVE}
	s.insert(t, &group)
	masters, workers := uuid.NewString(), uuid.NewString()
	s.insert(t, &Resource{ClusterID: id, Kind: ResourceAutoscalingGroup, Name: "m", ExternalID: &masters, Step: "s"})
	s.insert(t, &Resource{ClusterID: id, NodeGroupID: &group.ID, Kind: ResourceAutoscalingGroup, Name: "w", ExternalID: &workers, Step: "s"})
	if cluster, nodes, err := s.GroupOwner(t.Context(), uuid.MustParse(masters)); err != nil || cluster.ID != id || nodes != nil {
		t.Errorf("the control plane: %v, %v", nodes, err)
	}
	if cluster, nodes, err := s.GroupOwner(t.Context(), uuid.MustParse(workers)); err != nil || cluster.ID != id || nodes.Labels["a"] != "b" {
		t.Errorf("the workers: %v, %v", nodes, err)
	}
	if _, _, err := s.GroupOwner(t.Context(), uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Errorf("a foreign group: %v", err)
	}
}
