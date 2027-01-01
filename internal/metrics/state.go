package metrics

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// patience is how long the database has for its part of the answer.
const patience = 8 * time.Second

// Store has the clusters; *store.Store is it.
type Store interface {
	ControllerActive(ctx context.Context) (bool, error)
	Clusters(ctx context.Context) ([]store.Cluster, error)
	NodeGroups(ctx context.Context, clusters ...uuid.UUID) ([]store.NodeGroup, error)
	Nodes(ctx context.Context, clusters ...uuid.UUID) ([]store.Node, error)
	StorageTotals(ctx context.Context) (map[uuid.UUID]store.StorageTotal, error)
}

func description(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc(namespace+"_"+name, help, labels, nil)
}

var (
	databaseUp       = description("database_up", "1 when the database has answered; without it nothing is told about the clusters.")
	controllerActive = description("controller_active", "1 when an instance of the service, this one or another, works on the clusters.")
	clusterInfo      = description("cluster_info", "Always 1.", "cluster", "id", "version", "os")
	clusterStatus    = description("cluster_status", "1 for the status the cluster has.", "cluster", "status")
	clusterIssues    = description("cluster_health_issues", "Issues in the health of the cluster.", "cluster")
	clusterUpdating  = description("cluster_updating_since_timestamp_seconds", "When the upgrade or the restore under way was asked for.", "cluster")
	controlPlane     = description("control_plane_nodes_ready", "Control plane nodes that are ready.", "cluster")
	groupStatus      = description("node_group_status", "1 for the status the node group has.", "cluster", "node_group", "status")
	groupDesired     = description("node_group_nodes_desired", "Nodes the group is to have.", "cluster", "node_group")
	groupMax         = description("node_group_nodes_max", "Nodes the group may have.", "cluster", "node_group")
	groupReady       = description("node_group_nodes_ready", "Nodes of the group that are ready.", "cluster", "node_group")
	lastBackup       = description("cluster_last_backup_timestamp_seconds", "When the last backup of the cluster was finished; absent without one.", "cluster")
	volumeCount      = description("cluster_volumes", "Persistent volumes of the cluster.", "cluster")
	volumeBytes      = description("cluster_volumes_bytes", "Size of the persistent volumes of the cluster together.", "cluster")
)

// state reads the clusters every time it is asked.
type state struct {
	store  Store
	logger *logrus.Logger
}

func (s *state) Describe(descriptions chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		databaseUp, controllerActive, clusterInfo, clusterStatus, clusterIssues, clusterUpdating, controlPlane,
		groupStatus, groupDesired, groupMax, groupReady, lastBackup, volumeCount, volumeBytes,
	} {
		descriptions <- d
	}
}

func (s *state) Collect(metrics chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	list, err := s.read(ctx)
	up := 1.0
	if err != nil {
		s.logger.WithError(err).Warn("the metrics of the clusters cannot be read")
		up, list = 0, nil
	}
	metrics <- gauge(databaseUp, up)
	for _, m := range list {
		metrics <- m
	}
}

func gauge(d *prometheus.Desc, value float64, labels ...string) prometheus.Metric {
	return prometheus.MustNewConstMetric(d, prometheus.GaugeValue, value, labels...)
}

func (s *state) read(ctx context.Context) ([]prometheus.Metric, error) {
	active, err := s.store.ControllerActive(ctx)
	if err != nil {
		return nil, err
	}
	clusters, err := s.store.Clusters(ctx)
	if err != nil {
		return nil, err
	}
	names, ids := map[uuid.UUID]string{}, make([]uuid.UUID, len(clusters))
	for i := range clusters {
		ids[i], names[clusters[i].ID] = clusters[i].ID, clusters[i].Name
	}
	groups, err := s.store.NodeGroups(ctx, ids...)
	if err != nil {
		return nil, err
	}
	nodes, err := s.store.Nodes(ctx, ids...)
	if err != nil {
		return nil, err
	}
	totals, err := s.store.StorageTotals(ctx)
	if err != nil {
		return nil, err
	}
	// by the id of the cluster for its control plane, else by the one of the node group
	ready := map[uuid.UUID]float64{}
	for _, n := range nodes {
		if !n.KubernetesReady {
			continue
		}
		if n.NodeGroupID != nil {
			ready[*n.NodeGroupID]++
		} else {
			ready[n.ClusterID]++
		}
	}
	list := []prometheus.Metric{gauge(controllerActive, truth(active))}
	for i := range clusters {
		c := &clusters[i]
		version := c.KubernetesVersion
		if c.PlatformVersion != nil {
			version = *c.PlatformVersion
		}
		list = append(list, gauge(clusterInfo, 1, c.Name, c.ID.String(), version, c.OS), gauge(clusterStatus, 1, c.Name, string(c.Status)),
			gauge(clusterIssues, float64(len(c.Issues)), c.Name), gauge(controlPlane, ready[c.ID], c.Name))
		if c.Status == openapi.ClusterStatusUPDATING && c.UpdatingSince != nil {
			list = append(list, gauge(clusterUpdating, float64(c.UpdatingSince.Unix()), c.Name))
		}
		total := totals[c.ID]
		if total.LastBackup != nil {
			list = append(list, gauge(lastBackup, float64(total.LastBackup.Unix()), c.Name))
		}
		list = append(list, gauge(volumeCount, float64(total.Volumes), c.Name), gauge(volumeBytes, float64(total.VolumeBytes), c.Name))
	}
	for i := range groups {
		g := &groups[i]
		name := names[g.ClusterID]
		list = append(list, gauge(groupStatus, 1, name, g.Name, string(g.Status)), gauge(groupDesired, float64(g.DesiredSize), name, g.Name),
			gauge(groupMax, float64(g.MaxSize), name, g.Name), gauge(groupReady, ready[g.ID], name, g.Name))
	}
	return list, nil
}

func truth(is bool) float64 {
	if is {
		return 1
	}
	return 0
}
