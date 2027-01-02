package bootstrap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/logging"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store/storetest"
)

// world is a cluster in the neighbouring services.
type world struct {
	engine      *fake.Engine
	autoscaling *fake.Autoscaling
	groups      *autoscaling.Client
	account     *engine.Client
	db          *storetest.DB
	cluster     *store.Cluster
	service     *Service
	logs        bytes.Buffer
	// issued are the nodes whose token was made valid
	issued   []string
	issueErr error
	template uuid.UUID
	tokens   map[uuid.UUID]secret.Text
	hook     string
}

func start(t *testing.T) *world {
	t.Helper()
	w := &world{db: storetest.New(t), engine: fake.NewEngine(t), tokens: map[uuid.UUID]secret.Text{}}
	w.autoscaling = fake.NewAutoscaling(t, w.engine, fake.NewOVN(t))
	web, err := clients.NewHTTP("", clients.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	w.account = engine.New(w.engine.URL, fake.Username, fake.Password, web)
	if w.groups, err = autoscaling.New(w.autoscaling.URL, w.account.Token(), web); err != nil {
		t.Fatal(err)
	}
	logger, err := logging.New(&w.logs, "debug")
	if err != nil {
		t.Fatal(err)
	}
	w.service = New(w.db.Store, w.groups, w.account, logger)
	w.service.Issue = func(_ context.Context, _ string, _ *pki.Bundle, _ kube.BootstrapToken, node string) error {
		w.issued = append(w.issued, node)
		return w.issueErr
	}

	// tells the token of each instance, as the user data of the VM does
	receiver := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var message struct {
			EC2InstanceID uuid.UUID `json:"EC2InstanceId"`
			InstanceToken string
		}
		if json.NewDecoder(r.Body).Decode(&message) == nil && message.InstanceToken != "" {
			w.tokens[message.EC2InstanceID] = secret.New(message.InstanceToken)
		}
	}))
	t.Cleanup(receiver.Close)
	target, err := w.groups.CreateNotificationTarget(t.Context(), autoscaling.NotificationTargetCreate{Name: "ovks", Type: "webhook", URL: &receiver.URL})
	if err != nil {
		t.Fatal(err)
	}
	w.hook = target.ID.String()
	w.cluster = w.db.AddCluster(t, "prod")
	if _, err := pki.Ensure(t.Context(), w.db.Store, w.cluster.ID); err != nil {
		t.Fatal(err)
	}
	w.template = uuid.MustParse(w.engine.AddTemplate("ovks-1.37"))
	return w
}

// launch starts machines in a group and returns their ids. Without an owner no cluster has it.
func (w *world) launch(t *testing.T, name string, size int, owner *store.Resource) (group uuid.UUID, vms []uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	template, err := w.groups.CreateLaunchTemplate(ctx, autoscaling.LaunchTemplateCreate{
		Name: name, Version: autoscaling.LaunchTemplateData{TemplateID: w.template},
	})
	if err != nil {
		t.Fatal(err)
	}
	g, err := w.groups.CreateGroup(ctx, autoscaling.GroupCreate{
		Name: name, NamingTemplate: name, ClusterConfigurationProfileID: w.autoscaling.Profile, LaunchTemplateID: template.ID, MaxSize: 9,
	})
	if err != nil {
		t.Fatal(err)
	}
	target := uuid.MustParse(w.hook)
	if _, err := w.groups.CreateLifecycleHook(ctx, g.ID, autoscaling.LifecycleHookCreate{
		Name: "ovks-launching", Transition: "autoscaling:EC2_INSTANCE_LAUNCHING", NotificationTargetID: &target,
	}); err != nil {
		t.Fatal(err)
	}
	if owner != nil {
		id := g.ID.String()
		owner.ClusterID, owner.Kind, owner.Name, owner.ExternalID, owner.Step = w.cluster.ID, store.ResourceAutoscalingGroup, name, &id, "x"
		w.db.Insert(t, owner)
	}
	return g.ID, w.grow(t, g.ID, size)
}

