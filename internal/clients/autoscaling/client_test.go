package autoscaling_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

type world struct {
	engine      *fake.Engine
	ovn         *fake.OVN
	autoscaling *fake.Autoscaling
	account     *engine.Client
	provider    *ovn.Client
	client      *autoscaling.Client
	template    uuid.UUID
}

func start(t *testing.T, timeout time.Duration) *world {
	t.Helper()
	w := &world{engine: fake.NewEngine(t), ovn: fake.NewOVN(t)}
	w.autoscaling = fake.NewAutoscaling(t, w.engine, w.ovn)
	web, err := clients.NewHTTP("", timeout)
	if err != nil {
		t.Fatal(err)
	}
	w.account = engine.New(w.engine.URL, fake.Username, fake.Password, web)
	w.provider = ovn.New(w.ovn.Keystone(), fake.Username, fake.Password, web)
	if w.client, err = autoscaling.New(w.autoscaling.URL, w.account.Token(), web); err != nil {
		t.Fatal(err)
	}
	w.template = uuid.MustParse(w.engine.AddTemplate("ovks-1.37"))
	return w
}

func to[T any](value T) *T { return &value }

func must[T any](t *testing.T) func(T, error) T {
	t.Helper()
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

// group creates an empty group of nodes with what it needs.
func (w *world) group(t *testing.T) autoscaling.Group {
	t.Helper()
	ctx := t.Context()
	template := must[autoscaling.LaunchTemplate](t)(w.client.CreateLaunchTemplate(ctx, autoscaling.LaunchTemplateCreate{
		Name: "prod-master", Version: autoscaling.LaunchTemplateData{TemplateID: w.template, CPU: to(2), MemoryGb: to(4)},
	}))
	return must[autoscaling.Group](t)(w.client.CreateGroup(ctx, autoscaling.GroupCreate{
		Name: "prod-master", NamingTemplate: "prod-master", ClusterConfigurationProfileID: w.autoscaling.Profile,
		LaunchTemplateID: template.ID, MinSize: 0, MaxSize: 1, DesiredCapacity: 0, Tags: &map[string]string{"ovks-cluster": "1"},
	}))
}

func (w *world) states(t *testing.T, group uuid.UUID) []string {
	t.Helper()
	states := []string{}
	for _, i := range must[[]autoscaling.Instance](t)(w.client.GroupInstances(t.Context(), group)) {
		states = append(states, string(*i.LifecycleState))
	}
	return states
}

func TestManagedByAnother(t *testing.T) {
	w := start(t, clients.Timeout)
	g := w.group(t)
	if g = must[autoscaling.Group](t)(w.client.UpdateGroup(t.Context(), g.ID, autoscaling.GroupUpdate{Operator: &autoscaling.OperatorInput{Name: "Kubernetes"}})); g.Operator == nil {
		t.Fatal("nobody manages the group")
	}
	// the account is deleted and added again
	w.engine.AddAccount(fake.Username, fake.Password.Reveal(), fake.SuperUser)
	_, err := w.client.UpdateGroup(t.Context(), g.ID, autoscaling.GroupUpdate{MaxSize: to(2)})
	if !clients.IsForbidden(err) || !strings.Contains(err.Error(), "is managed by Kubernetes") || !strings.Contains(err.Error(), "managed release") {
		t.Errorf("another user: %v", err)
	}
	w.autoscaling.Release()
	if _, err := w.client.UpdateGroup(t.Context(), g.ID, autoscaling.GroupUpdate{MaxSize: to(2)}); err != nil {
		t.Errorf("released: %v", err)
	}
}

func TestVersion(t *testing.T) {
	w := start(t, clients.Timeout)
	for version, good := range map[string]bool{
		"2.4.0": true, "2.4.0.dev3": true, "2.4.1rc1": true, "2.10.0": true, "3.0.0": true,
		"2.0.0": false, "2.3.9": false, "1.9.9": false, "unknown": false, "": false,
	} {
		w.autoscaling.SetVersion(version)
		found, err := w.client.CheckVersion(t.Context())
		var old *autoscaling.VersionError
		if found != version || (err == nil) != good || (!good && !errors.As(err, &old)) {
			t.Errorf("%q: %q, %v", version, found, err)
		}
	}
}

// received is a message of a lifecycle hook, as the webhook of the service gets it.
type received struct {
	Event               string
	LifecycleTransition string
	LifecycleHookName   string
	EC2InstanceID       uuid.UUID `json:"EC2InstanceId"`
	InstanceToken       string
}

func webhook(t *testing.T, key string) (address string, messages func() []received) {
	t.Helper()
	got := make(chan received, 100)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(r.Header.Get("X-Autoscaling-Timestamp") + "." + string(body)))
		if r.Header.Get("X-Autoscaling-Signature") != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			t.Error("the signature is not right")
		}
		var m received
		if err := json.Unmarshal(body, &m); err != nil {
			t.Error(err)
		}
		got <- m
	}))
	t.Cleanup(server.Close)
	return server.URL, func() []received {
		var list []received
		for len(got) > 0 {
			list = append(list, <-got)
		}
		return list
	}
}

