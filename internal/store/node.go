package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// The kinds of a Resource.
const (
	// ResourceAutoscalingGroup is a group of ovirt-autoscaling. The one of the cluster itself has
	// its control plane.
	ResourceAutoscalingGroup = "autoscaling-group"
	ResourceLaunchTemplate   = "launch-template"
	// ResourceLoadBalancer and ResourceFloatingIP lead to the API of the cluster
	ResourceLoadBalancer = "load-balancer"
	ResourceFloatingIP   = "floating-ip"
	// ResourceNodesSecurityGroup is for all nodes, the other one for the control plane
	ResourceNodesSecurityGroup        = "nodes-security-group"
	ResourceControlPlaneSecurityGroup = "control-plane-security-group"
	// ResourceDataDisk is the disk with the data of etcd. It goes from one control plane VM to the next
	// one; only a cluster with a single control plane node has it.
	ResourceDataDisk = "data-disk"
)

var (
	// ErrNodeRejected tells that another one has asked for the configuration of this VM before,
	// with another bootstrap key.
	ErrNodeRejected = errors.New("another bootstrap key was used for this VM")
	// ErrNodeReady tells that the node is in the cluster: it needs no configuration any more.
	ErrNodeReady = errors.New("the node is ready already")
	// ErrClusterClosed tells that nothing joins the cluster: it failed or is being deleted.
	ErrClusterClosed = errors.New("the cluster takes no nodes")
)

// GroupOwner returns the cluster a group of ovirt-autoscaling belongs to, and the node group: nil
// for the control plane. ErrNotFound: the group is not one of this service.
func (s *Store) GroupOwner(ctx context.Context, group uuid.UUID) (*Cluster, *NodeGroup, error) {
	var resource Resource
	err := s.take(ctx, &resource, "kind = ? AND external_id = ?", ResourceAutoscalingGroup, group.String())
	if err != nil {
		return nil, nil, err
	}
	cluster, err := s.Cluster(ctx, resource.ClusterID)
	if err != nil || resource.NodeGroupID == nil {
		return cluster, nil, err
	}
	var nodes NodeGroup
	if err := s.take(ctx, &nodes, "id = ?", *resource.NodeGroupID); err != nil {
		return nil, nil, err
	}
	return cluster, &nodes, nil
}

func (s *Store) take(ctx context.Context, row any, query string, args ...any) error {
	return notFound(s.db.WithContext(ctx).Where(query, args...).Take(row).Error)
}

func notFound(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound
	}
	return err
}

// NodeClaim is a VM that asks what to do. It was checked who it is.
type NodeClaim struct {
	VMID      uuid.UUID
	ClusterID uuid.UUID
	// NodeGroupID is nil for the control plane
	NodeGroupID    *uuid.UUID
	Name           string
	LifecycleState string
	// KeyHash is the SHA-256 of the bootstrap key
	KeyHash []byte
}

// NodeTurn is the answer to a NodeClaim.
type NodeTurn struct {
	// Action is "" when the node has to wait
	Action openapi.BootstrapAction
	// InitVM has the init role the node waits for. The role can only move when this VM is deleted, see
	// ReleaseInit.
	InitVM *uuid.UUID
}

// ClaimNode decides what a VM does. The claims of a cluster are decided one after another, so there
// is one node with the init role and one control plane node joining. A repeated claim gets the
// same answer.
func (s *Store) ClaimNode(ctx context.Context, claim NodeClaim) (NodeTurn, error) {
	var turn NodeTurn
	var refusal error // the transaction is committed with it: it stores what happened
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		cluster, err := lockCluster(tx, claim.ClusterID)
		if err != nil {
			return err
		}
		if cluster.Status == openapi.ClusterStatusDELETING || cluster.Status == openapi.ClusterStatusFAILED {
			refusal = ErrClusterClosed
			return nil
		}
		node, err := claimed(tx, claim)
		if err != nil {
			return err
		}
		if !bytes.Equal(node.BootstrapKeyHash, claim.KeyHash) || node.BootstrapState == openapi.NodeBootstrapStateRejected {
			refusal = ErrNodeRejected
			return reject(tx, node)
		}
		if node.BootstrapState == openapi.NodeBootstrapStateReady {
			refusal = ErrNodeReady
			return nil
		}
		if turn, err = decide(tx, cluster, node); err != nil {
			return err
		}
		change := Node{LifecycleState: &claim.LifecycleState, IsInit: turn.Action == openapi.BootstrapActionInit, BootstrapState: node.BootstrapState}
		if turn.Action != "" && node.BootstrapState == openapi.NodeBootstrapStateWaiting {
			change.BootstrapState = openapi.NodeBootstrapStateIssued
		}
		return tx.Model(node).Select("lifecycle_state", "is_init", "bootstrap_state", "updated_at").Updates(change).Error
	})
	if err != nil {
		return NodeTurn{}, err
	}
	return turn, refusal
}