func (w *world) grow(t *testing.T, group uuid.UUID, size int) []uuid.UUID {
	t.Helper()
	if _, err := w.groups.SetDesiredCapacity(t.Context(), group, size); err != nil {
		t.Fatal(err)
	}
	w.autoscaling.Pass()
	w.autoscaling.Pass()
	list, err := w.groups.GroupInstances(t.Context(), group)
	if err != nil {
		t.Fatal(err)
	}
	var vms []uuid.UUID
	for _, i := range list {
		vms = append(vms, i.InstanceID)
	}
	return vms
}

func keyOf(vm uuid.UUID) secret.Text { return secret.New(strings.Repeat(vm.String(), 2)) }

func (w *world) ask(t *testing.T, vm uuid.UUID) (*openapi.BootstrapConfig, error) {
	t.Helper()
	return w.service.Bootstrap(t.Context(), vm, keyOf(vm), w.tokens[vm])
}

func (w *world) apiSeen(t *testing.T) {
	t.Helper()
	now := time.Now()
	w.cluster.APISeenAt = &now
	w.db.Save(t, w.cluster)
}

func waits(err error) bool {
	var wait *WaitError
	return errors.As(err, &wait) && wait.After > 0
}

func forbidden(err error) bool {
	var refusal *ForbiddenError
	return errors.As(err, &refusal)
}

