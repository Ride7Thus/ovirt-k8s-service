package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/config"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/neighbours"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store/storetest"
)

// service is the API with a database and the neighbours. Every answer has to match the contract.
type service struct {
	http.Handler
	db     *storetest.DB
	engine *fake.Engine
	ovn    *fake.OVN
}

func startService(t *testing.T) *service {
	t.Helper()
	s := &service{db: storetest.New(t), engine: fake.NewEngine(t), ovn: fake.NewOVN(t)}
	scaling := fake.NewAutoscaling(t, s.engine, s.ovn)
	services, err := neighbours.New(&config.Config{
		API:         config.API{PublicCAFile: fake.CAFile(t)},
		Engine:      config.Engine{URL: s.engine.URL, Username: fake.Username, Password: fake.Password},
		Autoscaling: config.Autoscaling{URL: scaling.URL, Profile: scaling.Profile},
		ProviderOVN: config.ProviderOVN{KeystoneURL: s.ovn.Keystone()},
	}, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	s.Handler, err = New(Options{Logger: logging.Discard(), Clusters: s.db.Store, Neighbours: services, Backups: noFiles{s.db.Store}, Authenticators: asUser()})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// send expects a status, checks the answer by the contract and returns it.
func (s *service) send(t *testing.T, status int, method, path, body string) string {
	t.Helper()
	answer := call(t, s, method, path, body)
	if answer.Code != status {
		t.Fatalf("%s %s: %d, not %d: %s", method, path, answer.Code, status, answer.Body)
	}
	all, err := operations()
	if err != nil {
		t.Fatal(err)
	}
	text := answer.Body.String()
	mux, found := http.NewServeMux(), false
	for _, op := range all {
		mux.HandleFunc(op.route.Method+" "+op.route.Path, func(_ http.ResponseWriter, r *http.Request) {
			found = true
			if err := openapi3filter.ValidateResponse(r.Context(), &openapi3filter.ResponseValidationInput{
				RequestValidationInput: &openapi3filter.RequestValidationInput{Request: r, Route: &op.route},
				Status:                 answer.Code, Header: answer.Header(), Body: io.NopCloser(strings.NewReader(text)),
				Options: &openapi3filter.Options{IncludeResponseStatus: true},
			}); err != nil {
				t.Errorf("%s %s: %v", method, path, err)
			}
		})
	}
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), method, path, nil))
	if !found {
		t.Errorf("%s %s is not in the contract", method, path)
	}
	return text
}

func contains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("no %s in %s", part, text)
		}
	}
}

const (
	get, post, put, patch, remove = http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete
	versions, clustersPath        = "/v1/kubernetes-versions", "/v1/clusters"
)

func TestVersions(t *testing.T) {
	t.Parallel()
	s := startService(t)
	template, other := s.engine.AddTemplate("ovks-1.37"), s.engine.AddTemplate("ovks-1.37-new")
	if got := s.send(t, 200, get, versions, ""); strings.TrimSpace(got) != "[]" {
		t.Error(got)
	}
	body := func(version, template string) string {
		return `{"version":"` + version + `","os":"rocky-9","patch":"` + version + `.4","template_id":"` + template + `"}`
	}
	contains(t, s.send(t, 422, post, versions, body("1.37", uuid.NewString())), `"field":"template_id"`, "does not exist")
	contains(t, s.send(t, 201, post, versions, body("1.37", template)), `"status":"available"`)
	contains(t, s.send(t, 409, post, versions, body("1.37", template)), "in the catalog already")
	contains(t, s.send(t, 422, post, versions, body("1.99", template)), `"field":"version"`, "does not support Kubernetes 1.99, only 1.36, 1.37")
	// from a service that had it
	if err := s.db.AddVersion(t.Context(), &store.KubernetesVersion{
		Version: "1.9", Status: openapi.KubernetesVersionStatusDeprecated, DefaultOS: "rocky-9",
		Images: []store.KubernetesVersionImage{{OS: "rocky-9", Patch: "1.9.4", TemplateID: uuid.New()}},
	}, "admin@internal"); err != nil {
		t.Fatal(err)
	}
	if got := s.send(t, 200, get, versions, ""); strings.Index(got, `"1.9"`) > strings.Index(got, `"1.37"`) {
		t.Errorf("1.9 after 1.37: %s", got)
	}
	image := func(template string) string { return `{"patch":"1.37.5","template_id":"` + template + `"}` }
	contains(t, s.send(t, 200, patch, versions+"/1.37", `{"status":"deprecated"}`), "1.37.4", template, "deprecated")
	contains(t, s.send(t, 200, put, versions+"/1.37/images/rocky-9", image(other)), `"patch":"1.37.5","status":"deprecated","template_id":"`+other)
	contains(t, s.send(t, 422, put, versions+"/1.37/images/rocky-9", image(uuid.NewString())), `"field":"template_id"`)
	contains(t, s.send(t, 422, put, versions+"/1.37/images/Rocky", image(other)), `"field":"os"`)
	contains(t, s.send(t, 404, put, versions+"/1.36/images/rocky-9", `{"patch":"1.36.1","template_id":"`+other+`"}`), "not found")

	contains(t, s.send(t, 422, patch, versions+"/1.37", `{"default_os":"debian-13"}`), `"field":"default_os"`, "only of: rocky-9")
	contains(t, s.send(t, 200, put, versions+"/1.37/images/debian-13", image(template)), `"default_os":"rocky-9"`, `"os":"debian-13"`)
	contains(t, s.send(t, 200, patch, versions+"/1.37", `{"default_os":"debian-13"}`), `"default_os":"debian-13"`)
	contains(t, s.send(t, 409, remove, versions+"/1.37/images/debian-13", ""), "the default one")
	s.send(t, 200, patch, versions+"/1.37", `{"default_os":"rocky-9"}`)
	s.send(t, 204, remove, versions+"/1.37/images/debian-13", "")
	contains(t, s.send(t, 404, remove, versions+"/1.37/images/debian-13", ""), "no such image")
	contains(t, s.send(t, 200, get, versions+"/1.37", ""), `"images":[{"architecture":"amd64","os":"rocky-9"`)
	s.engine.Fail("getTemplate", fake.Status(http.StatusServiceUnavailable))
	contains(t, s.send(t, 502, post, versions, body("1.36", template)), "answered 503")

	s.db.AddCluster(t, "prod")
	contains(t, s.send(t, 409, remove, versions+"/1.37", ""), "A cluster has this version")
	s.send(t, 204, remove, versions+"/1.9", "")
	for _, method := range []string{get, remove, patch} {
		contains(t, s.send(t, 404, method, versions+"/1.9", "{}"), "not found")
	}
}

