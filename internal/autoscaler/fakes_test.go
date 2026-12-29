package autoscaler

import (
	"context"
	"slices"
	"sync"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// memory is the database and ovirt-autoscaling, as far as this package asks them.
type memory struct {
	mu       sync.Mutex
	clusters []store.Cluster
	groups   []store.NodeGroup
	vms      map[uuid.UUID][]autoscaling.Instance
	secrets  map[string]secret.Text
	events   []store.Event
	broken   error
}

// addCluster adds a cluster that works.
func (m *memory) addCluster(endpoint string) uuid.UUID {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := uuid.New()
	m.clusters = append(m.clusters, store.Cluster{ID: id, Name: "c" + id.String()[:4], Status: openapi.ClusterStatusACTIVE, Endpoint: &endpoint})
	return id
}

// addGroup adds a node group with VMs in service.
func (m *memory) addGroup(cluster uuid.UUID, g store.NodeGroup, vms ...uuid.UUID) uuid.UUID {
	m.mu.Lock()
	defer m.mu.Unlock()
	g.ID, g.ClusterID, g.Autoscaling = uuid.New(), cluster, true
	if g.Status == "" {
		g.Status = openapi.NodeGroupStatusACTIVE
	}
	m.groups = append(m.groups, g)
	if m.vms == nil {
		m.vms = map[uuid.UUID][]autoscaling.Instance{}
	}
	m.vms[g.ID] = nil
	for _, vm := range vms {
		m.vms[g.ID] = append(m.vms[g.ID], instance(vm, "InService"))
	}
	return g.ID
}

func instance(vm uuid.UUID, state autoscaling.InstanceLifecycleState) autoscaling.Instance {
	return autoscaling.Instance{InstanceID: vm, LifecycleState: &state}
}

func (m *memory) change(id uuid.UUID, change func(g *store.NodeGroup)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.groups {
		if m.groups[i].ID == id {
			g := m.groups[i]
			change(&g)
			if g.DesiredSize < g.MinSize || g.DesiredSize > g.MaxSize {
				return store.ErrSize
			}
			m.groups[i] = g
			return nil
		}
	}
	return store.ErrNotFound
}

func (m *memory) Clusters(context.Context) ([]store.Cluster, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.clusters), m.broken
}

func (m *memory) NodeGroups(_ context.Context, clusters ...uuid.UUID) ([]store.NodeGroup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(m.groups), func(g store.NodeGroup) bool { return !slices.Contains(clusters, g.ClusterID) }), m.broken
}

func (m *memory) NodeGroup(_ context.Context, id uuid.UUID) (*store.NodeGroup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, g := range m.groups {
		if g.ID == id {
			return &g, m.broken
		}
	}
	return nil, store.ErrNotFound
}

// Resources: the group of ovirt-autoscaling has the id of the node group here.
func (m *memory) Resources(_ context.Context, clusters ...uuid.UUID) ([]store.Resource, error) {
	groups, err := m.NodeGroups(context.Background(), clusters...)
	rows := []store.Resource{{Kind: store.ResourceAutoscalingGroup}}
	for _, g := range groups {
		id := g.ID.String()
		rows = append(rows, store.Resource{Kind: store.ResourceAutoscalingGroup, NodeGroupID: &g.ID, ExternalID: &id})
	}
	return rows, err
}

func (m *memory) GroupInstances(_ context.Context, group uuid.UUID) ([]autoscaling.Instance, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.vms[group]), m.broken
}

func (m *memory) ScaleNodeGroup(_ context.Context, id uuid.UUID, by int32) error {
	return m.change(id, func(g *store.NodeGroup) { g.DesiredSize += by })
}

func (m *memory) RemoveNodes(_ context.Context, id uuid.UUID, vms []uuid.UUID) error {
	return m.change(id, func(g *store.NodeGroup) {
		g.Leaving = append(slices.Clone(g.Leaving), vms...)
		g.DesiredSize -= int32(len(vms)) // #nosec G115 -- a few
	})
}

func (m *memory) AddEvent(_ context.Context, event store.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, event)
	return nil
}

func (m *memory) ClusterSecret(_ context.Context, cluster uuid.UUID, name string) (secret.Text, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if value, ok := m.secrets[cluster.String()+name]; ok {
		return value, nil
	}
	return secret.Text{}, store.ErrNotFound
}

func (m *memory) AddClusterSecret(_ context.Context, cluster uuid.UUID, name string, value secret.Text) (secret.Text, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.secrets == nil {
		m.secrets = map[string]secret.Text{}
	}
	m.secrets[cluster.String()+name] = value
	return value, nil
}