func lockCluster(tx *gorm.DB, id uuid.UUID) (*Cluster, error) {
	var cluster Cluster
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Take(&cluster).Error
	return &cluster, notFound(err)
}

// claimed returns the row of a node, a new one for the first claim.
func claimed(tx *gorm.DB, claim NodeClaim) (*Node, error) {
	var node Node
	err := tx.Where("vm_id = ?", claim.VMID).Take(&node).Error
	if err == nil {
		if node.ClusterID != claim.ClusterID {
			return nil, fmt.Errorf("the VM %s is a node of another cluster already", claim.VMID)
		}
		return &node, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	node = Node{
		VMID: claim.VMID, ClusterID: claim.ClusterID, NodeGroupID: claim.NodeGroupID, Name: claim.Name,
		Role: openapi.NodeRoleControlPlane, BootstrapState: openapi.NodeBootstrapStateWaiting, BootstrapKeyHash: claim.KeyHash,
	}
	if claim.NodeGroupID != nil {
		node.Role = openapi.NodeRoleWorker
	}
	return &node, tx.Create(&node).Error
}

// reject ends the start of a node: one of the two that asked is not the VM, and nobody can tell
// which one.
func reject(tx *gorm.DB, node *Node) error {
	if node.BootstrapState == openapi.NodeBootstrapStateRejected {
		return nil
	}
	vm := node.VMID.String()
	if err := tx.Create(&Event{
		ClusterID: node.ClusterID, Type: openapi.EventTypeWarning, Reason: "NodeIdentityRejected", ResourceID: &vm,
		Message: "The configuration of the node " + node.Name + " was asked for with two different keys. " +
			"One of the two is not the VM: it may have got the configuration, with the private keys of the cluster if " +
			"this is a control plane node",
	}).Error; err != nil {
		return err
	}
	if node.BootstrapState == openapi.NodeBootstrapStateReady {
		return nil // it works; the event tells of the attempt
	}
	return tx.Model(node).Update("bootstrap_state", openapi.NodeBootstrapStateRejected).Error
}

func decide(tx *gorm.DB, cluster *Cluster, node *Node) (NodeTurn, error) {
	if node.Superseded {
		return NodeTurn{}, nil
	}
	if node.IsInit {
		return NodeTurn{Action: openapi.BootstrapActionInit}, nil
	}
	if node.Role == openapi.NodeRoleWorker {
		// while the control plane is replaced its API does not answer, and the kubelet of the new node
		// must not be newer than it
		if cluster.APISeenAt == nil || cluster.Status == openapi.ClusterStatusUPDATING {
			return NodeTurn{}, nil
		}
		return NodeTurn{Action: openapi.BootstrapActionJoin}, nil
	}
	var others []Node
	if err := tx.Where("cluster_id = ? AND role = ? AND vm_id <> ?", cluster.ID, node.Role, node.VMID).Find(&others).Error; err != nil {
		return NodeTurn{}, err
	}
	moves, err := initMoves(tx, cluster)
	if err != nil {
		return NodeTurn{}, err
	}
	if moves {
		for _, other := range others {
			if other.Superseded && cluster.ControlPlaneReplicas > 1 {
				// it would serve the data of before at the same address; the controller forgets it when its
				// VM is gone
				return NodeTurn{}, nil
			}
			if other.IsInit {
				return NodeTurn{InitVM: &other.VMID}, nil
			}
		}
		return NodeTurn{Action: openapi.BootstrapActionInit}, nil
	}
	if cluster.ControlPlaneReplicas == 1 {
		// a second member of etcd beside the only one: with either of them gone there is no quorum
		return NodeTurn{}, nil
	}
	for _, other := range others {
		switch other.BootstrapState {
		case openapi.NodeBootstrapStateWaiting, openapi.NodeBootstrapStateReady:
		default:
			// on its way, or it stopped half-way and may be a member of etcd
			return NodeTurn{}, nil
		}
	}
	return NodeTurn{Action: openapi.BootstrapActionJoinControlPlane}, nil
}

// initMoves tells whether another VM may run `kubeadm init`. Once the API of the cluster has answered
// that would make a second cluster, unless the new VM goes on with the data of the one before.
func initMoves(tx *gorm.DB, cluster *Cluster) (bool, error) {
	if cluster.APISeenAt == nil {
		return true, nil
	}
	if cluster.ControlPlaneReplicas != 1 {
		return false, nil
	}
	return hasDataDisk(tx, cluster.ID)
}

func hasDataDisk(tx *gorm.DB, cluster uuid.UUID) (bool, error) {
	var disks int64
	err := tx.Model(&Resource{}).Where("cluster_id = ? AND kind = ? AND external_id IS NOT NULL", cluster, ResourceDataDisk).Count(&disks).Error
	return disks > 0, err
}

// InitNode returns a node that has the init role, and its cluster, or ErrNotFound.
func (s *Store) InitNode(ctx context.Context, vm uuid.UUID) (*Node, *Cluster, error) {
	var node Node
	if err := s.take(ctx, &node, "vm_id = ? AND is_init AND NOT superseded", vm); err != nil {
		return nil, nil, err
	}
	cluster, err := s.Cluster(ctx, node.ClusterID)
	return &node, cluster, err
}

// ReleaseInit takes the init role from a VM that is deleted, if another one may have it.
func (s *Store) ReleaseInit(ctx context.Context, cluster, vm uuid.UUID) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row, err := lockCluster(tx, cluster)
		if err != nil {
			return err
		}
		if moves, err := initMoves(tx, row); err != nil || !moves {
			return err
		}
		var node Node
		err = tx.Where("vm_id = ? AND cluster_id = ? AND is_init", vm, cluster).Take(&node).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		id := vm.String()
		event := Event{
			ClusterID: cluster, Type: openapi.EventTypeWarning, Reason: "InitNodeLost", ResourceID: &id,
			Message: "The VM of " + node.Name + ", the first control plane node, was deleted before the API of the cluster " +
				"came up. Another one starts the cluster",
		}
		if row.APISeenAt != nil {
			event.Reason, event.Message = "ControlPlaneReplaced", "The control plane VM "+node.Name+" is deleted. Another one goes on with the data of the cluster"
			if row.Status == openapi.ClusterStatusUPDATING {
				event.Type = openapi.EventTypeNormal
			}
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		return tx.Delete(&node).Error
	})
}

