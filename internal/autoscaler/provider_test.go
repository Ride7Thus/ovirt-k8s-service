package autoscaler

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	corev1 "k8s.io/api/core/v1"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/autoscaler/protos"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

func providerOf(m *memory, cluster *uuid.UUID) *provider {
	return &provider{
		store: m, machines: m, members: map[uuid.UUID]map[uuid.UUID]*protos.NodeGroup{},
		caller: func(context.Context) (uuid.UUID, error) { return *cluster, nil },
	}
}

func expect(t *testing.T, what string, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Errorf("%s: %v, want %s", what, err, want)
	}
}

func node(vm uuid.UUID) *protos.ExternalGrpcNode {
	return &protos.ExternalGrpcNode{ProviderID: kube.ProviderID(vm), Name: "n"}
}

func TestSizes(t *testing.T) {
	t.Parallel()
	m, ctx := &memory{}, t.Context()
	cluster := m.addCluster("")
	a, b, late := uuid.New(), uuid.New(), uuid.New()
	id := m.addGroup(cluster, store.NodeGroup{Name: "g", MinSize: 1, DesiredSize: 3, MaxSize: 4}, a, b)
	m.vms[id] = append(m.vms[id], instance(late, "Pending"))
	p := providerOf(m, &cluster)
	g := id.String()
	size := func(want int32) {
		t.Helper()
		answer, err := p.NodeGroupTargetSize(ctx, &protos.NodeGroupTargetSizeRequest{Id: g})
		if err != nil || answer.GetTargetSize() != want {
			t.Errorf("%v %d, want %d", err, answer.GetTargetSize(), want)
		}
	}
	grow := func(by int32) error {
		_, err := p.NodeGroupIncreaseSize(ctx, &protos.NodeGroupIncreaseSizeRequest{Id: g, Delta: by})
		return err
	}
	shrink := func(by int32) error {
		_, err := p.NodeGroupDecreaseTargetSize(ctx, &protos.NodeGroupDecreaseTargetSizeRequest{Id: g, Delta: by})
		return err
	}
	remove := func(vms ...uuid.UUID) error {
		request := &protos.NodeGroupDeleteNodesRequest{Id: g}
		for _, vm := range vms {
			request.Nodes = append(request.Nodes, node(vm))
		}
		_, err := p.NodeGroupDeleteNodes(ctx, request)
		return err
	}
	size(3)
	expect(t, "0 more", grow(0), codes.InvalidArgument)
	expect(t, "more than the largest size", grow(2), codes.OutOfRange)
	expect(t, "one more", grow(1), codes.OK)
	size(4)
	expect(t, "a positive decrease", shrink(1), codes.InvalidArgument)
	expect(t, "the one that did not come", shrink(-1), codes.OK)
	expect(t, "one that is there", shrink(-1), codes.FailedPrecondition)
	size(3)

	expect(t, "a stranger", remove(a, uuid.New()), codes.NotFound)
	size(3)
	expect(t, "a node", remove(a), codes.OK)
	size(2)
	expect(t, "the same again", remove(a), codes.OK)
	size(2)
	expect(t, "below the smallest size", remove(b, late), codes.OutOfRange)
	answer, err := p.NodeGroupNodes(ctx, &protos.NodeGroupNodesRequest{Id: g})
	if err != nil {
		t.Fatal(err)
	}
	var states []protos.InstanceStatus_InstanceState
	for _, i := range answer.GetInstances() {
		states = append(states, i.GetStatus().GetInstanceState())
	}
	if want := []protos.InstanceStatus_InstanceState{
		protos.InstanceStatus_instanceDeleting, protos.InstanceStatus_instanceRunning, protos.InstanceStatus_instanceCreating,
	}; !slices.Equal(states, want) || answer.GetInstances()[0].GetId() != "ovirt://"+a.String() {
		t.Errorf("%v", answer)
	}

	m.broken = errors.New("password=hunter2")
	expect(t, "no database", grow(1), codes.Unavailable)
	if err := grow(1); status.Convert(err).Message() != "the service has failed" {
		t.Error(err)
	}
}