func TestControlPlane(t *testing.T) {
	t.Parallel()
	w := start(t)
	group, vms := w.launch(t, "Prod-Master", 2, &store.Resource{})
	first, second := vms[0], vms[1]
	config, err := w.ask(t, first)
	if err != nil {
		t.Fatal(err)
	}
	if config.Action != openapi.BootstrapActionInit || len(config.Files) != 8 || config.ProviderID != "ovirt://"+first.String() ||
		config.NodeName != "prod-master-"+first.String()[:8] {
		t.Errorf("%s, %d files, %s, %s", config.Action, len(config.Files), config.ProviderID, config.NodeName)
	}
	again, err := w.ask(t, first)
	if err != nil || again.KubeadmConfig != config.KubeadmConfig || again.Action != config.Action {
		t.Errorf("asked again: another answer, %v", err)
	}
	if _, err := w.ask(t, second); !waits(err) {
		t.Errorf("the second one: %v", err)
	}
	if len(w.issued) != 0 {
		t.Errorf("tokens without an API: %v", w.issued)
	}

	// detached or not known to autoscaling is not deleted; the engine decides
	w.engine.Fail("getVm", fake.Status(http.StatusServiceUnavailable))
	var unavailable *UnavailableError
	if gone, err := w.service.gone(t.Context(), first); gone || !errors.As(err, &unavailable) {
		t.Errorf("the engine fails: %v", err)
	}
	if err := w.groups.DeleteInstance(t.Context(), first, autoscaling.DeleteInstanceParams{Force: new(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.ask(t, second); !waits(err) {
		t.Errorf("the VM is still there: %v", err)
	}
	w.autoscaling.Pass()
	if config, err := w.ask(t, second); err != nil || config.Action != openapi.BootstrapActionInit {
		t.Fatalf("the init role has not moved: %v", err)
	}

	w.apiSeen(t)
	vms = w.grow(t, group, 2)
	third := vms[slices.IndexFunc(vms, func(vm uuid.UUID) bool { return vm != second })]
	if _, err := w.ask(t, third); !waits(err) {
		t.Errorf("before the first one is ready: %v", err)
	}
	w.db.Save(t, &store.Node{
		VMID: second, ClusterID: w.cluster.ID, Name: "x", Role: openapi.NodeRoleControlPlane, IsInit: true,
		BootstrapState: openapi.NodeBootstrapStateReady, BootstrapKeyHash: hash(keyOf(second)),
	})
	if _, err := w.ask(t, second); !forbidden(err) {
		t.Errorf("a node that is ready: %v", err)
	}
	if _, err := w.ask(t, third); !waits(err) {
		t.Errorf("beside the only one: %v", err)
	}
	w.cluster.ControlPlaneReplicas = 3
	w.db.Save(t, w.cluster)
	config, err = w.ask(t, third)
	if err != nil || config.Action != openapi.BootstrapActionJoinControlPlane || len(config.Files) != 8 || len(w.issued) != 1 {
		t.Fatalf("joining: %v, tokens %v", err, w.issued)
	}
	if config.Hosts[0].IP != "10.0.0.2" || config.HostsAfter[0].IP != "127.0.0.1" {
		t.Errorf("hosts %+v, then %+v", config.Hosts, config.HostsAfter)
	}
	for _, private := range append(config.Files, openapi.BootstrapFile{Content: w.tokens[third].Reveal()}) {
		if strings.Contains(w.logs.String(), private.Content) {
			t.Errorf("%s is in the log", private.Path)
		}
	}
	if strings.Contains(w.logs.String(), keyOf(third).Reveal()) || w.logs.Len() == 0 {
		t.Error("the bootstrap key is in the log, or there is none")
	}
}

func TestWorker(t *testing.T) {
	t.Parallel()
	w := start(t)
	nodes := &store.NodeGroup{
		ID: uuid.New(), ClusterID: w.cluster.ID, Name: "default", KubernetesVersion: "1.37", OS: "rocky-9", MaxSize: 3, Labels: map[string]string{"pool": "default"},
		Status: openapi.NodeGroupStatusACTIVE,
	}
	w.db.Insert(t, nodes)
	_, vms := w.launch(t, "prod-worker", 1, &store.Resource{NodeGroupID: &nodes.ID})
	if _, err := w.ask(t, vms[0]); !waits(err) {
		t.Errorf("before the API is up: %v", err)
	}
	w.apiSeen(t)
	w.issueErr = errors.New("no route to host")
	var unavailable *UnavailableError
	if _, err := w.ask(t, vms[0]); !errors.As(err, &unavailable) {
		t.Errorf("the API of the cluster fails: %v", err)
	}
	w.issueErr = nil
	config, err := w.ask(t, vms[0])
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(config)
	if config.Action != openapi.BootstrapActionJoin || len(config.Files) != 0 || bytes.Contains(encoded, []byte("PRIVATE KEY")) {
		t.Errorf("a worker gets %s and %d files", config.Action, len(config.Files))
	}
}

func TestIdentity(t *testing.T) {
	t.Parallel()
	w := start(t)
	_, vms := w.launch(t, "prod-master", 2, &store.Resource{})
	_, foreign := w.launch(t, "somebody", 1, nil)
	vm, ctx := vms[0], t.Context()

	user, _, err := w.account.SignIn(ctx, fake.Username, fake.Password)
	if err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]secret.Text{"none": {}, "made up": secret.New("x"), "of a user of the engine": user} {
		if _, err := w.service.Bootstrap(ctx, vm, keyOf(vm), token); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("the token %s: %v", name, err)
		}
	}
	if _, err := w.service.Bootstrap(ctx, vm, keyOf(vm), w.tokens[vms[1]]); !forbidden(err) {
		t.Errorf("the token of another VM: %v", err)
	}
	if _, err := w.ask(t, foreign[0]); !forbidden(err) {
		t.Errorf("a VM of a foreign group: %v", err)
	}
	w.autoscaling.Fail("get_instance", fake.Status(http.StatusServiceUnavailable))
	var unavailable *UnavailableError
	if _, err := w.ask(t, vm); !errors.As(err, &unavailable) {
		t.Errorf("autoscaling fails: %v", err)
	}
	if events := w.db.Events(t, w.cluster.ID); len(events) != 0 {
		t.Errorf("events %v", events)
	}

	if _, err := w.ask(t, vm); err != nil {
		t.Fatal(err)
	}
	if _, err := w.service.Bootstrap(ctx, vm, secret.New("another"), w.tokens[vm]); !forbidden(err) {
		t.Errorf("another key: %v", err)
	}
	if events := w.db.Events(t, w.cluster.ID); !slices.Equal(events, []string{"NodeIdentityRejected"}) {
		t.Errorf("events %v", events)
	}

	if _, err := w.groups.CompleteLifecycleAction(ctx, vms[1], "ovks-launching", "CONTINUE"); err != nil {
		t.Fatal(err)
	}
	w.autoscaling.Pass()
	if _, err := w.ask(t, vms[1]); !forbidden(err) {
		t.Errorf("an instance in service: %v", err)
	}
}

func TestReport(t *testing.T) {
	t.Parallel()
	w := start(t)
	_, vms := w.launch(t, "prod-master", 1, &store.Resource{})
	vm := vms[0]
	report := openapi.NodeReport{
		VMID: vm, BootstrapKey: keyOf(vm).Reveal(), State: openapi.NodeReportStateFailed, Step: "kubeadm",
		Message: "kubeadm join --token abcdef.0123456789abcdef failed\n",
	}
	if err := w.service.Report(t.Context(), report, w.tokens[vm]); !forbidden(err) {
		t.Errorf("before the configuration: %v", err)
	}
	if _, err := w.ask(t, vm); err != nil {
		t.Fatal(err)
	}
	if err := w.service.Report(t.Context(), report, secret.New("x")); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("a wrong token: %v", err)
	}
	if err := w.service.Report(t.Context(), report, w.tokens[vm]); err != nil {
		t.Fatal(err)
	}
	var node store.Node
	if err := w.db.Rows.Take(&node, "vm_id = ?", vm).Error; err != nil {
		t.Fatal(err)
	}
	if node.BootstrapState != openapi.NodeBootstrapStateFailed || *node.BootstrapMessage != "kubeadm: kubeadm join --token *** failed" {
		t.Errorf("%s, %q", node.BootstrapState, *node.BootstrapMessage)
	}
	report.BootstrapKey = "another"
	if err := w.service.Report(t.Context(), report, w.tokens[vm]); !forbidden(err) {
		t.Errorf("another key: %v", err)
	}
}

