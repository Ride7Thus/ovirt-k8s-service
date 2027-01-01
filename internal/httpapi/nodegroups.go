package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/neighbours"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/validation"
)

var groupFields = neighbours.MachineFields{CPU: "cpu", Memory: "memory_gb", Number: "scaling.max_size"}

func nodeGroupError(err error) error {
	var limit *store.LimitError
	switch {
	case errors.As(err, &limit):
		return invalid("scaling.max_size", fmt.Sprintf("must be at most %d: a cluster with one control plane node can have %d workers, "+
			"counted by the max_size of all its node groups", limit.Left, limit.Max))
	case errors.Is(err, store.ErrNotFound):
		return &Error{Status: http.StatusNotFound, Detail: "Node group not found"}
	case errors.Is(err, store.ErrGroupClosed):
		return &Error{Status: http.StatusConflict, Detail: "The node group is being deleted"}
	case errors.Is(err, store.ErrClusterClosed):
		return &Error{Status: http.StatusConflict, Detail: "The cluster has failed or is being deleted"}
	case errors.Is(err, store.ErrExists):
		return &Error{Status: http.StatusConflict, Detail: "The cluster has a node group with this name"}
	}
	return err
}

// answerGroups adds to the node groups of a cluster what the other tables have about them.
func (h handlers) answerGroups(ctx context.Context, cluster uuid.UUID, rows ...store.NodeGroup) ([]openapi.NodeGroup, error) {
	resources, err := h.Clusters.Resources(ctx, cluster)
	if err != nil {
		return nil, err
	}
	nodes, err := h.Clusters.Nodes(ctx, cluster)
	if err != nil {
		return nil, err
	}
	owner, err := h.cluster(ctx, cluster)
	if err != nil {
		return nil, err
	}
	version, err := h.Clusters.Version(ctx, owner.KubernetesVersion)
	if err != nil {
		return nil, err
	}
	groups := make([]openapi.NodeGroup, len(rows))
	for i := range rows {
		row := &rows[i]
		g := openapi.NodeGroup{
			ID: row.ID, ClusterID: row.ClusterID, Name: row.Name, Os: row.OS,
			KubernetesVersion: row.KubernetesVersion, PlatformVersion: row.Patch, Status: row.Status, StatusReason: row.StatusReason,
			Scaling: openapi.Scaling{MinSize: row.MinSize, DesiredSize: row.DesiredSize, MaxSize: row.MaxSize}, Autoscaling: row.Autoscaling,
			CPU: row.CPU, MemoryGb: row.MemoryGB, DiskSizeGb: row.DiskSizeGB,
			// null is not in the contract
			Labels: openapi.NodeLabels{}, Taints: append(openapi.Taints{}, row.Taints...),
			OvirtClusterID: row.OvirtClusterID, VnicProfileID: row.VnicProfileID,
			CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		}
		for key, value := range row.Labels {
			g.Labels[key] = value
		}
		image := version.Image(row.OS)
		g.UpgradeAvailable = image != nil && image.TemplateID != row.TemplateID
		for _, r := range resources {
			if r.Kind == store.ResourceAutoscalingGroup && r.NodeGroupID != nil && *r.NodeGroupID == g.ID && r.ExternalID != nil {
				g.AutoscalingGroupID, g.AutoscalingGroupName = r.ExternalID, &r.Name
			}
		}
		for _, n := range nodes {
			if n.KubernetesReady && n.NodeGroupID != nil && *n.NodeGroupID == g.ID {
				g.NodesReady++
			}
		}
		groups[i] = g
	}
	return groups, nil
}

func (h handlers) oneGroup(ctx context.Context, row *store.NodeGroup) (openapi.NodeGroup, error) {
	list, err := h.answerGroups(ctx, row.ClusterID, *row)
	if err != nil {
		return openapi.NodeGroup{}, err
	}
	return list[0], nil
}