// An autoscaler sees the node groups of its cluster only, and of these the ones it may change.
func TestWhatItSees(t *testing.T) {
	t.Parallel()
	m, ctx := &memory{}, t.Context()
	mine, other := m.addCluster(""), m.addCluster("")
	vm, manual, foreign, master := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	g := m.addGroup(mine, store.NodeGroup{Name: "g", MinSize: 1, DesiredSize: 1, MaxSize: 7}, vm)
	fixed := m.addGroup(mine, store.NodeGroup{Name: "fixed", MaxSize: 2, DesiredSize: 1}, manual)
	if err := m.change(fixed, func(g *store.NodeGroup) { g.Autoscaling = false }); err != nil {
		t.Fatal(err)
	}
	m.addGroup(mine, store.NodeGroup{Name: "goes", Status: openapi.NodeGroupStatusDELETING})
	m.addGroup(mine, store.NodeGroup{Name: "comes", Status: openapi.NodeGroupStatusCREATING})
	theirs := m.addGroup(other, store.NodeGroup{Name: "g", MaxSize: 3}, foreign)

	asks := mine
	p := providerOf(m, &asks)
	for _, cluster := range []uuid.UUID{other, mine} {
		asks = cluster
		if _, err := p.Refresh(ctx, &protos.RefreshRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	groups, err := p.NodeGroups(ctx, &protos.NodeGroupsRequest{})
	if err != nil || len(groups.GetNodeGroups()) != 1 || groups.GetNodeGroups()[0].GetId() != g.String() || groups.GetNodeGroups()[0].GetMaxSize() != 7 {
		t.Errorf("%v %v", err, groups)
	}
	for of, want := range map[uuid.UUID]string{vm: g.String(), manual: "", foreign: "", master: ""} {
		answer, err := p.NodeGroupForNode(ctx, &protos.NodeGroupForNodeRequest{Node: node(of)})
		if err != nil || answer.GetNodeGroup().GetId() != want {
			t.Errorf("%v %v, want %q", err, answer, want)
		}
	}
	if answer, err := p.NodeGroupForNode(ctx, &protos.NodeGroupForNodeRequest{Node: &protos.ExternalGrpcNode{ProviderID: "aws:///x"}}); err != nil ||
		answer.GetNodeGroup().GetId() != "" {
		t.Errorf("%v %v", err, answer)
	}
	for _, id := range []string{theirs.String(), uuid.NewString(), "x"} {
		_, err := p.NodeGroupIncreaseSize(ctx, &protos.NodeGroupIncreaseSizeRequest{Id: id, Delta: 1})
		expect(t, id, err, codes.NotFound)
		_, err = p.NodeGroupDeleteNodes(ctx, &protos.NodeGroupDeleteNodesRequest{Id: id, Nodes: []*protos.ExternalGrpcNode{node(foreign)}})
		expect(t, id, err, codes.NotFound)
	}
}

func TestNewNode(t *testing.T) {
	t.Parallel()
	m, ctx := &memory{}, t.Context()
	cluster := m.addCluster("")
	g := store.NodeGroup{
		Name: "g", MaxSize: 2, CPU: 4, MemoryGB: 8, DiskSizeGB: 60, Labels: map[string]string{"pool": "db"},
		Taints: []openapi.Taint{{Key: "dedicated", Value: "db", Effect: "NoSchedule"}},
	}
	id := m.addGroup(cluster, g)
	p := providerOf(m, &cluster)
	answer, err := p.NodeGroupTemplateNodeInfo(ctx, &protos.NodeGroupTemplateNodeInfoRequest{Id: id.String()})
	if err != nil {
		t.Fatal(err)
	}
	var n corev1.Node
	if err := n.Unmarshal(answer.GetNodeBytes()); err != nil {
		t.Fatal(err)
	}
	memory := n.Status.Allocatable.Memory().Value()
	if n.Status.Allocatable.Cpu().Value() != 4 || memory >= 8<<30 || memory < 7<<30 || n.Status.Allocatable.Pods().Value() != 110 ||
		n.Labels["pool"] != "db" || n.Labels["kubernetes.io/arch"] != "amd64" || len(n.Spec.Taints) != 1 || n.Spec.Taints[0].Effect != corev1.TaintEffectNoSchedule {
		t.Errorf("%+v", n)
	}

	options := func() time.Duration {
		t.Helper()
		answer, err := p.NodeGroupGetOptions(ctx, &protos.NodeGroupAutoscalingOptionsRequest{Id: id.String(), Defaults: &protos.NodeGroupAutoscalingOptions{
			ScaleDownUnneededDuration: durationpb.New(time.Minute),
		}})
		if err != nil {
			t.Fatal(err)
		}
		return answer.GetNodeGroupAutoscalingOptions().GetScaleDownUnneededDuration().AsDuration()
	}
	if got := options(); got != time.Minute {
		t.Error(got)
	}
	if err := m.change(id, func(g *store.NodeGroup) { g.Status = openapi.NodeGroupStatusUPDATING }); err != nil {
		t.Fatal(err)
	}
	if got := options(); got < 24*time.Hour {
		t.Errorf("a node goes while others are replaced: %s", got)
	}
}
