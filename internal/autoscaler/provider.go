// Package autoscaler runs a cluster-autoscaler for every cluster with node groups whose size follows
// the pods. The cluster-autoscaler decides; this package is its cloud provider: it tells the node
// groups and their VMs, and stores the sizes. The controller carries them out, as the sizes a user
// has set.
package autoscaler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/autoscaler/protos"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// Store is what this package needs of the database; *store.Store is it.
type Store interface {
	Clusters(ctx context.Context) ([]store.Cluster, error)
	NodeGroups(ctx context.Context, clusters ...uuid.UUID) ([]store.NodeGroup, error)
	NodeGroup(ctx context.Context, id uuid.UUID) (*store.NodeGroup, error)
	Resources(ctx context.Context, clusters ...uuid.UUID) ([]store.Resource, error)
	ScaleNodeGroup(ctx context.Context, id uuid.UUID, by int32) error
	RemoveNodes(ctx context.Context, id uuid.UUID, vms []uuid.UUID) error
	AddEvent(ctx context.Context, event store.Event) error
	ClusterSecrets
}

// Machines tells the VMs of a group of ovirt-autoscaling; *autoscaling.Client is it.
type Machines interface {
	GroupInstances(ctx context.Context, group uuid.UUID) ([]autoscaling.Instance, error)
}

// provider answers the cluster-autoscalers of all clusters. Which one asks is in its certificate.
type provider struct {
	protos.UnimplementedCloudProviderServer
	store    Store
	machines Machines
	// caller returns the cluster of a request
	caller func(ctx context.Context) (uuid.UUID, error)

	mu sync.Mutex
	// members are the node groups of the VMs, by cluster, as of the last Refresh
	members map[uuid.UUID]map[uuid.UUID]*protos.NodeGroup
}

// offered are the node groups of a cluster an autoscaler may change now.
func (p *provider) offered(ctx context.Context, cluster uuid.UUID) ([]store.NodeGroup, error) {
	rows, err := p.store.NodeGroups(ctx, cluster)
	return slices.DeleteFunc(rows, func(g store.NodeGroup) bool { return !scalable(&g) }), err
}

func scalable(g *store.NodeGroup) bool {
	switch g.Status {
	case openapi.NodeGroupStatusACTIVE, openapi.NodeGroupStatusUPDATING, openapi.NodeGroupStatusDEGRADED:
		return g.Autoscaling
	}
	return false
}

// failed is the answer to a request that could not be carried out.
func failed(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return status.Error(codes.NotFound, "there is no such node group")
	case errors.Is(err, store.ErrSize):
		return status.Error(codes.OutOfRange, err.Error())
	case errors.Is(err, store.ErrGroupClosed), errors.Is(err, store.ErrNotAutoscaled):
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return status.Error(codes.Unavailable, or(clients.Describe(err), "the service has failed"))
}

func or(value, otherwise string) string {
	if value == "" {
		return otherwise
	}
	return value
}

// group returns a node group of the cluster that asks.
func (p *provider) group(ctx context.Context, id string) (*store.NodeGroup, error) {
	cluster, err := p.caller(ctx)
	if err != nil {
		return nil, err
	}
	parsed, err := uuid.Parse(id)
	if err != nil {
		return nil, failed(store.ErrNotFound)
	}
	row, err := p.store.NodeGroup(ctx, parsed)
	if err == nil && row.ClusterID != cluster {
		err = store.ErrNotFound
	}
	if err != nil {
		return nil, failed(err)
	}
	return row, nil
}

// instances returns the VMs of a node group; none while it has no group in ovirt-autoscaling.
func (p *provider) instances(ctx context.Context, g *store.NodeGroup) ([]autoscaling.Instance, error) {
	resources, err := p.store.Resources(ctx, g.ClusterID)
	if err != nil {
		return nil, err
	}
	for _, r := range resources {
		if r.Kind != store.ResourceAutoscalingGroup || r.NodeGroupID == nil || *r.NodeGroupID != g.ID || r.ExternalID == nil {
			continue
		}
		id, err := uuid.Parse(*r.ExternalID)
		if err != nil {
			return nil, err
		}
		return p.machines.GroupInstances(ctx, id)
	}
	return nil, nil
}

