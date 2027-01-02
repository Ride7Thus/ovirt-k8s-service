package httpapi

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/neighbours"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/validation"
)

var errNoCluster = &Error{Status: http.StatusNotFound, Detail: "Cluster not found"}

// caller is who asks; the events of the cluster tell it.
func caller(ctx context.Context) (string, error) {
	if user := userOf(ctx); user != "" {
		return user, nil
	}
	return "", errors.New("the authenticator told no user")
}

func (h handlers) cluster(ctx context.Context, id uuid.UUID) (*store.Cluster, error) {
	row, err := h.Clusters.Cluster(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errNoCluster
	}
	return row, err
}

// answer adds to clusters what the other tables have about them.
func (h handlers) answer(ctx context.Context, rows ...store.Cluster) ([]openapi.Cluster, error) {
	ids := make([]uuid.UUID, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	steps, err := h.Clusters.ClusterSteps(ctx, ids...)
	if err != nil {
		return nil, err
	}
	resources, err := h.Clusters.Resources(ctx, ids...)
	if err != nil {
		return nil, err
	}
	groups, err := h.Clusters.NodeGroups(ctx, ids...)
	if err != nil {
		return nil, err
	}
	catalog, err := h.Clusters.Versions(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := h.Clusters.Nodes(ctx, ids...)
	if err != nil {
		return nil, err
	}
	clusters := make([]openapi.Cluster, len(rows))
	for i, row := range rows {
		c := clusterOf(&row)
		for _, s := range steps[c.ID] {
			c.Progress = append(c.Progress, openapi.ClusterStep{
				Step: s.Step, State: s.State, StartedAt: s.StartedAt, FinishedAt: s.FinishedAt, Message: s.Message,
			})
		}
		for _, r := range resources {
			// without an id it is not made yet
			if r.ClusterID != c.ID || r.NodeGroupID != nil || r.ExternalID == nil {
				continue
			}
			switch r.Kind {
			case store.ResourceAutoscalingGroup:
				c.Resources.AutoscalingGroupID, c.Resources.AutoscalingGroupName = r.ExternalID, &r.Name
			case store.ResourceLoadBalancer:
				c.Resources.LoadBalancerID, c.Resources.LoadBalancerName = r.ExternalID, &r.Name
			case store.ResourceFloatingIP:
				c.Resources.FloatingIPID = r.ExternalID
			case store.ResourceDataDisk:
				c.Resources.DataDiskID, c.Resources.DataDiskName = r.ExternalID, &r.Name
			}
		}
		for _, g := range groups {
			if g.ClusterID == c.ID {
				c.Summary.NodeGroups++
				c.Summary.NodesDesired += g.DesiredSize
			}
		}
		for _, n := range nodes {
			if n.ClusterID == c.ID && n.KubernetesReady {
				c.Summary.NodesReady++
			}
		}
		for j := range catalog {
			if catalog[j].Version == row.KubernetesVersion {
				c.UpgradeAvailable = row.Offers(catalog[j].Image(row.OS))
			}
		}
		clusters[i] = c
	}
	return clusters, nil
}

func clusterOf(row *store.Cluster) openapi.Cluster {
	c := openapi.Cluster{
		ID: row.ID, Name: row.Name, KubernetesVersion: row.KubernetesVersion, Os: row.OS, PlatformVersion: row.PlatformVersion,
		ControlPlane: openapi.ControlPlane{
			Replicas: row.ControlPlaneReplicas, CPU: row.ControlPlaneCPU,
			MemoryGb: row.ControlPlaneMemoryGB, DiskSizeGb: row.ControlPlaneDiskSizeGB,
		},
		Network: openapi.ClusterNetwork{
			VnicProfileID: row.VnicProfileID, SubnetID: row.SubnetID, VipSubnetID: row.VipSubnetID,
			ExternalNetworkID: row.ExternalNetworkID, PodCidr: row.PodCIDR, ServiceCidr: row.ServiceCIDR,
		},
		OvirtClusterID: row.OvirtClusterID, SSHAuthorizedKeys: slices.Clone(row.SSHAuthorizedKeys),
		DeletionProtection: row.DeletionProtection, Tags: openapi.Tags{},
		Status: row.Status, StatusReason: row.StatusReason, Endpoint: row.Endpoint, InternalEndpoint: row.InternalEndpoint,
		Health:    openapi.ClusterHealth{Issues: slices.Clone(row.Issues)},
		Summary:   openapi.ClusterSummary{NodesDesired: row.ControlPlaneReplicas},
		Progress:  []openapi.ClusterStep{},
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	for key, value := range row.Tags {
		c.Tags[key] = value
	}
	// null is not in the contract
	if c.SSHAuthorizedKeys == nil {
		c.SSHAuthorizedKeys = openapi.SSHAuthorizedKeys{}
	}
	if c.Health.Issues == nil {
		c.Health.Issues = []openapi.HealthIssue{}
	}
	if row.CACertificate != nil {
		c.CertificateAuthorityData = new(base64.StdEncoding.EncodeToString([]byte(*row.CACertificate)))
	}
	return c
}

func (h handlers) one(ctx context.Context, row *store.Cluster) (openapi.Cluster, error) {
	list, err := h.answer(ctx, *row)
	if err != nil {
		return openapi.Cluster{}, err
	}
	return list[0], nil
}

// ListClusters returns all clusters.
func (h handlers) ListClusters(ctx context.Context, _ openapi.ListClustersRequestObject) (openapi.ListClustersResponseObject, error) {
	rows, err := h.Clusters.Clusters(ctx)
	if err != nil {
		return nil, err
	}
	list, err := h.answer(ctx, rows...)
	return openapi.ListClusters200JSONResponse(list), err
}

// GetCluster returns a cluster.
func (h handlers) GetCluster(ctx context.Context, request openapi.GetClusterRequestObject) (openapi.GetClusterResponseObject, error) {
	row, err := h.cluster(ctx, request.ClusterID)
	if err != nil {
		return nil, err
	}
	c, err := h.one(ctx, row)
	return openapi.GetCluster200JSONResponse(c), err
}

// ready refuses while a service a cluster needs is missing or too old.
func (h handlers) ready() error {
	if err := h.Neighbours.Ready(); err != nil {
		return &Error{Status: http.StatusBadGateway, Detail: err.Error()}
	}
	return nil
}

func (h handlers) checkTemplate(ctx context.Context, id uuid.UUID) error {
	if err := h.ready(); err != nil {
		return err
	}
	return h.Neighbours.CheckTemplate(ctx, id)
}

// CreateCluster stores a new cluster; the controller makes it.
func (h handlers) CreateCluster(ctx context.Context, request openapi.CreateClusterRequestObject) (openapi.CreateClusterResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.ready(); err != nil {
		return nil, err
	}
	body := request.Body
	version, err := h.Clusters.Version(ctx, body.KubernetesVersion)
	if errors.Is(err, store.ErrNotFound) {
		return nil, invalid("kubernetes_version", "is not in the catalog")
	}
	if err != nil {
		return nil, err
	}
	if version.Status != openapi.KubernetesVersionStatusAvailable {
		return nil, invalid("kubernetes_version", "is "+string(version.Status)+": new clusters cannot have it")
	}
	os := version.DefaultOS
	if body.Os != nil {
		os = *body.Os
	}
	image := version.Image(os)
	if image == nil {
		return nil, noImage(version)
	}
	row := &store.Cluster{
		Name: body.Name, KubernetesVersion: version.Version, OS: os, ControlPlaneReplicas: body.ControlPlane.Replicas,
		ControlPlaneCPU: body.ControlPlane.CPU, ControlPlaneMemoryGB: body.ControlPlane.MemoryGb,
		ControlPlaneDiskSizeGB: body.ControlPlane.DiskSizeGb, VnicProfileID: body.Network.VnicProfileID,
		SubnetID: body.Network.SubnetID, VipSubnetID: body.Network.VipSubnetID, ExternalNetworkID: body.Network.ExternalNetworkID,
		PodCIDR: body.Network.PodCidr, ServiceCIDR: body.Network.ServiceCidr, OvirtClusterID: body.OvirtClusterID,
		DeletionProtection: body.DeletionProtection,
	}
	settings(row, body.SSHAuthorizedKeys, body.Tags)
	if err := h.Neighbours.CheckDisk(ctx, "control_plane.disk_size_gb", image.TemplateID, row.ControlPlaneDiskSizeGB); err != nil {
		return nil, err
	}
	if err := h.Neighbours.CheckRoom(ctx, neighbours.MachineFields{
		CPU: "control_plane.cpu", Memory: "control_plane.memory_gb", Number: "control_plane.replicas",
	}, row.ControlPlaneCPU, row.ControlPlaneMemoryGB, row.ControlPlaneReplicas); err != nil {
		return nil, err
	}
	if err := h.Neighbours.CheckCluster(ctx, row); err != nil {
		return nil, err
	}
	switch err := h.Clusters.AddCluster(ctx, row, user); {
	case errors.Is(err, store.ErrExists):
		return nil, &Error{Status: http.StatusConflict, Detail: "There is a cluster with this name"}
	case errors.Is(err, store.ErrNotFound):
		return nil, invalid("kubernetes_version", "it or its image was just taken out of the catalog")
	case err != nil:
		return nil, err
	}
	c, err := h.one(ctx, row)
	return openapi.CreateCluster201JSONResponse(c), err
}

func noImage(version *store.KubernetesVersion) error {
	return invalid("os", "Kubernetes "+version.Version+" has no image of it, only of: "+systems(version))
}

func invalid(field, message string) error {
	return validation.Errors{openapi.FieldError{Field: field, Message: message}}
}

// settings sets what is there of the ones both a new and a changed cluster have.
func settings(row *store.Cluster, keys *openapi.SSHAuthorizedKeys, tags *openapi.Tags) {
	if keys != nil {
		row.SSHAuthorizedKeys = append([]string{}, *keys...)
	}
	if tags != nil {
		row.Tags = map[string]string{}
		for key, value := range *tags {
			row.Tags[key] = value
		}
	}
}

// UpdateCluster changes the settings that can be changed. New SSH keys are for new nodes.
func (h handlers) UpdateCluster(ctx context.Context, request openapi.UpdateClusterRequestObject) (openapi.UpdateClusterResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	row, err := h.Clusters.ChangeCluster(ctx, request.ClusterID, user, func(row *store.Cluster) {
		settings(row, request.Body.SSHAuthorizedKeys, request.Body.Tags)
		if request.Body.DeletionProtection != nil {
			row.DeletionProtection = *request.Body.DeletionProtection
		}
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, errNoCluster
	case errors.Is(err, store.ErrClusterClosed):
		return nil, &Error{Status: http.StatusConflict, Detail: "The cluster is being deleted"}
	case err != nil:
		return nil, err
	}
	c, err := h.one(ctx, row)
	return openapi.UpdateCluster200JSONResponse(c), err
}

// UpgradeCluster gives the control plane another image; the controller replaces the VM.
func (h handlers) UpgradeCluster(ctx context.Context, request openapi.UpgradeClusterRequestObject) (openapi.UpgradeClusterResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	version := ""
	if request.Body.KubernetesVersion != nil {
		version = *request.Body.KubernetesVersion
	}
	row, err := h.Clusters.UpgradeCluster(ctx, request.ClusterID, version, user)
	conflict := func(detail string) (openapi.UpgradeClusterResponseObject, error) {
		return nil, &Error{Status: http.StatusConflict, Detail: detail}
	}
	var (
		unfit *store.VersionError
		skew  *store.SkewError
	)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, errNoCluster
	case errors.Is(err, store.ErrClusterClosed):
		return conflict("The cluster is being deleted")
	case errors.Is(err, store.ErrNotActive):
		return conflict("The cluster is not active")
	case errors.Is(err, store.ErrUpdating):
		return conflict("The control plane is being upgraded")
	case errors.Is(err, store.ErrNoDataDisk):
		return conflict("The control plane has no data disk: its data cannot move to another VM")
	case errors.Is(err, store.ErrNoImage):
		return conflict("The version has no image of the operating system of the control plane")
	case errors.As(err, &skew):
		return conflict("The nodes would be too old for this version. Upgrade these node groups first: " + strings.Join(skew.Groups, ", "))
	case errors.As(err, &unfit):
		return nil, invalid("kubernetes_version", unfit.Reason)
	case err != nil:
		return nil, err
	}
	c, err := h.one(ctx, row)
	return openapi.UpgradeCluster200JSONResponse(c), err
}

// DeleteCluster asks for the deletion; the controller does it.
func (h handlers) DeleteCluster(ctx context.Context, request openapi.DeleteClusterRequestObject) (openapi.DeleteClusterResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	withVolumes := request.Params.DeleteVolumes != nil && *request.Params.DeleteVolumes
	row, err := h.Clusters.DeleteCluster(ctx, request.ClusterID, user, withVolumes)
	var volumes *store.VolumesError
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, errNoCluster
	case errors.Is(err, store.ErrProtected):
		return nil, &Error{Status: http.StatusConflict, Detail: "The deletion protection of the cluster is on"}
	case errors.As(err, &volumes):
		return nil, &Error{
			Status: http.StatusConflict,
			Detail: fmt.Sprintf("The cluster has %d persistent volumes: delete them in Kubernetes first, or set delete_volumes", volumes.Count),
		}
	case err != nil:
		return nil, err
	}
	c, err := h.one(ctx, row)
	return openapi.DeleteCluster202JSONResponse(c), err
}

// ListNodes returns the nodes of a cluster.
func (h handlers) ListNodes(ctx context.Context, request openapi.ListNodesRequestObject) (openapi.ListNodesResponseObject, error) {
	if _, err := h.cluster(ctx, request.ClusterID); err != nil {
		return nil, err
	}
	rows, err := h.Clusters.Nodes(ctx, request.ClusterID)
	if err != nil {
		return nil, err
	}
	list := openapi.ListNodes200JSONResponse{}
	for _, n := range rows {
		list = append(list, openapi.Node{
			VMID: n.VMID, Name: n.Name, Role: n.Role, NodeGroupID: n.NodeGroupID, LifecycleState: n.LifecycleState,
			BootstrapState: n.BootstrapState, BootstrapMessage: n.BootstrapMessage, KubernetesReady: n.KubernetesReady,
			KubeletVersion: n.KubeletVersion, InternalIP: n.InternalIP, CreatedAt: n.CreatedAt,
		})
	}
	return list, nil
}

// ListEvents returns the last events of a cluster.
func (h handlers) ListEvents(ctx context.Context, request openapi.ListEventsRequestObject) (openapi.ListEventsResponseObject, error) {
	if _, err := h.cluster(ctx, request.ClusterID); err != nil {
		return nil, err
	}
	rows, err := h.Clusters.Events(ctx, request.ClusterID, int(*request.Params.Limit))
	if err != nil {
		return nil, err
	}
	return openapi.ListEvents200JSONResponse(events(rows)), nil
}

func (h handlers) ListAllEvents(ctx context.Context, request openapi.ListAllEventsRequestObject) (openapi.ListAllEventsResponseObject, error) {
	rows, err := h.Clusters.AllEvents(ctx, int(*request.Params.Limit))
	if err != nil {
		return nil, err
	}
	return openapi.ListAllEvents200JSONResponse(events(rows)), nil
}

func events(rows []store.Event) []openapi.Event {
	list := []openapi.Event{}
	for _, e := range rows {
		list = append(list, openapi.Event{
			ClusterID: e.ClusterID, Time: e.Time, Type: e.Type, Reason: e.Reason, Message: e.Message, ResourceID: e.ResourceID, User: e.UserName,
		})
	}
	return list
}