// ListNodeGroups returns the node groups of a cluster.
func (h handlers) ListNodeGroups(ctx context.Context, request openapi.ListNodeGroupsRequestObject) (openapi.ListNodeGroupsResponseObject, error) {
	if _, err := h.cluster(ctx, request.ClusterID); err != nil {
		return nil, err
	}
	rows, err := h.Clusters.NodeGroups(ctx, request.ClusterID)
	if err != nil {
		return nil, err
	}
	list, err := h.answerGroups(ctx, request.ClusterID, rows...)
	return openapi.ListNodeGroups200JSONResponse(list), err
}

// GetNodeGroup returns a node group.
func (h handlers) GetNodeGroup(ctx context.Context, request openapi.GetNodeGroupRequestObject) (openapi.GetNodeGroupResponseObject, error) {
	row, err := h.Clusters.NodeGroup(ctx, request.NodeGroupID)
	if err != nil {
		return nil, nodeGroupError(err)
	}
	g, err := h.oneGroup(ctx, row)
	return openapi.GetNodeGroup200JSONResponse(g), err
}

// CreateNodeGroup stores a new node group; the controller makes it once the cluster works.
func (h handlers) CreateNodeGroup(ctx context.Context, request openapi.CreateNodeGroupRequestObject) (openapi.CreateNodeGroupResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	cluster, err := h.cluster(ctx, request.ClusterID)
	if err != nil {
		return nil, err
	}
	if err := h.ready(); err != nil {
		return nil, err
	}
	body := request.Body
	row := &store.NodeGroup{
		ClusterID: cluster.ID, Name: body.Name, MinSize: body.Scaling.MinSize, DesiredSize: body.Scaling.DesiredSize,
		MaxSize: body.Scaling.MaxSize, CPU: body.CPU, MemoryGB: body.MemoryGb, DiskSizeGB: body.DiskSizeGb,
		OvirtClusterID: body.OvirtClusterID, VnicProfileID: body.VnicProfileID,
	}
	if body.Autoscaling != nil {
		row.Autoscaling = *body.Autoscaling
	}
	row.OS = cluster.OS
	if body.Os != nil {
		row.OS = *body.Os
	}
	version, err := h.Clusters.Version(ctx, cluster.KubernetesVersion)
	if err != nil {
		return nil, err
	}
	image := version.Image(row.OS)
	if image == nil {
		return nil, noImage(version)
	}
	if err := h.Neighbours.CheckDisk(ctx, "disk_size_gb", image.TemplateID, row.DiskSizeGB); err != nil {
		return nil, err
	}
	if err := h.Neighbours.CheckRoom(ctx, groupFields, row.CPU, row.MemoryGB, row.MaxSize); err != nil {
		return nil, err
	}
	nodeSettings(row, body.Labels, body.Taints)
	if err := h.Neighbours.CheckNodeGroup(ctx, cluster, row); err != nil {
		return nil, err
	}
	switch err := h.Clusters.AddNodeGroup(ctx, row, user); {
	case errors.Is(err, store.ErrNotFound):
		return nil, errNoCluster
	case errors.Is(err, store.ErrNoImage):
		return nil, invalid("os", "its image was just taken out of the catalog")
	case err != nil:
		return nil, nodeGroupError(err)
	}
	g, err := h.oneGroup(ctx, row)
	return openapi.CreateNodeGroup201JSONResponse(g), err
}

// nodeSettings sets what is there of the labels and taints.
func nodeSettings(row *store.NodeGroup, labels *openapi.NodeLabels, taints *openapi.Taints) {
	if labels != nil {
		row.Labels = map[string]string{}
		for key, value := range *labels {
			row.Labels[key] = value
		}
	}
	if taints != nil {
		row.Taints = append([]openapi.Taint{}, *taints...)
	}
}