func described(g *store.NodeGroup) *protos.NodeGroup {
	return &protos.NodeGroup{Id: g.ID.String(), MinSize: g.MinSize, MaxSize: g.MaxSize, Debug: g.Name}
}

// Refresh comes before every round of the autoscaler.
func (p *provider) Refresh(ctx context.Context, _ *protos.RefreshRequest) (*protos.RefreshResponse, error) {
	cluster, err := p.caller(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := p.offered(ctx, cluster)
	if err != nil {
		return nil, failed(err)
	}
	members := map[uuid.UUID]*protos.NodeGroup{}
	for i := range rows {
		vms, err := p.instances(ctx, &rows[i])
		if err != nil {
			return nil, failed(err)
		}
		for _, vm := range vms {
			members[vm.InstanceID] = described(&rows[i])
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.members[cluster] = members
	return &protos.RefreshResponse{}, nil
}

// NodeGroups returns the node groups whose size follows the pods.
func (p *provider) NodeGroups(ctx context.Context, _ *protos.NodeGroupsRequest) (*protos.NodeGroupsResponse, error) {
	cluster, err := p.caller(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := p.offered(ctx, cluster)
	if err != nil {
		return nil, failed(err)
	}
	answer := &protos.NodeGroupsResponse{}
	for i := range rows {
		answer.NodeGroups = append(answer.NodeGroups, described(&rows[i]))
	}
	return answer, nil
}

// vmOf returns the VM of a node, uuid.Nil for a node that is not of this service.
func vmOf(node *protos.ExternalGrpcNode) uuid.UUID {
	id, ours := strings.CutPrefix(node.GetProviderID(), kube.ProviderScheme)
	vm, err := uuid.Parse(id)
	if !ours || err != nil {
		return uuid.Nil
	}
	return vm
}

// NodeGroupForNode answers without a node group for the nodes an autoscaler must leave alone: the
// control plane, and the node groups with a size set by a user.
func (p *provider) NodeGroupForNode(ctx context.Context, request *protos.NodeGroupForNodeRequest) (*protos.NodeGroupForNodeResponse, error) {
	cluster, err := p.caller(ctx)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if g := p.members[cluster][vmOf(request.GetNode())]; g != nil {
		return &protos.NodeGroupForNodeResponse{NodeGroup: g}, nil
	}
	return &protos.NodeGroupForNodeResponse{NodeGroup: &protos.NodeGroup{}}, nil
}

// NodeGroupTargetSize returns the desired size.
func (p *provider) NodeGroupTargetSize(ctx context.Context, request *protos.NodeGroupTargetSizeRequest) (*protos.NodeGroupTargetSizeResponse, error) {
	g, err := p.group(ctx, request.GetId())
	if err != nil {
		return nil, err
	}
	return &protos.NodeGroupTargetSizeResponse{TargetSize: g.DesiredSize}, nil
}

// NodeGroupIncreaseSize adds nodes.
func (p *provider) NodeGroupIncreaseSize(ctx context.Context, request *protos.NodeGroupIncreaseSizeRequest) (*protos.NodeGroupIncreaseSizeResponse, error) {
	if request.GetDelta() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "delta must be more than 0")
	}
	g, err := p.group(ctx, request.GetId())
	if err != nil {
		return nil, err
	}
	if err := p.store.ScaleNodeGroup(ctx, g.ID, request.GetDelta()); err != nil {
		return nil, failed(err)
	}
	return &protos.NodeGroupIncreaseSizeResponse{}, nil
}

// NodeGroupDecreaseTargetSize gives up nodes that are not there yet.
func (p *provider) NodeGroupDecreaseTargetSize(ctx context.Context, request *protos.NodeGroupDecreaseTargetSizeRequest) (*protos.NodeGroupDecreaseTargetSizeResponse, error) {
	if request.GetDelta() >= 0 {
		return nil, status.Error(codes.InvalidArgument, "delta must be less than 0")
	}
	g, err := p.group(ctx, request.GetId())
	if err != nil {
		return nil, err
	}
	vms, err := p.instances(ctx, g)
	if err != nil {
		return nil, failed(err)
	}
	staying := 0
	for _, vm := range vms {
		if !going(g, vm) {
			staying++
		}
	}
	if int(g.DesiredSize+request.GetDelta()) < staying {
		return nil, status.Errorf(codes.FailedPrecondition, "the node group has %d nodes: name the ones to delete", staying)
	}
	if err := p.store.ScaleNodeGroup(ctx, g.ID, request.GetDelta()); err != nil {
		return nil, failed(err)
	}
	return &protos.NodeGroupDecreaseTargetSizeResponse{}, nil
}

// going tells whether a VM leaves its group, or is about to.
func going(g *store.NodeGroup, vm autoscaling.Instance) bool {
	return vm.TerminationRequested != nil || slices.Contains(g.Leaving, vm.InstanceID) ||
		vm.LifecycleState != nil && strings.HasPrefix(string(*vm.LifecycleState), "Terminating")
}

// NodeGroupDeleteNodes deletes the nodes the autoscaler has emptied.
func (p *provider) NodeGroupDeleteNodes(ctx context.Context, request *protos.NodeGroupDeleteNodesRequest) (*protos.NodeGroupDeleteNodesResponse, error) {
	g, err := p.group(ctx, request.GetId())
	if err != nil {
		return nil, err
	}
	members, err := p.instances(ctx, g)
	if err != nil {
		return nil, failed(err)
	}
	var vms []uuid.UUID
	for _, node := range request.GetNodes() {
		id := vmOf(node)
		i := slices.IndexFunc(members, func(vm autoscaling.Instance) bool { return vm.InstanceID == id })
		if i < 0 {
			return nil, status.Errorf(codes.NotFound, "%s is not in the node group", node.GetName())
		}
		if !going(g, members[i]) {
			vms = append(vms, id)
		}
	}
	if err := p.store.RemoveNodes(ctx, g.ID, vms); err != nil {
		return nil, failed(err)
	}
	return &protos.NodeGroupDeleteNodesResponse{}, nil
}

// NodeGroupNodes returns the VMs, also the ones that are no nodes yet.
func (p *provider) NodeGroupNodes(ctx context.Context, request *protos.NodeGroupNodesRequest) (*protos.NodeGroupNodesResponse, error) {
	g, err := p.group(ctx, request.GetId())
	if err != nil {
		return nil, err
	}
	vms, err := p.instances(ctx, g)
	if err != nil {
		return nil, failed(err)
	}
	answer := &protos.NodeGroupNodesResponse{}
	for _, vm := range vms {
		state := protos.InstanceStatus_instanceCreating
		switch {
		case going(g, vm):
			state = protos.InstanceStatus_instanceDeleting
		case vm.LifecycleState != nil && *vm.LifecycleState == autoscaling.InstanceLifecycleStateInService:
			state = protos.InstanceStatus_instanceRunning
		}
		answer.Instances = append(answer.Instances, &protos.Instance{
			Id: kube.ProviderID(vm.InstanceID), Status: &protos.InstanceStatus{InstanceState: state},
		})
	}
	return answer, nil
}

// replacing is how long a node must have been idle while the nodes of its group are replaced: longer
// than that takes. Two reasons to delete nodes at once would leave too few.
const replacing = 7 * 24 * time.Hour

// NodeGroupGetOptions returns the defaults, but for a node group whose nodes are being replaced.
func (p *provider) NodeGroupGetOptions(ctx context.Context, request *protos.NodeGroupAutoscalingOptionsRequest) (*protos.NodeGroupAutoscalingOptionsResponse, error) {
	g, err := p.group(ctx, request.GetId())
	if err != nil {
		return nil, err
	}
	options := request.GetDefaults()
	if options != nil && g.Status == openapi.NodeGroupStatusUPDATING {
		options.ScaleDownUnneededDuration = durationpb.New(replacing)
	}
	return &protos.NodeGroupAutoscalingOptionsResponse{NodeGroupAutoscalingOptions: options}, nil
}

// NodeGroupTemplateNodeInfo returns what a new node would look like: a node group may have none.
func (p *provider) NodeGroupTemplateNodeInfo(ctx context.Context, request *protos.NodeGroupTemplateNodeInfoRequest) (*protos.NodeGroupTemplateNodeInfoResponse, error) {
	g, err := p.group(ctx, request.GetId())
	if err != nil {
		return nil, err
	}
	data, err := newNode(g).Marshal()
	if err != nil {
		return nil, status.Error(codes.Internal, "the node cannot be written")
	}
	return &protos.NodeGroupTemplateNodeInfoResponse{NodeBytes: data}, nil
}

const (
	gibibyte = 1 << 30
	// maxPods and evictionMemory are the defaults of the kubelet
	maxPods        = 110
	evictionMemory = 100 << 20
)

// newNode is a node as it registers. It rather has too little: for a pod that does not fit after all
// the autoscaler would add one node after another.
func newNode(g *store.NodeGroup) *corev1.Node {
	name := "new-" + g.Name
	labels := map[string]string{
		corev1.LabelArchStable: "amd64", corev1.LabelOSStable: "linux", corev1.LabelHostname: name,
	}
	maps.Copy(labels, g.Labels)
	var taints []corev1.Taint
	for _, t := range g.Taints {
		taints = append(taints, corev1.Taint{Key: t.Key, Value: t.Value, Effect: corev1.TaintEffect(t.Effect)})
	}
	quantity := func(n int64) resource.Quantity { return *resource.NewQuantity(n, resource.BinarySI) }
	// the kernel and the firmware keep some of the memory, the file system and the image some of the disk
	memory, disk := int64(g.MemoryGB)*gibibyte*94/100, int64(g.DiskSizeGB)*gibibyte*85/100
	capacity := corev1.ResourceList{
		corev1.ResourceCPU: *resource.NewQuantity(int64(g.CPU), resource.DecimalSI), corev1.ResourcePods: quantity(maxPods),
		corev1.ResourceMemory: quantity(memory), corev1.ResourceEphemeralStorage: quantity(disk),
	}
	allocatable := maps.Clone(capacity)
	allocatable[corev1.ResourceMemory] = quantity(memory - evictionMemory)
	allocatable[corev1.ResourceEphemeralStorage] = quantity(disk * 9 / 10)
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{ProviderID: fmt.Sprintf("%snew/%s", kube.ProviderScheme, g.ID), Taints: taints},
		Status: corev1.NodeStatus{
			Capacity: capacity, Allocatable: allocatable,
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

// GPULabel is asked for by every autoscaler; there are no GPUs.
func (p *provider) GPULabel(context.Context, *protos.GPULabelRequest) (*protos.GPULabelResponse, error) {
	return &protos.GPULabelResponse{}, nil
}

// GetAvailableGPUTypes returns none.
func (p *provider) GetAvailableGPUTypes(context.Context, *protos.GetAvailableGPUTypesRequest) (*protos.GetAvailableGPUTypesResponse, error) {
	return &protos.GetAvailableGPUTypesResponse{}, nil
}

// Cleanup is the last request of an autoscaler.
func (p *provider) Cleanup(context.Context, *protos.CleanupRequest) (*protos.CleanupResponse, error) {
	return &protos.CleanupResponse{}, nil
}