// The disk with the data of the cluster goes to the VM that runs `kubeadm init`, and to nobody else.
func TestDataDisk(t *testing.T) {
	t.Parallel()
	w := start(t)
	id := uuid.New()
	if err := w.account.AddDisk(t.Context(), engine.NewDisk{ID: id.String(), Name: "data", Size: 1 << 30, Format: "raw"}); err != nil {
		t.Fatal(err)
	}
	w.db.Insert(t, &store.Resource{ClusterID: w.cluster.ID, Kind: store.ResourceDataDisk, Name: "data", ExternalID: new(id.String()), Step: "x"})
	_, vms := w.launch(t, "Prod-Master", 2, &store.Resource{})
	first, second := vms[0], vms[1]

	w.engine.Fail("addDiskAttachment", fake.Status(http.StatusConflict))
	if _, err := w.ask(t, first); !waits(err) {
		t.Errorf("the engine refuses: %v", err)
	}
	nodes, err := w.db.Nodes(t.Context(), w.cluster.ID)
	if err != nil || len(nodes) != 1 || nodes[0].BootstrapMessage == nil || !strings.Contains(*nodes[0].BootstrapMessage, "does not attach the data disk") {
		t.Errorf("%v: nobody is told: %+v", err, nodes)
	}
	w.engine.Fail("addDiskAttachment", fake.Status(http.StatusServiceUnavailable))
	var unavailable *UnavailableError
	if _, err := w.ask(t, first); !errors.As(err, &unavailable) {
		t.Errorf("the engine fails: %v", err)
	}
	for range 2 {
		config, err := w.ask(t, first)
		if err != nil {
			t.Fatal(err)
		}
		if want := (openapi.DataDisk{ID: id, Path: "/var/lib/etcd", MayBeEmpty: true}); config.DataDisk == nil || *config.DataDisk != want ||
			!strings.Contains(config.KubeadmConfig, "- DirAvailable--var-lib-etcd\n") {
			t.Errorf("%+v\n%s", config.DataDisk, config.KubeadmConfig)
		}
	}
	w.engine.Deactivate(id.String())
	if _, err := w.ask(t, first); !waits(err) {
		t.Errorf("not plugged in: %v", err)
	}
	if _, err := w.ask(t, second); !waits(err) || w.engine.Disks()[id.String()].VM != first.String() {
		t.Errorf("the second one: %v", err)
	}

	// the API has answered, and the VM is gone
	w.apiSeen(t)
	if _, err := w.ask(t, second); !waits(err) {
		t.Errorf("beside the first one: %v", err)
	}
	if err := w.groups.DeleteInstance(t.Context(), first, autoscaling.DeleteInstanceParams{Force: new(true)}); err != nil {
		t.Fatal(err)
	}
	w.autoscaling.Pass()
	config, err := w.ask(t, second)
	if err != nil {
		t.Fatal(err)
	}
	if config.Action != openapi.BootstrapActionInit || config.DataDisk == nil || config.DataDisk.MayBeEmpty ||
		w.engine.Disks()[id.String()].VM != second.String() {
		t.Errorf("%s, %+v", config.Action, config.DataDisk)
	}
}