func TestLifeOfAGroup(t *testing.T) {
	w := start(t, clients.Timeout)
	ctx := t.Context()
	group := w.group(t)

	address, messages := webhook(t, "made-up-key")
	target := must[autoscaling.NotificationTarget](t)(w.client.CreateNotificationTarget(ctx, autoscaling.NotificationTargetCreate{
		Name: "ovks", Type: "webhook", URL: &address, Secret: to("made-up-key"),
	}))
	for name, transition := range map[string]autoscaling.LifecycleHookCreateTransition{
		"ovks-launching":   "autoscaling:EC2_INSTANCE_LAUNCHING",
		"ovks-terminating": "autoscaling:EC2_INSTANCE_TERMINATING",
	} {
		must[autoscaling.LifecycleHook](t)(w.client.CreateLifecycleHook(ctx, group.ID, autoscaling.LifecycleHookCreate{
			Name: name, Transition: transition, NotificationTargetID: &target.ID, HeartbeatTimeout: to(600),
		}))
	}
	_, subnet := w.ovn.AddNetwork("k8s", "10.0.0.0/24")
	balancer := must[ovn.LoadBalancer](t)(w.provider.CreateLoadBalancer(ctx, ovn.LoadBalancerCreate{
		Name: "prod", VIPSubnetID: subnet, Listeners: []ovn.ListenerCreate{{
			Protocol: ovn.ProtocolTCP, ProtocolPort: 6443,
			DefaultPool: &ovn.PoolCreate{Protocol: ovn.ProtocolTCP, Algorithm: ovn.SourceIPPort},
		}},
	}))
	must[autoscaling.LoadBalancerAttachment](t)(w.client.AttachLoadBalancer(ctx, group.ID, autoscaling.LoadBalancerAttachmentCreate{
		PoolID: uuid.MustParse(balancer.Pools[0].ID), ProtocolPort: 6443,
	}))
	if got := messages(); len(got) != 3 || got[0].Event != "autoscaling:TEST_NOTIFICATION" {
		t.Errorf("test notifications: %+v", got)
	}

	must[autoscaling.Group](t)(w.client.SetDesiredCapacity(ctx, group.ID, 1))
	for _, want := range []string{"Pending", "Pending:Wait", "Pending:Wait"} {
		w.autoscaling.Pass()
		if got := w.states(t, group.ID); !slices.Equal(got, []string{want}) {
			t.Fatalf("states %v instead of %s", got, want)
		}
	}
	got := messages()
	if len(got) != 1 || got[0].LifecycleHookName != "ovks-launching" || got[0].InstanceToken == "" {
		t.Fatalf("messages: %+v", got)
	}
	vm := got[0].EC2InstanceID

	// the node proves who it is
	metadata := must[autoscaling.InstanceMetadata](t)(w.client.InstanceMetadata(ctx, vm, secret.New(got[0].InstanceToken)))
	if metadata.Lifecycle.InstanceToken == nil || *metadata.Lifecycle.InstanceToken != got[0].InstanceToken ||
		metadata.Tags["ovks-cluster"] != "1" {
		t.Errorf("metadata %+v", metadata)
	}
	if _, err := w.client.InstanceMetadata(ctx, vm, secret.New("another")); !clients.IsForbidden(err) {
		t.Errorf("a wrong instance token: %v", err)
	}

	// extended, the action outlives its first deadline
	w.autoscaling.Advance(5 * time.Minute)
	must[autoscaling.LifecycleAction](t)(w.client.ExtendLifecycleAction(ctx, vm, "ovks-launching"))
	w.autoscaling.Advance(6 * time.Minute)
	w.autoscaling.Pass()
	if got := w.states(t, group.ID); !slices.Equal(got, []string{"Pending:Wait"}) {
		t.Fatalf("states %v after the heartbeat", got)
	}

	must[autoscaling.LifecycleAction](t)(w.client.CompleteLifecycleAction(ctx, vm, "ovks-launching", "CONTINUE"))
	if _, err := w.client.CompleteLifecycleAction(ctx, vm, "ovks-launching", "CONTINUE"); !clients.IsNotFound(err) {
		t.Errorf("completed twice: %v", err)
	}
	w.autoscaling.Pass()
	if got := w.states(t, group.ID); !slices.Equal(got, []string{"InService"}) {
		t.Fatalf("states %v", got)
	}
	if _, err := w.client.ExtendLifecycleAction(ctx, vm, "ovks-launching"); !clients.IsNotFound(err) {
		t.Errorf("extended after the end: %v", err)
	}

	if err := w.client.DeleteInstance(ctx, vm, autoscaling.DeleteInstanceParams{DecrementDesiredCapacity: to(true)}); err != nil {
		t.Fatal(err)
	}
	w.autoscaling.Pass()
	if got := messages(); len(got) != 1 || got[0].LifecycleHookName != "ovks-terminating" || got[0].EC2InstanceID != vm {
		t.Errorf("messages: %+v", got)
	}
	must[autoscaling.LifecycleAction](t)(w.client.CompleteLifecycleAction(ctx, vm, "ovks-terminating", "CONTINUE"))
	w.autoscaling.Pass()
	w.autoscaling.Pass()
	if got := w.states(t, group.ID); len(got) != 0 {
		t.Errorf("states %v", got)
	}

	// the machines of a deleted group go without the hooks
	must[autoscaling.Group](t)(w.client.SetDesiredCapacity(ctx, group.ID, 1))
	w.autoscaling.Pass()
	if err := w.client.DeleteGroup(ctx, group.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.client.CreateGroup(ctx, autoscaling.GroupCreate{
		Name: group.Name, NamingTemplate: "x", ClusterConfigurationProfileID: w.autoscaling.Profile, LaunchTemplateID: group.LaunchTemplateID,
	}); !clients.IsConflict(err) || !strings.HasSuffix(err.Error(), "(being deleted)") {
		t.Errorf("the name of a group being deleted: %v", err)
	}
	w.autoscaling.Pass()
	w.autoscaling.Pass()
	if got := messages(); len(got) != 0 {
		t.Errorf("messages: %+v", got)
	}
	if _, err := w.client.Group(ctx, group.ID); !clients.IsNotFound(err) {
		t.Errorf("the group is still there: %v", err)
	}
	if err := w.client.DeleteLaunchTemplate(ctx, group.LaunchTemplateID); err != nil {
		t.Error(err)
	}
	if objects := w.autoscaling.Objects(); len(objects) != 0 {
		t.Errorf("left: %v", objects)
	}
}

// Without an answer the action is abandoned in the end, and the group launches another machine.
func TestAbandoned(t *testing.T) {
	w := start(t, clients.Timeout)
	group := w.group(t)
	must[autoscaling.LifecycleHook](t)(w.client.CreateLifecycleHook(t.Context(), group.ID, autoscaling.LifecycleHookCreate{
		Name: "ovks-launching", Transition: "autoscaling:EC2_INSTANCE_LAUNCHING", HeartbeatTimeout: to(600),
	}))
	must[autoscaling.Group](t)(w.client.SetDesiredCapacity(t.Context(), group.ID, 1))
	w.autoscaling.Pass()
	w.autoscaling.Pass()
	first := must[[]autoscaling.Instance](t)(w.client.GroupInstances(t.Context(), group.ID))[0]
	w.autoscaling.Advance(11 * time.Minute)
	w.autoscaling.Pass()
	second := must[[]autoscaling.Instance](t)(w.client.GroupInstances(t.Context(), group.ID))
	if len(second) != 1 || second[0].InstanceID == first.InstanceID || *second[0].LifecycleState != "Pending" {
		t.Errorf("%d instances, %v, the same: %t", len(second), w.states(t, group.ID), second[0].InstanceID == first.InstanceID)
	}
}

func TestSecurityGroups(t *testing.T) {
	w := start(t, clients.Timeout)
	ctx := t.Context()
	network, _ := w.ovn.AddNetwork("k8s", "10.0.0.0/24")
	profile := must[engine.VnicProfile](t)(w.account.VnicProfile(ctx, w.engine.AddVnicProfile("nodes", "k8s")))
	nodes := must[ovn.SecurityGroup](t)(w.provider.CreateSecurityGroup(ctx, ovn.SecurityGroupCreate{Name: "prod"}))
	group := w.group(t)
	interfaces := func(group string) autoscaling.GroupUpdate {
		return autoscaling.GroupUpdate{NetworkInterfaces: &[]autoscaling.NetworkInterface{{
			Nic: "nic1", NetworkID: uuid.MustParse(profile.NetworkID), SecurityGroupIds: &[]uuid.UUID{uuid.MustParse(group)},
		}}}
	}
	if _, err := w.client.UpdateGroup(ctx, group.ID, interfaces(nodes.ID)); err == nil || !strings.Contains(err.Error(), "no port security") {
		t.Errorf("a network without port security: %v", err)
	}
	w.ovn.Change(network, map[string]any{"port_security_enabled": true})
	if _, err := w.client.UpdateGroup(ctx, group.ID, interfaces(uuid.NewString())); err == nil {
		t.Error("an unknown security group is accepted")
	}
	must[autoscaling.Group](t)(w.client.UpdateGroup(ctx, group.ID, interfaces(nodes.ID)))
	must[autoscaling.Group](t)(w.client.SetDesiredCapacity(ctx, group.ID, 1))
	w.autoscaling.Pass()

	vm := must[[]autoscaling.Instance](t)(w.client.GroupInstances(ctx, group.ID))[0].InstanceID
	// the device of a port is the NIC
	if ports := must[[]ovn.Port](t)(w.provider.Ports(ctx, ovn.Filter{"device_owner": ovn.VMInterface})); len(ports) != 1 || ports[0].DeviceID == vm.String() {
		t.Errorf("ports %+v", ports)
	}
	if err := w.provider.DeleteSecurityGroup(ctx, nodes.ID); err == nil {
		t.Error("a security group in use was deleted")
	}
	if err := w.client.DeleteGroup(ctx, group.ID); err != nil {
		t.Fatal(err)
	}
	w.autoscaling.Pass()
	w.autoscaling.Pass()
	if err := w.provider.DeleteSecurityGroup(ctx, nodes.ID); err != nil {
		t.Error(err)
	}
}

// A field that is not given must not be sent: null has a meaning of its own.
func TestUpdateChangesWhatIsGiven(t *testing.T) {
	w := start(t, clients.Timeout)
	group := w.group(t)
	changed := must[autoscaling.Group](t)(w.client.UpdateGroup(t.Context(), group.ID, autoscaling.GroupUpdate{MaxSize: to(5)}))
	if changed.MaxSize != 5 || changed.NamingTemplate != "prod-master" || changed.Tags == nil || (*changed.Tags)["ovks-cluster"] != "1" {
		t.Errorf("group %+v", changed)
	}
	encoded, err := json.Marshal([]any{autoscaling.GroupUpdate{}, autoscaling.NotificationTargetUpdate{}})
	if err != nil || string(encoded) != "[{},{}]" {
		t.Errorf("empty changes are sent as %s", encoded)
	}
}

func TestLaunchTemplateVersions(t *testing.T) {
	w := start(t, clients.Timeout)
	group := w.group(t)
	version := must[autoscaling.LaunchTemplateVersion](t)(w.client.CreateLaunchTemplateVersion(t.Context(), group.LaunchTemplateID,
		autoscaling.LaunchTemplateVersionCreate{SourceVersion: to(1), CPU: to(8)}))
	if version.VersionNumber != 2 || *version.CPU != 8 || *version.MemoryGb != 4 {
		t.Errorf("version %+v", version)
	}
	versions := must[[]autoscaling.LaunchTemplateVersion](t)(w.client.LaunchTemplateVersions(t.Context(), group.LaunchTemplateID))
	if len(versions) != 2 || *versions[0].CPU != 2 {
		t.Errorf("versions %+v", versions)
	}
	if _, err := w.client.CreateLaunchTemplate(t.Context(), autoscaling.LaunchTemplateCreate{
		Name: "prod-master", Version: autoscaling.LaunchTemplateData{TemplateID: w.template},
	}); !clients.IsConflict(err) {
		t.Errorf("the name is taken: %v", err)
	}
}

func TestExpiredToken(t *testing.T) {
	w := start(t, clients.Timeout)
	w.group(t)
	w.engine.ExpireTokens()
	w.engine.Forget()
	w.autoscaling.Forget()
	if _, err := w.client.CreateLaunchTemplate(t.Context(), autoscaling.LaunchTemplateCreate{
		Name: "second", Version: autoscaling.LaunchTemplateData{TemplateID: w.template},
	}); err != nil {
		t.Fatal(err)
	}
	if got := w.autoscaling.Calls(); len(got) != 2 || got[0].Status != http.StatusUnauthorized || got[1].Status != http.StatusCreated {
		t.Errorf("calls %+v", got)
	}
	if got := len(w.engine.Calls()); got != 1 {
		t.Errorf("%d calls of the engine", got)
	}
}

func TestFailures(t *testing.T) {
	for name, fault := range map[string]fake.Fault{
		"failed": fake.Status(http.StatusBadGateway).After(), "no answer": fake.Hang().After(), "cut": fake.Cut().After(),
	} {
		t.Run(name, func(t *testing.T) {
			w := start(t, 300*time.Millisecond)
			w.autoscaling.Fail("create_launch_template", fault)
			body := autoscaling.LaunchTemplateCreate{Name: "prod", Version: autoscaling.LaunchTemplateData{TemplateID: w.template}}
			if _, err := w.client.CreateLaunchTemplate(t.Context(), body); !clients.OutcomeUnknown(err) {
				t.Errorf("got %v", err)
			}
			if got := w.autoscaling.Changes(); len(got) != 1 {
				t.Errorf("sent %d times", len(got))
			}
			if got := must[[]autoscaling.LaunchTemplate](t)(w.client.LaunchTemplates(t.Context())); len(got) != 1 {
				t.Errorf("templates %+v", got)
			}
			if _, err := w.client.CreateLaunchTemplate(t.Context(), body); !clients.IsConflict(err) || clients.OutcomeUnknown(err) {
				t.Errorf("once more: %v", err)
			}
		})
	}
}

// Both forms of an error of the service are readable.
func TestErrorText(t *testing.T) {
	answer := `{"detail": [{"loc": ["body", "min_size"], "msg": "must be positive", "type": "x"}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(server.Close)
	web, err := clients.NewHTTP("", clients.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	client, err := autoscaling.New(server.URL, engine.New(fake.NewEngine(t).URL, fake.Username, fake.Password, web).Token(), web)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.Groups(t.Context()); err == nil || !strings.HasSuffix(err.Error(), "422: body.min_size: must be positive") {
		t.Errorf("got %v", err)
	}
	answer = `{"detail": "no"}`
	if _, err = client.Groups(t.Context()); err == nil || !strings.HasSuffix(err.Error(), "422: no") {
		t.Errorf("got %v", err)
	}
}