// SetNodeWaits stores what a node waits for before it gets its configuration.
func (s *Store) SetNodeWaits(ctx context.Context, vm uuid.UUID, message string) error {
	return s.db.WithContext(ctx).Model(&Node{VMID: vm}).
		Where("bootstrap_state = ? AND bootstrap_message IS DISTINCT FROM ?", openapi.NodeBootstrapStateIssued, message).
		Update("bootstrap_message", message).Error
}

// NodeReport is how far a node is.
type NodeReport struct {
	VMID    uuid.UUID
	KeyHash []byte
	State   openapi.NodeReportState
	// Message is for users: no secrets
	Message string
}

// ReportNode stores a report. ErrNotFound: the VM has never asked for its configuration.
func (s *Store) ReportNode(ctx context.Context, report NodeReport) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var node Node
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("vm_id = ?", report.VMID).Take(&node).Error; err != nil {
			return notFound(err)
		}
		if !bytes.Equal(node.BootstrapKeyHash, report.KeyHash) {
			return ErrNodeRejected
		}
		switch node.BootstrapState {
		case openapi.NodeBootstrapStateRejected:
			return ErrNodeRejected
		case openapi.NodeBootstrapStateReady:
			return nil
		}
		failed := report.State == openapi.NodeReportStateFailed
		if failed && node.BootstrapState != openapi.NodeBootstrapStateFailed {
			vm := node.VMID.String()
			if err := tx.Create(&Event{
				ClusterID: node.ClusterID, Type: openapi.EventTypeWarning, Reason: "NodeBootstrapFailed", ResourceID: &vm,
				Message: node.Name + ": " + report.Message,
			}).Error; err != nil {
				return err
			}
		}
		change := Node{
			BootstrapState: openapi.NodeBootstrapStateRunning, BootstrapMessage: &report.Message, BootstrappedAt: node.BootstrappedAt,
		}
		if failed {
			change.BootstrapState, change.BootstrappedAt = openapi.NodeBootstrapStateFailed, nil
		} else if report.State == openapi.NodeReportStateSucceeded && node.BootstrappedAt == nil {
			now := time.Now().UTC()
			change.BootstrappedAt = &now
		}
		return tx.Model(&node).Select("bootstrap_state", "bootstrap_message", "bootstrapped_at", "updated_at").Updates(change).Error
	})
}