type files map[uuid.UUID]string

func (f files) Open(row *store.Backup) (io.ReadCloser, error) {
	if data, has := f[row.ID]; has {
		return io.NopCloser(strings.NewReader(data)), nil
	}
	return nil, errors.New("no such file")
}

// The node that takes the place of the only one after a restore gets the data, and nobody else.
func TestSnapshot(t *testing.T) {
	t.Parallel()
	w := start(t)
	backup := &store.Backup{
		ID: uuid.New(), ClusterID: w.cluster.ID, Status: openapi.BackupStatusAVAILABLE, Reason: openapi.BackupReasonUser, KubernetesVersion: "1.37",
		Patch: "1.37.4", TemplateID: uuid.New(), DataBytes: new(int64(4)), SHA256: []byte{0xab, 1}, CreatedAt: time.Now(),
	}
	w.db.Insert(t, backup)
	w.service.Backups = files{backup.ID: "data"}
	resource := &store.Resource{ClusterID: w.cluster.ID, Kind: store.ResourceDataDisk, Name: "data", Step: "x"}
	w.db.Insert(t, resource)
	_, vms := w.launch(t, "Prod-Master", 2, &store.Resource{})
	first, second := vms[0], vms[1]
	if _, err := w.ask(t, first); !waits(err) {
		t.Errorf("without the disk it would start a new cluster: %v", err)
	}
	id := uuid.New()
	if err := w.account.AddDisk(t.Context(), engine.NewDisk{ID: id.String(), Name: "data", Size: 1 << 30, Format: "raw"}); err != nil {
		t.Fatal(err)
	}
	resource.ExternalID = new(id.String())
	w.db.Save(t, resource)
	get := func(vm uuid.UUID, key string) (string, error) {
		data, size, err := w.service.Snapshot(t.Context(), vm, secret.New(key), w.tokens[vm])
		if err != nil {
			return "", err
		}
		text, err := io.ReadAll(data)
		if int64(len(text)) != size {
			t.Errorf("%d bytes, not %d", len(text), size)
		}
		return string(text), err
	}
	if config, err := w.ask(t, first); err != nil || config.DataDisk.Snapshot != nil {
		t.Errorf("%v %+v", err, config)
	}
	key := keyOf(first).Reveal()
	if _, err := get(first, key); !forbidden(err) {
		t.Errorf("nothing is restored: %v", err)
	}
	cluster, err := w.db.Cluster(t.Context(), w.cluster.ID)
	if err != nil {
		t.Fatal(err)
	}
	cluster.RestoreID = &backup.ID
	w.db.Save(t, cluster)
	config, err := w.ask(t, first)
	if want := (openapi.DataSnapshot{ID: backup.ID, SizeBytes: 4, Sha256: "ab01"}); err != nil || config.DataDisk.Snapshot == nil || *config.DataDisk.Snapshot != want {
		t.Fatalf("%v %+v", err, config)
	}
	if data, err := get(first, key); err != nil || data != "data" {
		t.Errorf("%q %v", data, err)
	}
	// the agent tells what it does before it asks for the data
	if err := w.service.Report(t.Context(), openapi.NodeReport{
		VMID: first, BootstrapKey: key, State: openapi.NodeReportStateRunning, Message: "the backup is being restored",
	}, w.tokens[first]); err != nil {
		t.Fatal(err)
	}
	if data, err := get(first, key); err != nil || data != "data" {
		t.Errorf("after a report: %q %v", data, err)
	}
	if _, err := get(first, strings.Repeat("x", 64)); !forbidden(err) {
		t.Errorf("another key: %v", err)
	}
	if _, err := get(second, keyOf(second).Reveal()); !forbidden(err) {
		t.Errorf("another node: %v", err)
	}
	w.service.Backups = files{}
	var unavailable *UnavailableError
	if _, err := get(first, key); !errors.As(err, &unavailable) {
		t.Errorf("no file: %v", err)
	}
}

