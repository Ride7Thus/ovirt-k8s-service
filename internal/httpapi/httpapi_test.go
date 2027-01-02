package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/metrics"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/neighbours"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const id = "0000000a-000a-000a-000a-000000000398" // as the engine makes them, not RFC 4122

// errUnused is of the operations a test does not call.
var errUnused = &Error{Status: http.StatusNotImplemented, Detail: "Not for this test"}

// server keeps the requests that reach the handlers.
type server struct {
	handlers
	cluster *openapi.ClusterCreate
	events  openapi.ListEventsParams
}

func (s *server) CreateCluster(_ context.Context, r openapi.CreateClusterRequestObject) (openapi.CreateClusterResponseObject, error) {
	s.cluster = r.Body
	return nil, errUnused
}

func (s *server) CreateKubeconfig(context.Context, openapi.CreateKubeconfigRequestObject) (openapi.CreateKubeconfigResponseObject, error) {
	return nil, errUnused
}

func (s *server) BootstrapNode(context.Context, openapi.BootstrapNodeRequestObject) (openapi.BootstrapNodeResponseObject, error) {
	return nil, errUnused
}

func (s *server) ReportNode(context.Context, openapi.ReportNodeRequestObject) (openapi.ReportNodeResponseObject, error) {
	return nil, errUnused
}

func (s *server) UpdateCluster(context.Context, openapi.UpdateClusterRequestObject) (openapi.UpdateClusterResponseObject, error) {
	return nil, errUnused
}

func (s *server) CreateKubernetesVersion(context.Context, openapi.CreateKubernetesVersionRequestObject) (openapi.CreateKubernetesVersionResponseObject, error) {
	return nil, errUnused
}

func (s *server) PutKubernetesVersionImage(context.Context, openapi.PutKubernetesVersionImageRequestObject) (openapi.PutKubernetesVersionImageResponseObject, error) {
	return nil, errUnused
}

func (s *server) UpdateKubernetesVersion(context.Context, openapi.UpdateKubernetesVersionRequestObject) (openapi.UpdateKubernetesVersionResponseObject, error) {
	return nil, errUnused
}

func (s *server) CreateNodeGroup(context.Context, openapi.CreateNodeGroupRequestObject) (openapi.CreateNodeGroupResponseObject, error) {
	return nil, errUnused
}

func (s *server) UpdateNodeGroup(context.Context, openapi.UpdateNodeGroupRequestObject) (openapi.UpdateNodeGroupResponseObject, error) {
	return nil, errUnused
}

func (s *server) CreateToken(context.Context, openapi.CreateTokenRequestObject) (openapi.CreateTokenResponseObject, error) {
	return nil, errUnused
}

func (s *server) DeleteNodeGroup(context.Context, openapi.DeleteNodeGroupRequestObject) (openapi.DeleteNodeGroupResponseObject, error) {
	return nil, errUnused
}

func (s *server) ReceiveAutoscalingMessage(context.Context, openapi.ReceiveAutoscalingMessageRequestObject) (openapi.ReceiveAutoscalingMessageResponseObject, error) {
	return nil, errUnused
}

func (s *server) ListEvents(_ context.Context, r openapi.ListEventsRequestObject) (openapi.ListEventsResponseObject, error) {
	s.events = r.Params
	return openapi.ListEvents200JSONResponse{}, nil
}

func (s *server) ListAllEvents(context.Context, openapi.ListAllEventsRequestObject) (openapi.ListAllEventsResponseObject, error) {
	return nil, errUnused
}

// open lets everybody in.
func open() map[string]Authenticator {
	pass := func(r *http.Request) (*http.Request, error) { return r, nil }
	return map[string]Authenticator{"userToken": pass, "instanceToken": pass, "webhookSignature": pass, "volumeToken": pass}
}

// asUser lets everybody in as an administrator.
func asUser() map[string]Authenticator {
	return map[string]Authenticator{"userToken": func(r *http.Request) (*http.Request, error) {
		return r.WithContext(WithUser(r.Context(), "admin@internal")), nil
	}}
}