// UpdateNodeGroup changes a node group; the controller applies it.
func (h handlers) UpdateNodeGroup(ctx context.Context, request openapi.UpdateNodeGroupRequestObject) (openapi.UpdateNodeGroupResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.checkMachines(ctx, request.NodeGroupID, request.Body); err != nil {
		return nil, err
	}
	row, err := h.Clusters.ChangeNodeGroup(ctx, request.NodeGroupID, user, func(row *store.NodeGroup) error {
		body := request.Body
		follows := row.Autoscaling
		if body.Autoscaling != nil {
			row.Autoscaling = *body.Autoscaling
		}
		follows = follows && row.Autoscaling
		if s := body.Scaling; s != nil {
			if follows && s.DesiredSize != nil && *s.DesiredSize != row.DesiredSize {
				return invalid("scaling.desired_size", "follows the pods: turn autoscaling off to set it")
			}
			assign(&row.MinSize, s.MinSize)
			assign(&row.DesiredSize, s.DesiredSize)
			assign(&row.MaxSize, s.MaxSize)
			if follows && row.MinSize <= row.MaxSize {
				row.DesiredSize = min(max(row.DesiredSize, row.MinSize), row.MaxSize)
			}
			// what was left out counts too
			if errs := validation.Scaling(openapi.Scaling{MinSize: row.MinSize, DesiredSize: row.DesiredSize, MaxSize: row.MaxSize}); len(errs) > 0 {
				return errs
			}
		}
		assign(&row.CPU, body.CPU)
		assign(&row.MemoryGB, body.MemoryGb)
		assign(&row.DiskSizeGB, body.DiskSizeGb)
		nodeSettings(row, body.Labels, body.Taints)
		return nil
	})
	if err != nil {
		return nil, nodeGroupError(err)
	}
	g, err := h.oneGroup(ctx, row)
	return openapi.UpdateNodeGroup200JSONResponse(g), err
}

// checkMachines asks the other services about the new size of a node group, before the transaction: they
// may take their time.
func (h handlers) checkMachines(ctx context.Context, id uuid.UUID, body *openapi.NodeGroupUpdate) error {
	scaling := openapi.ScalingUpdate{}
	if body.Scaling != nil {
		scaling = *body.Scaling
	}
	sized := body.CPU != nil || body.MemoryGb != nil || scaling.MaxSize != nil
	if !sized && body.DiskSizeGb == nil {
		return nil
	}
	row, err := h.Clusters.NodeGroup(ctx, id)
	if err != nil {
		return nodeGroupError(err)
	}
	if body.DiskSizeGb != nil {
		if err := h.Neighbours.CheckDisk(ctx, "disk_size_gb", row.TemplateID, *body.DiskSizeGb); err != nil {
			return err
		}
	}
	if !sized {
		return nil
	}
	assign(&row.CPU, body.CPU)
	assign(&row.MemoryGB, body.MemoryGb)
	assign(&row.MaxSize, scaling.MaxSize)
	return h.Neighbours.CheckRoom(ctx, groupFields, row.CPU, row.MemoryGB, row.MaxSize)
}

// UpgradeNodeGroup gives a node group the current image of the catalog; the controller replaces the nodes.
func (h handlers) UpgradeNodeGroup(ctx context.Context, request openapi.UpgradeNodeGroupRequestObject) (openapi.UpgradeNodeGroupResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	row, err := h.Clusters.UpgradeNodeGroup(ctx, request.NodeGroupID, user)
	if errors.Is(err, store.ErrNoImage) {
		return nil, &Error{Status: http.StatusConflict, Detail: "The Kubernetes version of the cluster has no image of the operating system of the node group"}
	}
	if errors.Is(err, store.ErrUpdating) {
		return nil, &Error{Status: http.StatusConflict, Detail: "The control plane is being upgraded: the node groups come after it"}
	}
	if err != nil {
		return nil, nodeGroupError(err)
	}
	g, err := h.oneGroup(ctx, row)
	return openapi.UpgradeNodeGroup200JSONResponse(g), err
}

func assign(field, value *int32) {
	if value != nil {
		*field = *value
	}
}

// DeleteNodeGroup asks for the deletion; the controller does it.
func (h handlers) DeleteNodeGroup(ctx context.Context, request openapi.DeleteNodeGroupRequestObject) (openapi.DeleteNodeGroupResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	force := request.Params.Force != nil && *request.Params.Force
	row, err := h.Clusters.DeleteNodeGroup(ctx, request.NodeGroupID, user, force)
	if err != nil {
		return nil, nodeGroupError(err)
	}
	g, err := h.oneGroup(ctx, row)
	return openapi.DeleteNodeGroup202JSONResponse(g), err
}
