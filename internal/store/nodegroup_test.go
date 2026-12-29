package store

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

func (s *Store) touched(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	row, err := s.Cluster(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	s.set(t, &Cluster{ID: id}, "touched_at", nil)
	return row.TouchedAt != nil
}

// Who waits for the new nodes sees at once that there will be some, and a pass of the controller that
// began before does not take that back.
func TestNodeGroupIsUpdatingAtOnce(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	ctx, id := t.Context(), s.addCluster(t, "prod")
	g := &NodeGroup{ClusterID: id, Name: "g", MaxSize: 3, CPU: 1, MemoryGB: 1, DiskSizeGB: 1}
	if err := s.AddNodeGroup(ctx, g, "x"); err != nil {
		t.Fatal(err)
	}
	change := func(change func(*NodeGroup)) openapi.NodeGroupStatus {
		t.Helper()
		row, err := s.ChangeNodeGroup(ctx, g.ID, "x", func(g *NodeGroup) error { change(g); return nil })
		if err != nil {
			t.Fatal(err)
		}
		return row.Status
	}
	set := func(row *NodeGroup, status openapi.NodeGroupStatus) {
		t.Helper()
		if err := s.SetNodeGroupStatus(ctx, row, status, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	now := func() *NodeGroup {
		t.Helper()
		row, err := s.NodeGroup(ctx, g.ID)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	if got := change(func(g *NodeGroup) { g.CPU = 2 }); got != openapi.NodeGroupStatusCREATING {
		t.Errorf("it has no nodes to replace yet: %s", got)
	}
	set(now(), openapi.NodeGroupStatusACTIVE)
	if got := change(func(g *NodeGroup) { g.CPU, g.DesiredSize, g.Labels = 2, 1, map[string]string{"a": "b"} }); got != openapi.NodeGroupStatusACTIVE {
		t.Errorf("the nodes can stay: %s", got)
	}
	if got := change(func(g *NodeGroup) { g.MemoryGB = 2 }); got != openapi.NodeGroupStatusUPDATING || now().Status != got {
		t.Errorf("another size: %s", got)
	}
	late := now()
	change(func(g *NodeGroup) { g.CPU = 4 })
	set(late, openapi.NodeGroupStatusACTIVE)
	if got := now().Status; got != openapi.NodeGroupStatusUPDATING {
		t.Errorf("a pass that looked before the second change: %s", got)
	}
	set(now(), openapi.NodeGroupStatusACTIVE)
	if err := s.PutVersionImage(ctx, &KubernetesVersionImage{Version: "1.37", OS: "rocky-9", Patch: "1.37.6", TemplateID: uuid.New()}, "x"); err != nil {
		t.Fatal(err)
	}
	if row, err := s.UpgradeNodeGroup(ctx, g.ID, "x"); err != nil || row.Status != openapi.NodeGroupStatusUPDATING {
		t.Errorf("another image: %v %+v", err, row)
	}
}

func TestNodeGroups(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	ctx, id := t.Context(), s.addCluster(t, "prod")
	add := func(name string) (*NodeGroup, error) {
		row := &NodeGroup{ClusterID: id, Name: name, MaxSize: 2, DesiredSize: 1, CPU: 1, MemoryGB: 1, DiskSizeGB: 1}
		return row, s.AddNodeGroup(ctx, row, "admin@internal")
	}
	g, err := add("default")
	if err != nil || !s.touched(t, id) {
		t.Fatal(err)
	}
	if _, err := add("default"); !errors.Is(err, ErrExists) {
		t.Errorf("the name is taken: %v", err)
	}
	if err := s.AddNodeGroup(ctx, &NodeGroup{ClusterID: uuid.New(), Name: "x", MaxSize: 1}, "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("no cluster: %v", err)
	}
	if g.OS != "rocky-9" || g.KubernetesVersion != "1.37" || g.Patch != "1.37.5" || g.TemplateID != id {
		t.Errorf("not the image of the cluster: %+v", g)
	}
	if same, err := s.UpgradeNodeGroup(ctx, g.ID, "x"); err != nil || same.TemplateID != id {
		t.Errorf("there is no newer image: %v", err)
	}
	if got := s.reasons(t); slices.Contains(got, "NodeGroupUpgrade") {
		t.Errorf("events %v", got)
	}
	newer := &KubernetesVersionImage{Version: "1.37", OS: "rocky-9", Patch: "1.37.6", TemplateID: uuid.New()}
	if err := s.PutVersionImage(ctx, newer, "x"); err != nil {
		t.Fatal(err)
	}
	if kept, err := s.NodeGroup(ctx, g.ID); err != nil || kept.TemplateID != id {
		t.Errorf("it changes only when asked to: %v", err)
	}
	if up, err := s.UpgradeNodeGroup(ctx, g.ID, "x"); err != nil || up.Patch != "1.37.6" || up.TemplateID != newer.TemplateID {
		t.Errorf("%v %+v", err, up)
	}
	if stored, err := s.NodeGroup(ctx, g.ID); err != nil || stored.TemplateID != newer.TemplateID || !slices.Contains(s.reasons(t), "NodeGroupUpgrade") {
		t.Errorf("%v %+v", err, stored)
	}
	if err := s.AddNodeGroup(ctx, &NodeGroup{ClusterID: id, Name: "plan9", OS: "plan-9", MaxSize: 1}, "x"); !errors.Is(err, ErrNoImage) {
		t.Errorf("no image: %v", err)
	}
	if _, err := s.NodeGroup(ctx, uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}

	// what is taken away is remembered until it comes back
	change := func(labels map[string]string, taints ...openapi.Taint) *NodeGroup {
		t.Helper()
		if _, err := s.ChangeNodeGroup(ctx, g.ID, "admin@internal", func(g *NodeGroup) error { g.Labels, g.Taints = labels, taints; return nil }); err != nil {
			t.Fatal(err)
		}
		row, err := s.NodeGroup(ctx, g.ID)
		if err != nil || !s.touched(t, id) {
			t.Fatal(err)
		}
		return row
	}
	taint := func(key, value string) openapi.Taint {
		return openapi.Taint{Key: key, Value: value, Effect: "NoSchedule"}
	}
	change(map[string]string{"a": "1", "b": "1"}, taint("x", "1"), taint("y", "1"))
	if row := change(map[string]string{"a": "2"}, taint("x", "2")); !slices.Equal(row.RetiredLabels, []string{"b"}) ||
		!slices.Equal(row.RetiredTaints, []openapi.Taint{taint("y", "1")}) {
		t.Errorf("%+v", row)
	}
	if row := change(nil); !slices.Equal(row.RetiredLabels, []string{"a", "b"}) || len(row.RetiredTaints) != 2 || len(row.Labels) != 0 {
		t.Errorf("%+v", row)
	}
	if row := change(map[string]string{"b": "3"}, taint("y", "3")); !slices.Equal(row.RetiredLabels, []string{"a"}) || len(row.RetiredTaints) != 1 {
		t.Errorf("%+v", row)
	}
	refused := errors.New("refused")
	if _, err := s.ChangeNodeGroup(ctx, g.ID, "x", func(g *NodeGroup) error { g.CPU = 9; return refused }); !errors.Is(err, refused) {
		t.Error(err)
	}
	if row, err := s.NodeGroup(ctx, g.ID); err != nil || row.CPU != 1 {
		t.Errorf("%v %+v", err, row)
	}

	external := uuid.New()
	if _, err := s.AddResource(ctx, Resource{ClusterID: id, NodeGroupID: &g.ID, Kind: ResourceAutoscalingGroup, Name: "x", ExternalID: new(external.String()), Step: "x"}); err != nil {
		t.Fatal(err)
	}
	s.touched(t, id)
	if known, err := s.TouchGroup(ctx, external); err != nil || !known || !s.touched(t, id) {
		t.Errorf("%v %t", err, known)
	}
	if known, err := s.TouchGroup(ctx, uuid.New()); err != nil || known || s.touched(t, id) {
		t.Errorf("%v %t", err, known)
	}

	for _, now := range []bool{false, true, false} {
		row, err := s.DeleteNodeGroup(ctx, g.ID, "admin@internal", now)
		if err != nil || row.Status != openapi.NodeGroupStatusDELETING {
			t.Fatalf("%v %+v", err, row)
		}
	}
	if row, err := s.NodeGroup(ctx, g.ID); err != nil || !row.DeleteNow {
		t.Errorf("%v %+v", err, row)
	}
	if _, err := s.ChangeNodeGroup(ctx, g.ID, "x", func(*NodeGroup) error { return nil }); !errors.Is(err, ErrGroupClosed) {
		t.Error(err)
	}
	// a pass that began before the user has asked for the deletion
	if err := s.SetNodeGroupStatus(ctx, &NodeGroup{ID: g.ID, ClusterID: id, Status: "ACTIVE"}, "DEGRADED", new("late"), nil, &Event{Type: "Normal", Reason: "Late", Message: "x"}); err != nil {
		t.Fatal(err)
	}
	if row, err := s.NodeGroup(ctx, g.ID); err != nil || row.Status != openapi.NodeGroupStatusDELETING || slices.Contains(s.reasons(t), "Late") {
		t.Errorf("%v %+v", err, row)
	}
	if err := s.RemoveNodeGroup(ctx, g); err != nil {
		t.Fatal(err)
	}
	if left, err := s.Resources(ctx, id); err != nil || len(left) > 0 {
		t.Errorf("%v %+v", err, left)
	}

	// nothing was made for it: it goes at once, in a cluster that has failed too
	g, err = add("default")
	if err != nil {
		t.Fatal(err)
	}
	s.set(t, &Cluster{ID: id}, "status", openapi.ClusterStatusFAILED)
	if row, err := s.DeleteNodeGroup(ctx, g.ID, "x", false); err != nil || row.Status != openapi.NodeGroupStatusDELETING {
		t.Errorf("%v %+v", err, row)
	}
	if _, err := s.NodeGroup(ctx, g.ID); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	if _, err := add("late"); !errors.Is(err, ErrClusterClosed) {
		t.Error(err)
	}
}
