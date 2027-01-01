package metrics_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/metrics"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

type rows struct {
	cluster store.Cluster
	groups  []store.NodeGroup
	nodes   []store.Node
	totals  map[uuid.UUID]store.StorageTotal
	err     error
}

func (r *rows) ControllerActive(context.Context) (bool, error) { return true, nil }
func (r *rows) Clusters(context.Context) ([]store.Cluster, error) {
	return []store.Cluster{r.cluster}, nil
}

func (r *rows) NodeGroups(context.Context, ...uuid.UUID) ([]store.NodeGroup, error) {
	return r.groups, nil
}
func (r *rows) Nodes(context.Context, ...uuid.UUID) ([]store.Node, error) { return r.nodes, nil }
func (r *rows) StorageTotals(context.Context) (map[uuid.UUID]store.StorageTotal, error) {
	return r.totals, r.err
}

func ask(t *testing.T, handler http.Handler, token string) (int, string) {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil)
	if token != "" {
		request.Header.Set("Authorization", token)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.String()
}

func TestMetrics(t *testing.T) {
	cluster, group, at := uuid.New(), uuid.New(), time.Unix(1700000000, 0)
	r := &rows{
		cluster: store.Cluster{
			ID: cluster, Name: "prod", KubernetesVersion: "1.37", PlatformVersion: new("1.37.4"), OS: "rocky-9",
			Status: openapi.ClusterStatusUPDATING, UpdatingSince: &at, Issues: make([]openapi.HealthIssue, 2),
		},
		groups: []store.NodeGroup{{ID: group, ClusterID: cluster, Name: "db", DesiredSize: 3, MaxSize: 5, Status: openapi.NodeGroupStatusACTIVE}},
		nodes: []store.Node{
			{ClusterID: cluster, KubernetesReady: true}, {ClusterID: cluster, NodeGroupID: &group, KubernetesReady: true},
			{ClusterID: cluster, NodeGroupID: &group},
		},
		totals: map[uuid.UUID]store.StorageTotal{cluster: {Volumes: 2, VolumeBytes: 3 << 30, LastBackup: &at}},
	}
	handler := metrics.Handler(r, at, secret.Text{}, logging.Discard())
	metrics.Request("engine", http.StatusOK, time.Second)
	metrics.Request("engine", http.StatusNotFound, time.Second)
	metrics.Request("engine", http.StatusBadGateway, time.Second)
	metrics.Request("engine", 0, time.Second)
	metrics.Pass(time.Second, errors.New("x"))
	metrics.Answer("BREW", http.StatusNotFound, time.Second)
	_, text := ask(t, handler, "")
	for _, line := range []string{
		`database_up 1`, `controller_active 1`, `start_time_seconds 1.7e+09`,
		`cluster_info{cluster="prod",id="` + cluster.String() + `",os="rocky-9",version="1.37.4"} 1`,
		`cluster_status{cluster="prod",status="UPDATING"} 1`, `cluster_health_issues{cluster="prod"} 2`,
		`cluster_updating_since_timestamp_seconds{cluster="prod"} 1.7e+09`, `control_plane_nodes_ready{cluster="prod"} 1`,
		`node_group_status{cluster="prod",node_group="db",status="ACTIVE"} 1`, `node_group_nodes_desired{cluster="prod",node_group="db"} 3`,
		`node_group_nodes_max{cluster="prod",node_group="db"} 5`, `node_group_nodes_ready{cluster="prod",node_group="db"} 1`,
		`cluster_last_backup_timestamp_seconds{cluster="prod"} 1.7e+09`, `cluster_volumes{cluster="prod"} 2`,
		`cluster_volumes_bytes{cluster="prod"} 3.221225472e+09`,
		`request_duration_seconds_count{service="engine"} 4`, `request_errors_total{reason="502",service="engine"} 1`,
		`request_errors_total{reason="unanswered",service="engine"} 1`, `pass_errors_total 1`,
		`api_request_duration_seconds_count{code="404",method="other"} 1`,
	} {
		if !strings.Contains(text, "\novirt_k8s_service_"+line+"\n") {
			t.Errorf("no %s", line)
		}
	}
	if strings.Contains(text, `reason="404"`) {
		t.Error("404 is no error")
	}

	r.err = errors.New("the database is away")
	if status, text := ask(t, handler, ""); status != http.StatusOK || !strings.Contains(text, "database_up 0\n") || strings.Contains(text, "prod") {
		t.Errorf("%d %s", status, text)
	}
}

func TestToken(t *testing.T) {
	handler := metrics.Handler(nil, time.Now(), secret.New("right"), logging.Discard())
	for token, want := range map[string]int{"": 401, "right": 401, "Bearer wrong": 401, "Bearer ": 401, "Bearer right": 200} {
		if status, _ := ask(t, handler, token); status != want {
			t.Errorf("%q: %d", token, status)
		}
	}
}
