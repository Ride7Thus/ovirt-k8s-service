package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v4"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/addons"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

func (w *world) changes() []string { return append(w.ovn.Changes(), w.autoscaling.Changes()...) }

func (w *world) forget() { w.ovn.Forget(); w.autoscaling.Forget() }

func (w *world) step(t *testing.T, id uuid.UUID, name openapi.ClusterStepName) store.ClusterStep {
	t.Helper()
	steps, err := w.db.ClusterSteps(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return steps[id][slices.IndexFunc(steps[id], func(s store.ClusterStep) bool { return s.Step == name })]
}

func (w *world) pass(t *testing.T, c *Controller, id uuid.UUID) error {
	t.Helper()
	_, err := c.Pass(t.Context(), id)
	return err
}

// The hooks are for the VMs that start later: the group has no size before it has them.
func TestCreate(t *testing.T) {
	t.Parallel()
	for _, secured := range []bool{false, true} {
		w := start(t)
		w.ovn.Change(w.network, map[string]any{"port_security_enabled": secured})
		id := w.cluster(t, "prod")
		w.drive(t, id, openapi.ClusterStatusACTIVE)
		w.expect(t, id, secured)

		want := []string{
			"createToken", "createLoadBalancer", "createFloatingIp", "updateNetwork", "create_launch_template", "create_group",
			"create_notification_target", "create_lifecycle_hook", "create_lifecycle_hook", "attach_load_balancer", "update_group",
			"complete_instance_lifecycle_action",
		}
		state := openapi.ClusterStepStateSkipped
		if secured {
			state = openapi.ClusterStepStateDone
			want = slices.Insert(want, 1, "createSecurityGroup", "createSecurityGroup", "createSecurityGroupRule", "createSecurityGroupRule")
		}
		if got := w.changes(); !slices.Equal(got, want) {
			t.Errorf("port security %t: the changes are\n%s", secured, strings.Join(got, "\n"))
		}
		if s := w.step(t, id, openapi.ClusterStepNameSecurityGroups); s.State != state {
			t.Errorf("port security %t: %s", secured, s.State)
		}
		if s := w.step(t, id, openapi.ClusterStepNameControlPlaneJoin); s.State != openapi.ClusterStepStateSkipped {
			t.Errorf("one node: %s", s.State)
		}
		row := w.row(t, id)
		if row.Endpoint == nil || !strings.HasPrefix(*row.Endpoint, "https://203.0.113.") || !strings.HasSuffix(*row.Endpoint, ":6443") ||
			row.VIPAddress == nil || row.CACertificate == nil || *row.PlatformVersion != "1.37.4" || row.APISeenAt == nil {
			t.Fatalf("%+v", row)
		}
		api := w.api(*row.Endpoint)
		if len(api.applied) != 3 || !slices.Contains(api.applied, string(addons.System)) || !slices.Contains(api.applied, string(addons.Access)) || len(api.revoked) != 1 {
			t.Errorf("%d manifests, %d tokens taken back", len(api.applied), len(api.revoked))
		}
		nodes, err := w.db.Nodes(t.Context(), id)
		if err != nil || len(nodes) != 1 || !nodes[0].KubernetesReady || nodes[0].BootstrapState != openapi.NodeBootstrapStateReady ||
			*nodes[0].KubeletVersion != "v1.37.4" || !strings.HasPrefix(nodes[0].Name, "prod-cp-") {
			t.Errorf("%v %+v", err, nodes)
		}
		if got := w.db.Events(t, id); !slices.Equal(got, []string{"ClusterCreated", "NodeReady", "ClusterActive"}) {
			t.Errorf("events %v", got)
		}
		w.checkGroup(t, id, secured)
		w.quiet(t, id)
	}
}

func (w *world) checkGroup(t *testing.T, id uuid.UUID, secured bool) {
	t.Helper()
	groups, err := w.groups.Groups(t.Context())
	if err != nil || len(groups) != 1 {
		t.Fatal(err, len(groups))
	}
	g := groups[0]
	if g.MinSize != 1 || g.DesiredCapacity != 1 || g.MaxSize != 1 || (*g.Tags)["ovks:cluster-id"] != id.String() ||
		string(*g.ScalingMode) != "manual" || !*g.NewInstancesProtectedFromScaleIn {
		t.Errorf("%+v", g)
	}
	pools, err := w.groups.LoadBalancers(t.Context(), g.ID)
	if err != nil || len(pools) != 1 || pools[0].DeregistrationDelay != 0 {
		t.Errorf("the only node would keep the API away for longer: %v %+v", err, pools)
	}
	hooks, err := w.groups.LifecycleHooks(t.Context(), g.ID)
	if err != nil || len(hooks) != 2 || hooks[0].NotificationTargetID == nil || hooks[1].NotificationTargetID == nil {
		t.Errorf("%v %+v", err, hooks)
	}
	if len(w.messages) == 0 || w.messages[0] == "" || !strings.HasPrefix(w.messages[0], "/hooks/v1/autoscaling ") {
		t.Errorf("messages %q", w.messages)
	}
	if !secured {
		if g.NetworkInterfaces != nil {
			t.Error("network interfaces without port security")
		}
		return
	}
	list, err := w.networks.SecurityGroups(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	nic := (*g.NetworkInterfaces)[0]
	if len(list) != 2 || nic.Nic != "nic1" || len(*nic.SecurityGroupIds) != 2 {
		t.Fatalf("%+v, %d groups", nic, len(list))
	}
	open, inside := 0, 0
	for _, s := range list {
		if !slices.Contains(*nic.SecurityGroupIds, uuid.MustParse(s.ID)) {
			t.Errorf("the control plane is not in %s", s.Name)
		}
		for _, r := range s.Rules {
			switch {
			case r.Direction != ovn.Ingress:
			case r.Protocol == "tcp" && r.PortMin == 6443 && r.PortMax == 6443 && r.RemoteGroupID == "" && strings.HasSuffix(s.Name, "control-plane"):
				open++
			case r.Protocol == "" && r.RemoteGroupID == s.ID && strings.HasSuffix(s.Name, "nodes"):
				inside++
			default:
				t.Errorf("%s: %+v", s.Name, r)
			}
		}
	}
	if open != 1 || inside != 1 {
		t.Errorf("%d rules for the API, %d between the nodes", open, inside)
	}
}

// quiet: with nothing to do nothing is changed.
func (w *world) quiet(t *testing.T, id uuid.UUID) {
	t.Helper()
	w.forget()
	before := w.row(t, id).UpdatedAt
	for _, c := range []*Controller{w.controller(t), w.controller(t)} {
		if err := w.pass(t, c, id); err != nil {
			t.Error(err)
		}
	}
	if got := w.changes(); len(got) > 0 {
		t.Errorf("a pass with nothing to do: %v", got)
	}
	if !w.row(t, id).UpdatedAt.Equal(before) {
		t.Error("a pass with nothing to do changes the row")
	}
}

func TestSettingsForNewNodes(t *testing.T) {
	t.Parallel()
	w := start(t)
	id := w.cluster(t, "prod")
	w.drive(t, id, openapi.ClusterStatusACTIVE)
	versions := func() []autoscaling.LaunchTemplateVersion {
		templates, err := w.groups.LaunchTemplates(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		list, err := w.groups.LaunchTemplateVersions(t.Context(), templates[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	first := versions()[0]
	script := *first.Initialization.CustomScript
	var cloud struct {
		Files []struct{ Path, Permissions, Content string } `yaml:"write_files"`
		Run   [][]string                                    `yaml:"runcmd"`
	}
	if err := yaml.Unmarshal([]byte(script), &cloud); err != nil || !strings.HasPrefix(script, "#cloud-config\n") {
		t.Fatalf("%v\n%s", err, script)
	}
	var pointer map[string]string
	if err := json.Unmarshal([]byte(cloud.Files[0].Content), &pointer); err != nil {
		t.Fatal(err)
	}
	if pointer["server"] != "https://service.ovks.internal:9443" || pointer["address"] != "10.0.0.250:9443" || pointer["vm_id"] != "{{ vm_id }}" || pointer["instance_token"] != "{{ instance_token }}" ||
		cloud.Files[0].Permissions != "0600" || cloud.Files[0].Path != "/etc/ovirt-k8s-service/node.json" {
		t.Errorf("%v %+v", pointer, cloud.Files[0])
	}
	if ca := cloud.Files[1]; ca.Path != "/etc/pki/ovirt-k8s-service/ca.pem" || !strings.HasPrefix(ca.Content, "-----BEGIN CERTIFICATE") ||
		strings.Contains(script, "a comment") || strings.Contains(script, "PRIVATE") {
		t.Errorf("%+v", ca)
	}
	if first.LifecycleHelper == nil || *first.LifecycleHelper || first.TemplateID != w.template || *first.CPU != 2 || *first.DiskSizeGb != 40 {
		t.Errorf("%+v", first)
	}

	for _, keys := range [][]string{{"ssh-ed25519 AAAA two", "ssh-ed25519 AAAA three"}, {}} {
		before := len(versions())
		if _, err := w.db.ChangeCluster(t.Context(), id, "admin@internal", func(c *store.Cluster) { c.SSHAuthorizedKeys = keys }); err != nil {
			t.Fatal(err)
		}
		c := w.controller(t)
		for range 2 {
			if err := w.pass(t, c, id); err != nil {
				t.Fatal(err)
			}
		}
		list := versions()
		last := slices.MaxFunc(list, func(a, b autoscaling.LaunchTemplateVersion) int { return a.VersionNumber - b.VersionNumber })
		if len(list) != before+1 || text(last.Initialization.AuthorizedSSHKeys) != strings.Join(keys, "\n") ||
			*last.Initialization.CustomScript != script || *last.CPU != 2 {
			t.Errorf("%v: %d versions, %+v", keys, len(list), last)
		}
	}
	secret, err := w.db.ServiceSecret(t.Context(), WebhookSecret)
	if err != nil || strings.Contains(w.logs.String(), secret.Reveal()) || strings.Contains(w.logs.String(), "ssh-ed25519") {
		t.Errorf("%v, or the log has a secret", err)
	}
}

// The service moved to another host: ovirt-autoscaling gets the address, also when no group is made. The
// target of another ovirt-k8s-service stays as it is.
func TestOtherAddress(t *testing.T) {
	t.Parallel()
	w := start(t)
	address := "https://other.test/ovirt-k8s-service-api/hooks/v1/autoscaling"
	other, err := w.groups.CreateNotificationTarget(t.Context(), autoscaling.NotificationTargetCreate{Name: targetName + "-0a1b2c3d", Type: "webhook", URL: &address})
	if err != nil {
		t.Fatal(err)
	}
	id := w.cluster(t, "prod")
	w.drive(t, id, openapi.ClusterStatusACTIVE)
	w.settings.API.PublicURL = "https://moved.test/ovirt-k8s-service-api"
	if err := w.pass(t, w.controller(t), id); err != nil {
		t.Fatal(err)
	}
	targets, err := w.groups.NotificationTargets(t.Context())
	if err != nil || len(targets) != 2 {
		t.Fatalf("%v %+v", err, targets)
	}
	for _, target := range targets {
		want := w.settings.API.PublicURL + "/hooks/v1/autoscaling"
		if target.ID == other.ID {
			want = address
		}
		if text(target.URL) != want {
			t.Errorf("%s: %s, not %s", target.Name, text(target.URL), want)
		}
	}
}

// Whatever there is of a cluster, nothing is left of it.
func TestDeleteFromAnyState(t *testing.T) {
	t.Parallel()
	w := start(t)
	w.ovn.Change(w.network, map[string]any{"port_security_enabled": true})
	for passes := range 9 {
		id := w.cluster(t, "prod")
		c := w.controller(t)
		for range passes {
			_ = w.pass(t, c, id)
			if err := w.play(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("after %d passes: %s, %d objects", passes, w.row(t, id).Status, len(w.objects()))
		w.remove(t, id)
		w.drive(t, id, "")
		w.empty(t)
	}

	for _, operation := range []string{
		"createSecurityGroup", "createSecurityGroupRule", "createLoadBalancer", "createFloatingIp", "create_launch_template",
		"create_group", "create_notification_target", "create_lifecycle_hook", "attach_load_balancer", "update_group",
	} {
		id := w.cluster(t, "prod")
		fail := w.ovn.Fail
		if strings.Contains(operation, "_") {
			fail = w.autoscaling.Fail
		}
		if operation == "create_notification_target" {
			// it is there from the clusters before, and not right any more
			operation, w.settings.Autoscaling.NotificationCAFile = "update_notification_target", "/other/ca.pem"
		}
		fail(operation, fake.Status(http.StatusUnprocessableEntity))
		w.drive(t, id, openapi.ClusterStatusFAILED)
		row := w.row(t, id)
		if row.StatusReason == nil || !strings.Contains(*row.StatusReason, "answered 422") {
			t.Errorf("%s: %v", operation, text(row.StatusReason))
		}
		if events := w.db.Events(t, id); events[len(events)-1] != "ClusterFailed" {
			t.Errorf("%s: %v", operation, events)
		}
		w.remove(t, id)
		w.drive(t, id, "")
		w.empty(t)
	}
}

// A floating IP outlives its load balancer, and then leads nowhere.
func TestDeletedByHand(t *testing.T) {
	t.Parallel()
	w := start(t)
	id := w.cluster(t, "prod")
	w.drive(t, id, openapi.ClusterStatusACTIVE)
	other := w.cluster(t, "other")
	w.drive(t, other, openapi.ClusterStatusACTIVE)
	balancers, err := w.networks.LoadBalancers(t.Context(), ovn.Filter{"tags": "ovks:cluster-id=" + id.String()})
	if err != nil || len(balancers) != 1 {
		t.Fatal(err, len(balancers))
	}
	if err := w.networks.DeleteLoadBalancer(t.Context(), balancers[0].ID); err != nil {
		t.Fatal(err)
	}
	// nor does the database know them
	if err := w.db.Rows.WithContext(t.Context()).Where("cluster_id = ?", id).Delete(&store.Resource{}).Error; err != nil {
		t.Fatal(err)
	}
	w.remove(t, id)
	w.drive(t, id, "")
	w.expect(t, other, false)
	if w.row(t, other).Status != openapi.ClusterStatusACTIVE {
		t.Error("the other cluster has changed")
	}
}

func TestDeletionWaits(t *testing.T) {
	t.Parallel()
	w := start(t)
	id := w.cluster(t, "prod")
	w.drive(t, id, openapi.ClusterStatusACTIVE)
	w.remove(t, id)
	c := w.controller(t)
	w.ovn.Fail("deleteFloatingIp", fake.Status(http.StatusServiceUnavailable))
	if err := w.pass(t, c, id); err != nil || !strings.Contains(text(w.row(t, id).StatusReason), "the VMs of") {
		t.Errorf("%v: %q", err, text(w.row(t, id).StatusReason))
	}
	for range 3 {
		w.autoscaling.Pass()
	}
	for range 3 { // the data disk and the launch templates
		_ = w.pass(t, c, id)
	}
	if err := w.pass(t, c, id); err == nil || !strings.Contains(text(w.row(t, id).StatusReason), "answered 503") {
		t.Errorf("%v: %q", err, text(w.row(t, id).StatusReason))
	}
	w.drive(t, id, "")
	w.empty(t)
}

// A request without an answer may still be carried out: it is not sent again at once.
func TestOutcomeUnknown(t *testing.T) {
	t.Parallel()
	w := start(t)
	id := w.cluster(t, "prod")
	c := w.controller(t)
	c.settle = time.Minute
	w.ovn.Fail("createLoadBalancer", fake.Status(http.StatusBadGateway))
	for range 3 {
		_ = w.pass(t, c, id)
	}
	count := func() (n int) {
		for _, change := range w.ovn.Changes() {
			if change == "createLoadBalancer" {
				n++
			}
		}
		return n
	}
	if n := count(); n != 1 {
		t.Errorf("asked %d times", n)
	}
	if s := w.step(t, id, openapi.ClusterStepNameLoadBalancer); !strings.Contains(text(s.Message), "the last request to create the load balancer") {
		t.Errorf("%q", text(s.Message))
	}
	// nothing is forgotten before it is known
	w.remove(t, id)
	if err := w.pass(t, c, id); err != nil || w.row(t, id) == nil {
		t.Errorf("deleted before the outcome is known: %v", err)
	}
	c.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if err := w.pass(t, c, id); err != nil || w.row(t, id) != nil {
		t.Errorf("still there: %v", err)
	}

	// refused for certain: again at the next pass
	id = w.cluster(t, "second")
	w.ovn.Forget()
	c = w.controller(t)
	c.settle = time.Minute
	w.ovn.Fail("createLoadBalancer", fake.Status(http.StatusConflict))
	_ = w.pass(t, c, id)
	_ = w.pass(t, c, id)
	if n := count(); n != 2 || w.step(t, id, openapi.ClusterStepNameLoadBalancer).State != openapi.ClusterStepStateDone {
		t.Errorf("asked %d times", n)
	}
}

func TestTimeout(t *testing.T) {
	t.Parallel()
	w := start(t)
	id := w.cluster(t, "prod")
	c := w.controller(t)
	unavailable := slices.Repeat([]fake.Fault{fake.Status(http.StatusServiceUnavailable)}, 20)
	w.ovn.Fail("showSubnet", unavailable...)
	if err := w.pass(t, c, id); err == nil {
		t.Error("no error")
	}
	// the time without an active controller does not count
	at := time.Now().Add(24 * time.Hour)
	c = w.controller(t)
	c.now = func() time.Time { return at }
	c.begin()
	_ = w.pass(t, c, id)
	if status := w.row(t, id).Status; status != openapi.ClusterStatusCREATING {
		t.Fatalf("%s right after the start", status)
	}
	at = at.Add(31 * time.Minute)
	_ = w.pass(t, c, id)
	if row := w.row(t, id); row.Status != openapi.ClusterStatusFAILED ||
		!strings.HasPrefix(text(row.StatusReason), "SecurityGroups: It took too long: ") || strings.Contains(*row.StatusReason, "127.0.0.1") {
		t.Errorf("%s %q", row.Status, text(row.StatusReason))
	}
}

func TestFirstNode(t *testing.T) {
	t.Parallel()
	w := start(t)
	w.breaks = 1
	id := w.cluster(t, "prod")
	w.drive(t, id, openapi.ClusterStatusACTIVE)
	if events := w.db.Events(t, id); !slices.Equal(events, []string{"ClusterCreated", "NodeBootstrapFailed", "InitNodeLost", "NodeReady", "ClusterActive"}) {
		t.Errorf("events %v", events)
	}

	// nobody comes
	id = w.cluster(t, "silent")
	c := w.controller(t)
	for range 3 {
		_ = w.pass(t, c, id)
		w.autoscaling.Pass()
	}
	c.now = func() time.Time { return time.Now().Add(silence + time.Minute) }
	_ = w.pass(t, c, id)
	if s := w.step(t, id, openapi.ClusterStepNameControlPlaneInit); !strings.HasPrefix(text(s.Message), "The VM silent-cp-") ||
		!strings.Contains(text(s.Message), "has not asked for its configuration") {
		t.Errorf("%s %q", s.State, text(s.Message))
	}
	_ = w.pass(t, c, id)
	if events := w.db.Events(t, id); !slices.Equal(events, []string{"ClusterCreated", "NodeSilent"}) {
		t.Errorf("events %v", events)
	}

	// two who say they are the node: the private keys may be known to somebody
	group := "ovks-" + id.String()[:8] + "-control-plane"
	for vm, name := range w.autoscaling.Waiting(group) {
		for _, key := range []string{"one", "two"} {
			_, err := w.db.ClaimNode(t.Context(), store.NodeClaim{VMID: vm, ClusterID: id, Name: name, KeyHash: []byte(key)})
			if err != nil && !errors.Is(err, store.ErrNodeRejected) {
				t.Fatal(err)
			}
		}
	}
	_ = w.pass(t, w.controller(t), id)
	if row := w.row(t, id); row.Status != openapi.ClusterStatusFAILED || !strings.Contains(text(row.StatusReason), "two different keys") {
		t.Errorf("%s %q", row.Status, text(row.StatusReason))
	}
	// the VM stays for whoever looks for the reason
	if err := w.pass(t, w.controller(t), id); err != nil {
		t.Error(err)
	}
	w.autoscaling.Pass()
	if left := w.autoscaling.Waiting(group); len(left) > 0 {
		t.Errorf("still waiting: %v", left)
	}
}

func TestNameTaken(t *testing.T) {
	t.Parallel()
	w := start(t)
	id := w.cluster(t, "prod")
	name := "ovks-" + id.String()[:8] + "-control-plane"
	if _, err := w.groups.CreateLaunchTemplate(t.Context(), autoscaling.LaunchTemplateCreate{
		Name: name, Version: autoscaling.LaunchTemplateData{TemplateID: w.template},
	}); err != nil {
		t.Fatal(err)
	}
	w.drive(t, id, openapi.ClusterStatusFAILED)
	if reason := text(w.row(t, id).StatusReason); !strings.Contains(reason, "not of this cluster") {
		t.Error(reason)
	}
	w.remove(t, id)
	w.drive(t, id, "")
	if left := w.objects(); !slices.Equal(left, []string{"launch template " + name}) {
		t.Errorf("left %v", left)
	}
}

func TestHealth(t *testing.T) {
	t.Parallel()
	w := start(t)
	id := w.cluster(t, "prod")
	w.drive(t, id, openapi.ClusterStatusACTIVE)
	api, c := w.api(*w.row(t, id).Endpoint), w.controller(t)
	for _, step := range []struct {
		down, issue bool
		after       time.Duration
	}{{true, false, 0}, {false, false, 0}, {true, false, blip}, {true, true, 2 * blip}, {false, false, 2 * blip}} {
		w.mu.Lock()
		api.down = step.down
		w.mu.Unlock()
		c.now = func() time.Time { return time.Now().Add(step.after) }
		if err := w.pass(t, c, id); err != nil {
			t.Error(err)
		}
		row := w.row(t, id)
		if (len(row.Issues) == 1 && row.Issues[0].Code == openapi.HealthIssueCodeAPIUnreachable) != step.issue || row.Status != openapi.ClusterStatusACTIVE {
			t.Errorf("%+v: %s %+v", step, row.Status, row.Issues)
		}
	}
}

// A cluster that does not answer is no matter for the others; and Run ends with its context.
func TestRun(t *testing.T) {
	t.Parallel()
	w := start(t)
	stuck := w.cluster(t, "a-stuck")
	c := w.controller(t)
	connect := c.Connect
	stuckAPI := &api{world: w, hangs: true}
	reached := make(chan struct{}, 100)
	c.Connect = func(endpoint string, authorities *pki.Bundle) (Kubernetes, error) {
		if row, err := w.db.Cluster(context.Background(), stuck); err == nil && row.Endpoint != nil && *row.Endpoint == endpoint {
			reached <- struct{}{}
			return stuckAPI, nil
		}
		return connect(endpoint, authorities)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.Run(ctx) }()
	defer func() { cancel(); <-done }()
	until := func(what string, fits func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !fits(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("not in time: %s\n%s", what, w.logs)
			}
			if err := w.play(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	until("the stuck cluster is stuck", func() bool { return len(reached) > 0 })
	id := w.cluster(t, "b-other")
	until("the other one is active", func() bool { return w.row(t, id).Status == openapi.ClusterStatusACTIVE })
	if status := w.row(t, stuck).Status; status != openapi.ClusterStatusCREATING {
		t.Errorf("the stuck one is %s", status)
	}
	// an ACTIVE one is looked at once a minute, but a user does not wait for that
	w.remove(t, id)
	until("the other one is gone", func() bool { return w.row(t, id) == nil })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("Run does not end")
	}
}