func TestClusters(t *testing.T) {
	t.Parallel()
	s := startService(t)
	_, subnet := s.ovn.AddNetwork("nodes", "10.0.0.0/24")
	external, _ := s.ovn.AddNetwork("internet", "203.0.113.0/24")
	s.ovn.Change(external, map[string]any{"provider:physical_network": "public"})
	s.ovn.AddRouter("router", external, subnet)
	body := `{"name":"prod","kubernetes_version":"1.37","network":{"vnic_profile_id":"` + s.engine.AddVnicProfile("nodes", "nodes") +
		`","subnet_id":"` + subnet + `","external_network_id":"` + external + `"},"tags":{"team":"web"},"deletion_protection":true}`

	if got := s.send(t, 200, get, clustersPath, ""); strings.TrimSpace(got) != "[]" {
		t.Error(got)
	}
	contains(t, s.send(t, 422, post, clustersPath, body), `"field":"kubernetes_version"`, "is not in the catalog")
	version := `{"version":"1.37","os":"rocky-9","patch":"1.37.4","template_id":"` + s.engine.AddTemplate("ovks-1.37") + `","status":"deprecated"}`
	s.send(t, 201, post, versions, version)
	contains(t, s.send(t, 422, post, clustersPath, body), "is deprecated")
	s.send(t, 200, patch, versions+"/1.37", `{"status":"available"}`)
	contains(t, s.send(t, 422, post, clustersPath, strings.Replace(body, subnet, uuid.NewString(), 1)), `"field":"network.subnet_id"`)
	contains(t, s.send(t, 422, post, clustersPath, strings.Replace(body, `"tags":`, `"control_plane":{"disk_size_gb":9},"tags":`, 1)),
		`"field":"control_plane.disk_size_gb"`, "must be at least 10")

	var c openapi.Cluster
	if err := json.Unmarshal([]byte(s.send(t, 201, post, clustersPath, body)), &c); err != nil {
		t.Fatal(err)
	}
	if c.Status != openapi.ClusterStatusCREATING || len(c.Progress) != 10 || c.Summary.NodesDesired != 1 || c.Tags["team"] != "web" ||
		c.Resources.LoadBalancerID != nil || !c.DeletionProtection {
		t.Errorf("%+v", c)
	}
	contains(t, s.send(t, 409, post, clustersPath, body), "with this name")
	onDebian := strings.Replace(body, `"name":"prod",`, `"name":"debian","os":"debian-13",`, 1)
	contains(t, s.send(t, 422, post, clustersPath, onDebian), `"field":"os"`, "only of: rocky-9")
	s.send(t, 200, put, versions+"/1.37/images/debian-13", `{"patch":"1.37.4","template_id":"`+s.engine.AddTemplate("debian")+`"}`)
	var debian openapi.Cluster
	if err := json.Unmarshal([]byte(s.send(t, 201, post, clustersPath, onDebian)), &debian); err != nil {
		t.Fatal(err)
	}
	if c.Os != "rocky-9" || debian.Os != "debian-13" {
		t.Errorf("%s, %s", c.Os, debian.Os)
	}
	contains(t, s.send(t, 409, remove, versions+"/1.37/images/debian-13", ""), "node group has this image")
	if err := s.db.Rows.WithContext(t.Context()).Delete(&store.Cluster{ID: debian.ID}).Error; err != nil {
		t.Fatal(err)
	}
	path := clustersPath + "/" + c.ID.String()

	// what the controller and the nodes add
	lb, group := "lb-id", uuid.NewString()
	s.db.Insert(t,
		&store.Resource{ClusterID: c.ID, Kind: store.ResourceLoadBalancer, Name: "ovks-1-api", ExternalID: &lb, Step: "x"},
		&store.Resource{ClusterID: c.ID, Kind: store.ResourceAutoscalingGroup, Name: "ovks-1-control-plane", ExternalID: &group, Step: "x"},
		&store.NodeGroup{ID: uuid.New(), ClusterID: c.ID, Name: "default", KubernetesVersion: "1.37", OS: "rocky-9", DesiredSize: 2, MaxSize: 3, CPU: 1, MemoryGB: 1, DiskSizeGB: 1, Status: "ACTIVE"},
		&store.Node{VMID: uuid.New(), ClusterID: c.ID, Name: "n", Role: "control-plane", BootstrapState: "Ready", BootstrapKeyHash: []byte("x"), KubernetesReady: true},
	)
	for _, where := range []string{path, clustersPath} {
		contains(t, s.send(t, 200, get, where, ""), `"load_balancer_id":"lb-id"`, `"load_balancer_name":"ovks-1-api"`, group,
			`"autoscaling_group_name":"ovks-1-control-plane"`, `"floating_ip_id":null`, `"data_disk_name":null`,
			`"node_groups":1`, `"nodes_desired":3`, `"nodes_ready":1`)
	}

	upgrade, disk := path+"/upgrade", uuid.NewString()
	contains(t, s.send(t, 409, post, upgrade, "{}"), "is not active")
	row, err := s.db.Cluster(t.Context(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	old := uuid.New()
	row.Status, row.TemplateID, row.PlatformVersion = openapi.ClusterStatusACTIVE, &old, new("1.37.3")
	s.db.Save(t, row)
	contains(t, s.send(t, 409, post, upgrade, "{}"), "no data disk")
	s.db.Insert(t, &store.Resource{ClusterID: c.ID, Kind: store.ResourceDataDisk, Name: "ovks-1-data", ExternalID: &disk, Step: "x"})
	contains(t, s.send(t, 200, get, path, ""), `"data_disk_id":"`+disk, `"data_disk_name":"ovks-1-data"`, `"upgrade_available":true`)
	contains(t, s.send(t, 422, post, upgrade, `{"kubernetes_version":"1.39"}`), `"field":"kubernetes_version"`, "one at a time")
	contains(t, s.send(t, 422, post, upgrade, `{"kubernetes_version":"new"}`), "kubernetes_version")
	contains(t, s.send(t, 200, post, upgrade, "{}"), `"status":"UPDATING"`, `"platform_version":"1.37.4"`, `"upgrade_available":false`)
	contains(t, s.send(t, 409, post, upgrade, "{}"), "is being upgraded")
	s.send(t, 404, post, clustersPath+"/"+uuid.NewString()+"/upgrade", "{}")

	contains(t, s.send(t, 200, get, path+"/nodes", ""), `"role":"control-plane"`, `"kubernetes_ready":true`)
	contains(t, s.send(t, 200, get, path+"/events", ""), "ClusterCreated", `"user":"admin@internal"`)
	contains(t, s.send(t, 200, get, "/v1/events", ""), "ClusterCreated", `"cluster_id":"`+c.ID.String())
	if last := s.send(t, 200, get, "/v1/events?limit=1", ""); strings.Count(last, `"reason"`) != 1 {
		t.Error(last)
	}

	contains(t, s.send(t, 409, remove, path, ""), "deletion protection")
	contains(t, s.send(t, 200, patch, path, `{"deletion_protection":false}`), `"team":"web"`, `"deletion_protection":false`)
	contains(t, s.send(t, 200, patch, path, `{"tags":{}}`), `"tags":{}`)
	contains(t, s.send(t, 202, remove, path, ""), "DELETING")
	contains(t, s.send(t, 202, remove, path, ""), "DELETING")
	contains(t, s.send(t, 409, patch, path, `{"tags":{}}`), "is being deleted")
	if events := s.db.Events(t, c.ID); !slices.Equal(events, []string{"ClusterCreated", "ClusterUpgrade", "ClusterChanged", "ClusterChanged", "ClusterDeleting"}) {
		t.Errorf("events %v", events)
	}

	nobody := clustersPath + "/" + uuid.NewString()
	for _, method := range []string{get, patch, remove} {
		s.send(t, 404, method, nobody, "{}")
	}
	s.send(t, 404, get, nobody+"/nodes", "")
	s.send(t, 404, get, nobody+"/events", "")
}