// Several control plane nodes have no data disk: one gets the data on its own, when the VMs of before are
// gone, and the others join it.
func TestSnapshotForSeveral(t *testing.T) {
	t.Parallel()
	w := start(t)
	backup := &store.Backup{
		ID: uuid.New(), ClusterID: w.cluster.ID, Status: openapi.BackupStatusAVAILABLE, Reason: openapi.BackupReasonUser, KubernetesVersion: "1.37",
		Patch: "1.37.4", TemplateID: uuid.New(), DataBytes: new(int64(4)), SHA256: []byte{0xab, 1}, CreatedAt: time.Now(),
	}
	w.db.Insert(t, backup)
	w.service.Backups = files{backup.ID: "data"}
	w.cluster.ControlPlaneReplicas, w.cluster.RestoreID, w.cluster.Status = 3, &backup.ID, openapi.ClusterStatusUPDATING
	w.db.Save(t, w.cluster)
	old := &store.Node{
		VMID: uuid.New(), ClusterID: w.cluster.ID, Name: "old", Role: openapi.NodeRoleControlPlane, BootstrapState: openapi.NodeBootstrapStateReady,
		BootstrapKeyHash: []byte{1}, Superseded: true,
	}
	w.db.Insert(t, old)
	_, vms := w.launch(t, "Prod-Master", 2, &store.Resource{})
	first, second := vms[0], vms[1]
	if _, err := w.ask(t, first); !waits(err) {
		t.Fatalf("one with the old data is still there: %v", err)
	}
	if err := w.db.RemoveNode(t.Context(), old.VMID); err != nil {
		t.Fatal(err)
	}
	config, err := w.ask(t, first)
	if want := (openapi.DataSnapshot{ID: backup.ID, SizeBytes: 4, Sha256: "ab01"}); err != nil || config.Action != openapi.BootstrapActionRestore ||
		config.DataDisk != nil || config.Snapshot == nil || *config.Snapshot != want || !strings.Contains(config.KubeadmConfig, "kind: InitConfiguration") {
		t.Fatalf("%v %+v", err, config)
	}
	data, _, err := w.service.Snapshot(t.Context(), first, keyOf(first), w.tokens[first])
	if err != nil {
		t.Fatal(err)
	}
	if text, err := io.ReadAll(data); err != nil || string(text) != "data" {
		t.Errorf("%v %q", err, text)
	}
	if _, err := w.ask(t, second); !waits(err) {
		t.Errorf("two clusters from one backup: %v", err)
	}
	w.apiSeen(t)
	if err := w.service.Report(t.Context(), openapi.NodeReport{
		VMID: first, BootstrapKey: keyOf(first).Reveal(), State: openapi.NodeReportStateSucceeded, Step: "joined",
	}, w.tokens[first]); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.service.Snapshot(t.Context(), second, keyOf(second), w.tokens[second]); !forbidden(err) {
		t.Errorf("another node gets the data: %v", err)
	}
}