// info are handlers that can answer /v1/info.
func info(active bool, err error) handlers {
	return handlers{Options: Options{
		Logger:           logging.Discard(),
		ControllerActive: func(context.Context) (bool, error) { return active, err },
		Neighbours:       stub{},
	}}
}

// stub is a neighbour nobody has configured, which does not matter to the test.
type stub struct{}

func (stub) Dependencies() []openapi.Dependency {
	message := "not configured"
	return []openapi.Dependency{{Name: "engine", State: "Unavailable", Message: &message}}
}

func (stub) Ready() error { return nil }

func (stub) CheckCluster(context.Context, *store.Cluster) error { return nil }

func (stub) CheckNodeGroup(context.Context, *store.Cluster, *store.NodeGroup) error { return nil }

func (stub) CheckTemplate(context.Context, uuid.UUID) error { return nil }

func (stub) CheckDisk(context.Context, string, uuid.UUID, int32) error { return nil }

func (stub) CheckRoom(context.Context, neighbours.MachineFields, int32, int32, int32) error {
	return nil
}

func newTest(t *testing.T, logs io.Writer, authenticators map[string]Authenticator, s openapi.StrictServerInterface) http.Handler {
	t.Helper()
	logger, err := logging.New(logs, "debug")
	if err != nil {
		t.Fatal(err)
	}
	handler, err := newHandler(Options{
		Logger: logger, Started: time.Unix(1700000000, 0), Authenticators: authenticators,
		Metrics: metrics.Handler(nil, time.Unix(1700000000, 0), secret.Text{}, logger),
	}, s)
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func call(t *testing.T, handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Auth-Token", "hidden")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestPaths(t *testing.T) {
	var logs bytes.Buffer
	handler := newTest(t, &logs, nil, info(true, nil))
	for _, c := range []struct {
		path   string
		status int
		body   string
	}{
		{"/healthz", http.StatusOK, `"status":"ok"`},
		{"/v1/info", http.StatusOK, `"version":"0.0.0"`},
		{"/metrics", http.StatusOK, "ovirt_k8s_service_start_time_seconds 1.7e+09"},
		{"/v1/nothing?token=hidden", http.StatusNotFound, `"detail"`},
	} {
		answer := call(t, handler, http.MethodGet, c.path, "")
		if answer.Code != c.status || !strings.Contains(answer.Body.String(), c.body) {
			t.Errorf("%s: %d %s", c.path, answer.Code, answer.Body)
		}
	}
	if !strings.Contains(logs.String(), `"path":"/v1/nothing"`) || strings.Contains(logs.String(), "hidden") {
		t.Errorf("log: %s", logs.String())
	}
}

// Without an authenticator nothing but the information is open, whatever the request looks like.
// What the VMs of the clusters may ask is not for the others, and the other way round.
func TestSplit(t *testing.T) {
	all := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	public, clusters := Split(all, logging.Discard())
	for path, inside := range map[string]bool{
		"/node/v1/bootstrap": true, "/csi/v1/clusters/1/volumes": true, "/v1/clusters": false, "/metrics": false, "/hooks/v1/lifecycle": false, "/": false,
		"/nodes": false,
	} {
		for i, handler := range []http.Handler{public, clusters} {
			want := inside == (i == 1)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
			if got := w.Code == http.StatusTeapot; got != want || !want && w.Code != http.StatusNotFound {
				t.Errorf("%s: %d", path, w.Code)
			}
		}
	}
}

func TestClosedWithoutAuthorization(t *testing.T) {
	handler := newTest(t, io.Discard, nil, info(true, nil))
	all, err := operations()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range all {
		name := op.route.Operation.OperationID
		want := http.StatusServiceUnavailable
		switch name {
		case "getInfo":
			want = http.StatusOK
		case "createToken": // open by the contract
			want = http.StatusUnprocessableEntity
		}
		if answer := call(t, handler, op.route.Method, op.route.Path, "{"); answer.Code != want {
			t.Errorf("%s: %d, want %d", name, answer.Code, want)
		}
	}
}

func TestAuthenticator(t *testing.T) {
	type key struct{}
	authenticators := map[string]Authenticator{"userToken": func(r *http.Request) (*http.Request, error) {
		if r.Header.Get("X-Auth-Token") != "hidden" {
			return nil, &Error{Status: http.StatusUnauthorized, Detail: "no"}
		}
		return r.WithContext(context.WithValue(r.Context(), key{}, "admin")), nil
	}}
	var user any
	s := &userServer{see: func(ctx context.Context) { user = ctx.Value(key{}) }}
	handler := newTest(t, io.Discard, authenticators, s)
	if answer := call(t, handler, http.MethodGet, "/v1/clusters", ""); answer.Code != http.StatusOK || user != "admin" {
		t.Errorf("%d, user %v", answer.Code, user)
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/clusters", strings.NewReader("{"))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("refused: %d", recorder.Code)
	}
}

type userServer struct {
	handlers
	see func(context.Context)
}

func (s *userServer) ListClusters(ctx context.Context, _ openapi.ListClustersRequestObject) (openapi.ListClustersResponseObject, error) {
	s.see(ctx)
	return openapi.ListClusters200JSONResponse{}, nil
}

func TestInfoMatchesContract(t *testing.T) {
	answer := call(t, newTest(t, io.Discard, nil, info(true, nil)), http.MethodGet, "/v1/info", "")
	all, err := operations()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range all {
		if op.route.Operation.OperationID != "getInfo" {
			continue
		}
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/info", nil)
		if err := openapi3filter.ValidateResponse(t.Context(), &openapi3filter.ResponseValidationInput{
			RequestValidationInput: &openapi3filter.RequestValidationInput{Request: request, Route: &op.route},
			Status:                 answer.Code, Header: answer.Header(), Body: io.NopCloser(answer.Body),
			Options: &openapi3filter.Options{IncludeResponseStatus: true},
		}); err != nil {
			t.Error(err)
		}
		return
	}
	t.Error("no getInfo")
}

func TestInfoTellsTheController(t *testing.T) {
	for _, c := range []struct {
		active bool
		err    error
	}{{true, nil}, {false, nil}, {false, errors.New("no database")}} {
		answer := call(t, newTest(t, io.Discard, nil, info(c.active, c.err)), http.MethodGet, "/v1/info", "")
		if want := fmt.Sprintf(`"healthy":%t`, c.active); answer.Code != http.StatusOK || !strings.Contains(answer.Body.String(), want) {
			t.Errorf("%v: %d %s", c, answer.Code, answer.Body)
		}
	}
}

// An autoscaling that is too old drains nodes itself, in a cluster that may be somebody else's.
func TestNoClusterWithOldAutoscaling(t *testing.T) {
	engine, provider := fake.NewEngine(t), fake.NewOVN(t)
	scaling := fake.NewAutoscaling(t, engine, provider)
	services, err := neighbours.New(&config.Config{
		Engine:      config.Engine{URL: engine.URL, Username: fake.Username, Password: fake.Password},
		Autoscaling: config.Autoscaling{URL: scaling.URL, Profile: scaling.Profile},
		API:         config.API{PublicCAFile: fake.CAFile(t)},
		ProviderOVN: config.ProviderOVN{KeystoneURL: provider.Keystone()},
	}, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	h := info(true, nil)
	h.Neighbours = services
	handler := newTest(t, io.Discard, asUser(), h)
	scaling.SetVersion("2.0.0")
	answer := call(t, handler, http.MethodPost, "/v1/clusters", minimalCluster)
	if answer.Code != http.StatusBadGateway ||
		!strings.Contains(answer.Body.String(), "ovirt-autoscaling 2.0.0 is too old: 2.3.0 or later is needed") {
		t.Errorf("%d %s", answer.Code, answer.Body)
	}
}

const minimalCluster = `{"name":"prod","kubernetes_version":"1.37","network":{"vnic_profile_id":"` + id +
	`","subnet_id":"` + id + `","external_network_id":"` + id + `"}}`

func TestDefaults(t *testing.T) {
	s := &server{}
	handler := newTest(t, io.Discard, open(), s)
	// twice: a default must not remember the request before
	for range 2 {
		if answer := call(t, handler, http.MethodPost, "/v1/clusters", minimalCluster); answer.Code != http.StatusNotImplemented {
			t.Fatalf("%d %s", answer.Code, answer.Body)
		}
		c := s.cluster
		if c.ControlPlane != (openapi.ControlPlaneCreate{Replicas: 1, CPU: 2, MemoryGb: 4, DiskSizeGb: 40}) ||
			c.Network.PodCidr != "10.244.0.0/16" || c.Network.ServiceCidr != "10.96.0.0/12" ||
			c.Network.VipSubnetID != nil || c.DeletionProtection {
			t.Errorf("%+v", c)
		}
	}
	partial := strings.Replace(minimalCluster, `"network"`, `"control_plane":{"cpu":8},"network"`, 1)
	call(t, handler, http.MethodPost, "/v1/clusters", partial)
	if s.cluster.ControlPlane != (openapi.ControlPlaneCreate{Replicas: 1, CPU: 8, MemoryGb: 4, DiskSizeGb: 40}) {
		t.Errorf("%+v", s.cluster.ControlPlane)
	}

	answer := call(t, handler, http.MethodGet, "/v1/clusters/"+id+"/events", "")
	if answer.Code != http.StatusOK || s.events.Limit == nil || *s.events.Limit != 100 {
		t.Errorf("%d, limit %v", answer.Code, s.events.Limit)
	}
	if answer.Header().Get("Cache-Control") != "no-store" {
		t.Error("the answer may be cached")
	}
}

// Every rule of 422 through HTTP. A case changes one value of a valid request (set, by its path
// in the body; nil removes it) and expects an error of exactly that field.
func TestInvalid(t *testing.T) {
	const (
		clusters   = "POST /v1/clusters"
		cluster    = "PATCH /v1/clusters/" + id
		versions   = "POST /v1/kubernetes-versions"
		version    = "PATCH /v1/kubernetes-versions/1.37"
		image      = "PUT /v1/kubernetes-versions/1.37/images/debian-13"
		groups     = "POST /v1/clusters/" + id + "/node-groups"
		group      = "PATCH /v1/node-groups/" + id
		kubeconfig = "POST /v1/clusters/" + id + "/kubeconfig"
		tokens     = "POST /v1/tokens"
		bootstrap  = "POST /node/v1/bootstrap"
		report     = "POST /node/v1/report"
		hook       = "POST /hooks/v1/autoscaling"
	)
	key := strings.Repeat("k", 43)
	valid := map[string]string{
		clusters: `{"name":"prod","kubernetes_version":"1.37","os":"debian-13","control_plane":{"replicas":1,"cpu":2,"memory_gb":2,"disk_size_gb":40},
			"network":{"vnic_profile_id":"` + id + `","subnet_id":"` + id + `","vip_subnet_id":null,"external_network_id":"` + id + `",
			"pod_cidr":"10.244.0.0/16","service_cidr":"10.96.0.0/12"},"ovirt_cluster_id":null,"ssh_authorized_keys":["` + publicKey + `"],
			"deletion_protection":true,"tags":{"team":"web"}}`,
		cluster:  `{"ssh_authorized_keys":[],"deletion_protection":false,"tags":{}}`,
		versions: `{"version":"1.37","os":"ubuntu-24.04","patch":"1.37.5","template_id":"` + id + `","status":"available"}`,
		version:  `{"default_os":"debian-13","status":"deprecated"}`,
		image:    `{"patch":"1.37.6","template_id":"` + id + `"}`,
		groups: `{"name":"default","scaling":{"min_size":1,"desired_size":2,"max_size":5},"cpu":4,"memory_gb":8,"disk_size_gb":60,
			"labels":{"pool":"default","node.kubernetes.io/pool":"a","topology.kubernetes.io/zone":"z","example.com/empty":""},
			"taints":[{"key":"dedicated","value":"db","effect":"NoSchedule"},{"key":"dedicated","effect":"NoExecute"}],
			"ovirt_cluster_id":null,"vnic_profile_id":null}`,
		group:      `{"scaling":{"desired_size":3},"cpu":4,"memory_gb":8,"disk_size_gb":60,"labels":{},"taints":[]}`,
		kubeconfig: `{"ttl_hours":168}`,
		tokens:     `{"username":"admin@internal","password":"p"}`,
		bootstrap:  `{"vm_id":"` + id + `","bootstrap_key":"` + key + `"}`,
		report:     `{"vm_id":"` + id + `","bootstrap_key":"` + key + `","state":"Running","step":"kubeadm","message":"m"}`,
		hook:       `{"Event":"autoscaling:TEST_NOTIFICATION","Service":"oVirt Autoscaling"}`,
	}
	handler := newTest(t, io.Discard, open(), &server{handlers: info(true, nil)})
	send := func(t *testing.T, target, body string) *httptest.ResponseRecorder {
		method, path, _ := strings.Cut(target, " ")
		return call(t, handler, method, path, body)
	}
	for target, body := range valid {
		if answer := send(t, target, body); answer.Code != http.StatusNotImplemented {
			t.Errorf("%s: the valid request: %d %s", target, answer.Code, answer.Body)
		}
	}

	type taint = map[string]any
	for _, c := range []struct {
		target, set string
		value       any
		field       string // when not the same as set
		message     string
	}{
		{clusters, "name", nil, "", "is required"},
		{clusters, "name", 5, "", "must be a string"},
		{clusters, "name", "", "", "must be up to 40"},
		{clusters, "name", "Prod", "", "must be up to 40"},
		{clusters, "name", "-prod", "", "must be up to 40"},
		{clusters, "name", "prod\n", "", "must be up to 40"},
		{clusters, "name", strings.Repeat("a", 41), "", "must be up to 40"},
		{clusters, "kubernetes_version", nil, "", "is required"},
		{clusters, "kubernetes_version", "1.37.5", "", "must be a minor version"},
		{clusters, "control_plane.replicas", 2, "", "must be one of: 1, 3, 5"},
		{clusters, "control_plane.replicas", 5, "", "supports 1, 3"},
		{clusters, "control_plane.cpu", 1, "", "must be at least 2"},
		{clusters, "control_plane.cpu", 2.5, "", "must be an integer"},
		{clusters, "control_plane.cpu", 1e10, "", "is out of range"},
		{clusters, "control_plane.memory_gb", 1, "", "must be at least 2"},
		{clusters, "control_plane.disk_size_gb", 0, "", "must be at least 1"},
		{clusters, "network", nil, "", "is required"},
		{clusters, "network.vnic_profile_id", nil, "", "is required"},
		{clusters, "network.vnic_profile_id", "x", "", "must be a UUID"},
		{clusters, "network.subnet_id", nil, "", "is required"},
		{clusters, "network.subnet_id", "", "", "must be a UUID"},
		{clusters, "network.vip_subnet_id", "x", "", "must be a UUID"},
		{clusters, "network.external_network_id", nil, "", "is required"},
		{clusters, "network.external_network_id", "x", "", "must be a UUID"},
		{clusters, "network.pod_cidr", "10.244.0.0", "", "must be an IPv4 network"},
		{clusters, "network.pod_cidr", "fd00::/56", "", "must be an IPv4 network"},
		{clusters, "network.pod_cidr", "10.244.0.1/16", "", "10.244.0.0/16"},
		{clusters, "network.pod_cidr", "10.244.0.0/25", "", "/8 to /24"},
		{clusters, "network.pod_cidr", "10.96.0.0/16", "network.service_cidr", "must not overlap"},
		{clusters, "network.service_cidr", "10.0.0.0/11", "", "/12 to /28"},
		{clusters, "network.service_cidr", "10.96.0.0/29", "", "/12 to /28"},
		{clusters, "network.gateway", "10.0.0.1", "", "there is no such field"},
		{clusters, "ovirt_cluster_id", "x", "", "must be a UUID"},
		{clusters, "ssh_authorized_keys", "x", "", "must be an array"},
		{clusters, "ssh_authorized_keys", []string{publicKey, "ssh-ed25519 AAAA"}, "ssh_authorized_keys.1", "must be a public key"},
		{clusters, "ssh_authorized_keys", []string{publicKey + "\n" + publicKey}, "ssh_authorized_keys.0", "must be one line"},
		{clusters, "ssh_authorized_keys", []string{"-----BEGIN OPENSSH PRIVATE KEY-----\nhidden"}, "ssh_authorized_keys.0", "is a private key"},
		{clusters, "deletion_protection", "yes", "", "must be a boolean"},
		{clusters, "tags", map[string]any{"team": 1}, "tags.team", "must be a string"},
		{clusters, "tags", map[string]any{"team": strings.Repeat("a", 257)}, "tags.team", "at most 256"},
		{clusters, "tags", map[string]any{"": "a"}, "tags.", "1 to 128"},
		{clusters, "tags", map[string]any{"ovks:cluster-id": "a"}, "tags.ovks:cluster-id", "reserved"},
		{clusters, "id", id, "", "there is no such field"},

		{cluster, "name", "other", "", "cannot be set"},
		{cluster, "control_plane", map[string]any{"replicas": 3}, "", "cannot be set"},
		{cluster, "ssh_authorized_keys", []string{"x"}, "ssh_authorized_keys.0", "must be a public key"},
		{cluster, "tags", map[string]any{"ovks:x": "a"}, "tags.ovks:x", "reserved"},
		{cluster, "deletion_protection", "no", "", "must be a boolean"},

		{versions, "version", "1.x", "", "must be a minor version"},
		{versions, "patch", "1.37", "", "must be a release"},
		{versions, "patch", "1.36.5", "", "must be a release of 1.37"},
		{versions, "template_id", nil, "", "is required"},
		{versions, "status", "new", "", "must be one of"},
		{versions, "os", nil, "", "is required"},
		{versions, "os", "Debian 13", "", "must be an operating system"},
		{version, "default_os", "debian-", "", "must be an operating system"},
		{image, "patch", "1.38.0", "", "must be a release of 1.37"},
		{image, "template_id", nil, "", "is required"},
		{cluster, "os", "debian-13", "", "cannot be set"},
		{version, "version", "1.38", "", "cannot be set"},
		{version, "status", "new", "", "must be one of"},

		{groups, "name", "a_b", "", "must be up to 40"},
		{groups, "scaling", nil, "", "is required"},
		{groups, "scaling.min_size", -1, "", "must be at least 0"},
		{groups, "scaling.min_size", nil, "", "is required"},
		{groups, "scaling.desired_size", 0, "", "less than min_size"},
		{groups, "scaling.desired_size", 6, "", "more than max_size"},
		{groups, "scaling.max_size", 0, "", "must be at least 1"},
		{groups, "scaling", map[string]any{"min_size": 3, "desired_size": 3, "max_size": 4, "x": 1}, "scaling.x", "no such field"},
		{groups, "cpu", 0, "", "must be at least 1"},
		{groups, "memory_gb", nil, "", "is required"},
		{groups, "disk_size_gb", 0, "", "must be at least 1"},
		{groups, "labels", map[string]any{"a b": "x"}, "labels.a b", "the key must be"},
		{groups, "labels", map[string]any{"Example.com/x": "x"}, "labels.Example.com/x", "the key must be"},
		{groups, "labels", map[string]any{"a/b/c": "x"}, "labels.a/b/c", "the key must be"},
		{groups, "labels", map[string]any{strings.Repeat("a", 64): "x"}, "labels." + strings.Repeat("a", 64), "the key must be"},
		{groups, "labels", map[string]any{"pool": "a b"}, "labels.pool", "must be up to 63"},
		{groups, "labels", map[string]any{"node-role.kubernetes.io/x": ""}, "labels.node-role.kubernetes.io/x", "reserved"},
		{groups, "labels", map[string]any{"k8s.io/x": ""}, "labels.k8s.io/x", "reserved"},
		{groups, "taints", []taint{{"key": "a", "effect": "Never"}}, "taints.0.effect", "must be one of"},
		{groups, "taints", []taint{{"key": "a b", "effect": "NoExecute"}}, "taints.0.key", "the key must be"},
		{groups, "taints", []taint{{"key": "a", "value": "-", "effect": "NoExecute"}}, "taints.0.value", "must be up to 63"},
		{groups, "taints", []taint{{"key": "a", "effect": "NoExecute"}, {"key": "a", "value": "b", "effect": "NoExecute"}}, "taints.1.key", "another taint"},
		{groups, "vnic_profile_id", "x", "", "must be a UUID"},
		{groups, "ovirt_cluster_id", "x", "", "must be a UUID"},

		{group, "name", "other", "", "cannot be set"},
		{group, "scaling", map[string]any{"min_size": 4, "max_size": 3}, "scaling.max_size", "less than min_size"},
		{group, "scaling", map[string]any{"desired_size": 4, "max_size": 3}, "scaling.desired_size", "more than max_size"},
		{group, "cpu", 0, "", "must be at least 1"},
		{group, "labels", map[string]any{"kubernetes.io/x": ""}, "labels.kubernetes.io/x", "reserved"},
		{group, "taints", []taint{{"key": "/a", "effect": "NoExecute"}}, "taints.0.key", "the key must be"},

		{kubeconfig, "ttl_hours", 0, "", "must be at least 1"},
		{kubeconfig, "ttl_hours", 169, "", "must be at most 168"},
		{tokens, "username", "", "", "must not be empty"},
		{tokens, "password", nil, "", "is required"},
		{bootstrap, "vm_id", "x", "", "must be a UUID"},
		{bootstrap, "bootstrap_key", "hidden", "", "must be 32 to 128"},
		{report, "state", "Ready", "", "must be one of"},
		{report, "message", strings.Repeat("a", 4097), "", "at most 4096"},
		{hook, "EC2InstanceId", "x", "", "must be a UUID"},
	} {
		t.Run(c.target+" "+c.set+" "+c.message, func(t *testing.T) {
			answer := send(t, c.target, change(t, valid[c.target], c.set, c.value))
			field := c.field
			if field == "" {
				field = c.set
			}
			expect(t, answer, field, c.message)
		})
	}

	for _, c := range []struct{ target, body, field, message string }{
		{clusters, "", "", "needs a JSON body"},
		{clusters, `{"name": "hidden`, "", "not valid JSON"},
		{clusters, `[]`, "", "must be an object"},
		{"GET /v1/clusters/hidden", "", "cluster_id", "must be a UUID"},
		{"GET /v1/kubernetes-versions/latest", "", "version", "must be a minor version"},
		{"GET /v1/clusters/" + id + "/events?limit=0", "", "limit", "must be at least 1"},
		{"GET /v1/clusters/" + id + "/events?limit=1001", "", "limit", "must be at most 1000"},
		{"GET /v1/clusters/" + id + "/events?limit=hidden", "", "limit", "must be an integer"},
		{"DELETE /v1/node-groups/" + id + "?force=hidden", "", "force", "must be a boolean"},
	} {
		t.Run(c.target+" "+c.message, func(t *testing.T) { expect(t, send(t, c.target, c.body), c.field, c.message) })
	}
}

func expect(t *testing.T, answer *httptest.ResponseRecorder, field, message string) {
	t.Helper()
	body := answer.Body.String()
	var got openapi.Error
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	if answer.Code != http.StatusUnprocessableEntity || got.Errors == nil || len(*got.Errors) != 1 {
		t.Fatalf("%d %s", answer.Code, body)
	}
	if e := (*got.Errors)[0]; e.Field != field || !strings.Contains(e.Message, message) || !strings.Contains(got.Detail, e.Message) {
		t.Errorf("want %q %q: %s", field, message, body)
	}
	if strings.Contains(body, "hidden") {
		t.Errorf("the answer repeats the value: %s", body)
	}
}

// change sets a value of a JSON object by its path, or removes it.
func change(t *testing.T, body, path string, value any) string {
	t.Helper()
	var root map[string]any
	if err := json.Unmarshal([]byte(body), &root); err != nil {
		t.Fatal(err)
	}
	object, keys := root, strings.Split(path, ".")
	for _, k := range keys[:len(keys)-1] {
		object = object[k].(map[string]any)
	}
	if last := keys[len(keys)-1]; value == nil {
		delete(object, last)
	} else {
		object[last] = value
	}
	changed, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return string(changed)
}

func TestAllErrorsAtOnce(t *testing.T) {
	handler := newTest(t, io.Discard, open(), info(true, nil))
	answer := call(t, handler, http.MethodPost, "/v1/clusters", `{"name":"X","network":{"subnet_id":"x"}}`)
	for _, field := range []string{"name", "kubernetes_version", "network.subnet_id", "network.vnic_profile_id", "network.external_network_id"} {
		if !strings.Contains(answer.Body.String(), `"field":"`+field+`"`) {
			t.Errorf("no %s: %s", field, answer.Body)
		}
	}
}

func TestBodyLimitAndType(t *testing.T) {
	handler := newTest(t, io.Discard, open(), info(true, nil))
	if answer := call(t, handler, http.MethodPost, "/v1/clusters", strings.Repeat(" ", maxBody+1)); answer.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("%d %s", answer.Code, answer.Body)
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/clusters", strings.NewReader(minimalCluster))
	request.Header.Set("Content-Type", "text/plain")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	expect(t, recorder, "", "Content-Type")
}

// A public key made for this test; its private key was not kept.
const publicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f test"

// The volumes leave turns at the engine to everybody else.
func TestVolumesWait(t *testing.T) {
	var (
		mu   sync.Mutex
		now  atomic.Int32
		most int32
	)
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		n := now.Add(1)
		defer now.Add(-1)
		mu.Lock()
		most = max(most, n)
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	})
	all, err := operations()
	if err != nil {
		t.Fatal(err)
	}
	a := &api{Options: Options{Logger: logging.Discard()}, volumes: make(chan struct{}, parallelVolumes)}
	for _, op := range all {
		if op.route.Operation.OperationID != "getVolume" {
			continue
		}
		op.security = nil
		guarded := a.guard(op, next)
		ask := func(ctx context.Context) int {
			path := strings.NewReplacer("{cluster_id}", uuid.NewString(), "{volume_id}", uuid.NewString()).Replace(op.route.Path)
			w := httptest.NewRecorder()
			mux := http.NewServeMux()
			mux.Handle(op.route.Method+" "+op.route.Path, guarded)
			mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, op.route.Method, path, nil))
			return w.Code
		}
		var wait sync.WaitGroup
		for range 30 {
			wait.Go(func() {
				if status := ask(t.Context()); status != http.StatusOK {
					t.Errorf("%d", status)
				}
			})
		}
		wait.Wait()
		if n := most; n != parallelVolumes {
			t.Errorf("%d at once", n)
		}
		for range parallelVolumes {
			a.volumes <- struct{}{}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if status := ask(ctx); status != http.StatusServiceUnavailable {
			t.Errorf("no turn: %d", status)
		}
		return
	}
	t.Fatal("the contract has no getVolume")
}

// It is not a fault of this service, and passes.
func TestNoDatabase(t *testing.T) {
	_, err := pgconn.Connect(t.Context(), "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	a := &api{Options: Options{Logger: logging.Discard()}}
	for name, c := range map[string]struct {
		err  error
		want int
	}{
		"not reachable": {fmt.Errorf("the clusters: %w", err), http.StatusServiceUnavailable},
		"stopped":       {&pgconn.PgError{Code: "57P01"}, http.StatusServiceUnavailable},
		"a wrong query": {&pgconn.PgError{Code: "42601"}, http.StatusInternalServerError},
	} {
		w := httptest.NewRecorder()
		a.writeError(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/clusters", nil), c.err)
		if w.Code != c.want {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}