// Nodes returns the nodes of clusters, the oldest first.
func (s *Store) Nodes(ctx context.Context, clusters ...uuid.UUID) ([]Node, error) {
	var rows []Node
	err := s.db.WithContext(ctx).Where("cluster_id IN ?", clusters).Order("created_at, vm_id").Find(&rows).Error
	return rows, err
}

// NodeFacts are what the other services tell about a node. A field that is nil does not change.
type NodeFacts struct {
	LifecycleState *string
	// Ready is what Kubernetes says
	Ready          *bool
	KubeletVersion *string
	InternalIP     *string
}

// SetNodeFacts stores what is new. The first time Kubernetes calls a node ready it is Ready for
// good: it gets no configuration any more.
func (s *Store) SetNodeFacts(ctx context.Context, node *Node, facts NodeFacts) error {
	columns := map[string]any{}
	set := func(column string, old, value *string) {
		if value != nil && (old == nil || *old != *value) {
			columns[column] = *value
		}
	}
	set("lifecycle_state", node.LifecycleState, facts.LifecycleState)
	set("kubelet_version", node.KubeletVersion, facts.KubeletVersion)
	set("internal_ip", node.InternalIP, facts.InternalIP)
	if facts.Ready != nil {
		if *facts.Ready != node.KubernetesReady {
			columns["kubernetes_ready"] = *facts.Ready
		}
		if *facts.Ready && node.BootstrapState != openapi.NodeBootstrapStateReady {
			columns["bootstrap_state"], columns["bootstrap_message"] = openapi.NodeBootstrapStateReady, nil
		}
	}
	if len(columns) == 0 {
		return nil
	}
	event := readiness(node, facts)
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(node).Updates(columns).Error; err != nil || event == nil {
			return err
		}
		return tx.Create(event).Error
	})
}

// readiness returns the event of a node that has become ready or is not any more, or nil. One that
// leaves is not worth it: its deletion follows.
func readiness(node *Node, facts NodeFacts) *Event {
	if facts.Ready == nil || *facts.Ready == node.KubernetesReady {
		return nil
	}
	vm := node.VMID.String()
	if *facts.Ready {
		return &Event{
			ClusterID: node.ClusterID, Type: openapi.EventTypeNormal, Reason: "NodeReady", ResourceID: &vm,
			Message: "The node " + node.Name + " is ready",
		}
	}
	state := facts.LifecycleState
	if state == nil {
		state = node.LifecycleState
	}
	if strings.HasPrefix(deref(state), "Terminating") {
		return nil
	}
	return &Event{
		ClusterID: node.ClusterID, Type: openapi.EventTypeWarning, Reason: "NodeNotReady", ResourceID: &vm,
		Message: "The node " + node.Name + " is not ready any more",
	}
}

// RemoveNode forgets a node whose VM is gone. The one with the init role needs ReleaseInit.
func (s *Store) RemoveNode(ctx context.Context, vm uuid.UUID) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		node := Node{VMID: vm}
		// with several control plane nodes the first one is as the others once the cluster is there
		result := tx.Clauses(clause.Returning{}).Where("NOT is_init OR cluster_id IN (?)",
			tx.Model(&Cluster{}).Select("id").Where("control_plane_replicas > 1 AND api_seen_at IS NOT NULL")).Delete(&node)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		id := vm.String()
		return tx.Create(&Event{
			ClusterID: node.ClusterID, Type: openapi.EventTypeNormal, Reason: "NodeDeleted", ResourceID: &id,
			Message: "The node " + node.Name + " is deleted",
		}).Error
	})
}
