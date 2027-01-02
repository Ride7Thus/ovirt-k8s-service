package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const admin = "admin@internal"

// farm is a cluster that works, with a controller whose clock can be moved.
type farm struct {
	*world
	id    uuid.UUID
	short string
	api   *api
	c     *Controller
	ahead time.Duration
	// system is the operating system of new node groups, "" for the one of the cluster
	system string
}

func startFarm(t *testing.T) *farm {
	t.Helper()
	return newFarm(t, start(t))
}

func newFarm(t *testing.T, w *world) *farm {
	t.Helper()
	f := &farm{world: w}
	f.ovn.Change(f.network, map[string]any{"port_security_enabled": true})
	f.id = f.cluster(t, "prod")
	f.drive(t, f.id, openapi.ClusterStatusACTIVE)
	row := f.row(t, f.id)
	f.short, f.api = row.ShortID, f.world.api(*row.Endpoint)
	f.restart(t)
	return f
}

func (f *farm) restart(t *testing.T) {
	t.Helper()
	f.c = f.controller(t)
	f.c.now = func() time.Time { return time.Now().Add(f.ahead) }
}

// advance moves the clocks of everybody.
func (f *farm) advance(d time.Duration) {
	f.ahead += d
	f.autoscaling.Advance(d)
}

func (f *farm) add(t *testing.T, name string, size int32) *store.NodeGroup {
	t.Helper()
	row := &store.NodeGroup{
		ClusterID: f.id, Name: name, OS: f.system, MinSize: 1, DesiredSize: size, MaxSize: 5, CPU: 2, MemoryGB: 4, DiskSizeGB: 40,
		Labels: map[string]string{"pool": name}, Taints: []openapi.Taint{{Key: "dedicated", Value: "db", Effect: "NoSchedule"}},
	}
	if err := f.db.AddNodeGroup(t.Context(), row, admin); err != nil {
		t.Fatal(err)
	}
	return row
}

// now returns a node group as it is stored, or nil.
func (f *farm) now(t *testing.T, id uuid.UUID) *store.NodeGroup {
	t.Helper()
	row, err := f.db.NodeGroup(t.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// round is a pass, and one of the others.
func (f *farm) round(t *testing.T) {
	t.Helper()
	ctx, kill := context.WithCancel(t.Context())
	defer kill()
	f.death.mu.Lock()
	f.death.kill = kill
	f.death.mu.Unlock()
	_, err := f.c.Pass(ctx, f.id)
	if ctx.Err() != nil {
		f.restart(t)
	} else if err != nil {
		t.Logf("a pass: %v", err)
	}
	if err := f.play(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (f *farm) until(t *testing.T, what string, fits func() bool) {
	t.Helper()
	for range 60 {
		if fits() {
			return
		}
		f.round(t)
	}
	groups, _ := f.db.NodeGroups(t.Context(), f.id)
	for _, g := range groups {
		t.Logf("%s %s %q", g.Name, g.Status, text(g.StatusReason))
	}
	t.Fatalf("not reached: %s\n%s", what, strings.Join(f.autoscaling.Objects(), "\n"))
}

func (f *farm) active(t *testing.T, id uuid.UUID) {
	t.Helper()
	f.until(t, "active", func() bool {
		g := f.now(t, id)
		return g.Status == openapi.NodeGroupStatusACTIVE && len(f.serve(g.Name)) == int(g.DesiredSize) && g.ShortSince == nil &&
			len(f.autoscaling.In("ovks-"+f.short+"-ng-"+g.Name, "Terminating:Wait")) == 0
	})
}

func (f *farm) gone(t *testing.T, id uuid.UUID) {
	t.Helper()
	f.until(t, "gone", func() bool { return f.now(t, id) == nil })
}

func (f *farm) serve(name string) map[uuid.UUID]string {
	return f.autoscaling.In("ovks-"+f.short+"-ng-"+name, "InService")
}

func (f *farm) any(t *testing.T, name string) uuid.UUID {
	t.Helper()
	for vm := range f.serve(name) {
		return vm
	}
	t.Fatal("no node")
	return uuid.Nil
}

func (f *farm) workers() map[uuid.UUID]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.api.workers)
}

func (f *farm) change(t *testing.T, id uuid.UUID, change func(*store.NodeGroup)) {
	t.Helper()
	if _, err := f.db.ChangeNodeGroup(t.Context(), id, admin, func(g *store.NodeGroup) error { change(g); return nil }); err != nil {
		t.Fatal(err)
	}
}

func (f *farm) deleteGroup(t *testing.T, id uuid.UUID, force bool) {
	t.Helper()
	if _, err := f.db.DeleteNodeGroup(t.Context(), id, admin, force); err != nil {
		t.Fatal(err)
	}
}

// event returns the last message of a reason, "" when there is none.
func (f *farm) event(t *testing.T, reason string) string {
	t.Helper()
	events, err := f.db.Store.Events(t.Context(), f.id, 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Reason == reason {
			return e.Message
		}
	}
	return ""
}

func TestNodeGroup(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	before := f.objects()
	f.forget()
	g := f.add(t, "default", 2)
	f.active(t, g.ID)
	want := []string{
		// this instance of the service looks at the target for the first time
		"create_launch_template", "create_group", "create_lifecycle_hook", "create_lifecycle_hook", "update_group",
		"complete_instance_lifecycle_action", "complete_instance_lifecycle_action",
	}
	if got := f.changes(); !slices.Equal(got, want) {
		t.Errorf("the changes are\n%s", strings.Join(got, "\n"))
	}
	groups, err := f.groups.Groups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	a := groups[slices.IndexFunc(groups, func(a autoscaling.Group) bool { return strings.HasSuffix(a.Name, "-ng-default") })]
	if a.MinSize != 1 || a.DesiredCapacity != 2 || a.MaxSize != 5 || (*a.Tags)["ovks:cluster-id"] != f.id.String() ||
		*a.NewInstancesProtectedFromScaleIn || len(*(*a.NetworkInterfaces)[0].SecurityGroupIds) != 1 || a.NamingTemplate != "prod-default" {
		t.Errorf("%+v", a)
	}
	vm := f.any(t, "default")
	if s := f.api.settings[vm]; s.Labels["pool"] != "default" || len(s.Taints) != 1 || len(f.api.revoked) != 3 {
		t.Errorf("%+v, %d tokens taken back", s, len(f.api.revoked))
	}
	if left, err := f.db.Nodes(t.Context(), f.id); err != nil || len(left) != 3 || slices.ContainsFunc(left, func(n store.Node) bool { return !n.KubernetesReady }) {
		t.Errorf("%v %+v", err, left)
	}
	f.quiet(t, f.id)

	f.change(t, g.ID, func(g *store.NodeGroup) { g.Labels, g.Taints = map[string]string{"pool": "new"}, nil })
	f.round(t)
	if s := f.api.settings[vm]; s.Labels["pool"] != "new" || len(s.Taints) != 0 || len(s.RetiredLabels) != 0 || len(s.RetiredTaints) != 1 {
		t.Errorf("%+v", s)
	}
	f.change(t, g.ID, func(g *store.NodeGroup) { g.Labels, g.DesiredSize = nil, 3 })
	f.active(t, g.ID)
	if s := f.api.settings[vm]; !slices.Equal(s.RetiredLabels, []string{"pool"}) {
		t.Errorf("%+v", s)
	}
	f.change(t, g.ID, func(g *store.NodeGroup) { g.DesiredSize = 1 })
	f.active(t, g.ID)
	if n := len(f.api.drained); n != 2 || len(f.workers()) != 1 {
		t.Errorf("%d nodes drained, %d left", n, len(f.workers()))
	}

	f.deleteGroup(t, g.ID, false)
	f.gone(t, g.ID)
	if n := len(f.api.drained); n != 3 || len(f.workers()) != 0 {
		t.Errorf("%d nodes drained, %d left", n, len(f.workers()))
	}
	after := f.objects()
	slices.Sort(before)
	slices.Sort(after)
	if !slices.Equal(before, after) {
		t.Errorf("left behind:\n%s", strings.Join(after, "\n"))
	}
	if f.event(t, "NodeGroupDeleted") == "" || f.event(t, "NodeGroupActive") == "" || f.event(t, "NodeDrainTimeout") != "" {
		t.Error(f.db.Events(t, f.id))
	}
	f.quiet(t, f.id)
}

// A node group can have another operating system than the control plane.
func TestOperatingSystemOfAGroup(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	debian := uuid.MustParse(f.engine.AddTemplate("debian"))
	if err := f.db.PutVersionImage(t.Context(), &store.KubernetesVersionImage{
		Version: "1.37", OS: "debian-13", Patch: "1.37.3", TemplateID: debian,
	}, admin); err != nil {
		t.Fatal(err)
	}
	f.active(t, f.add(t, "same", 1).ID)
	f.system = "debian-13"
	f.active(t, f.add(t, "other", 1).ID)
	templates, err := f.groups.LaunchTemplates(t.Context())
	if err != nil || len(templates) != 3 {
		t.Fatal(err, len(templates))
	}
	for _, template := range templates {
		want := f.template
		if strings.HasSuffix(template.Name, "-ng-other") {
			want = debian
		}
		versions, err := f.groups.LaunchTemplateVersions(t.Context(), template.ID)
		if err != nil || len(versions) != 1 || versions[0].TemplateID != want {
			t.Errorf("%s: %v %+v", template.Name, err, versions)
		}
	}
	// it is the one of the control plane
	if v := f.row(t, f.id).PlatformVersion; *v != "1.37.4" {
		t.Error(*v)
	}
}

// Back to the image of before while the nodes are being replaced: some have it still, and the
// replacement goes on. The group is not ready before that ends.
func TestUpgradeAndBack(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	g := f.add(t, "default", 2)
	f.active(t, g.ID)
	former := f.now(t, g.ID).TemplateID
	to := func(template uuid.UUID, patch string) {
		t.Helper()
		if err := f.db.PutVersionImage(t.Context(), &store.KubernetesVersionImage{Version: "1.37", OS: "rocky-9", Patch: patch, TemplateID: template}, admin); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.UpgradeNodeGroup(t.Context(), g.ID, admin); err != nil {
			t.Fatal(err)
		}
	}
	refreshes := func() []autoscaling.InstanceRefresh {
		groups, err := f.groups.Groups(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(groups, func(g autoscaling.Group) bool { return strings.HasSuffix(g.Name, "-ng-default") })
		list, err := f.groups.InstanceRefreshes(t.Context(), groups[i].ID)
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	to(uuid.MustParse(f.engine.AddTemplate("newer")), "1.37.5")
	f.until(t, "being replaced", func() bool { return len(refreshes()) == 1 })
	to(former, "1.37.4")
	f.until(t, "active", func() bool {
		if f.now(t, g.ID).Status != openapi.NodeGroupStatusACTIVE {
			return false
		}
		for _, r := range refreshes() {
			if r.Status == autoscaling.InstanceRefreshStatusInProgress {
				t.Fatal("active, and its nodes are being replaced")
			}
		}
		return true
	})
	f.active(t, g.ID)
	f.quiet(t, f.id)
}

// The nodes keep their image until a user wants the new one; then all are replaced, none of the
// control plane is.
func TestUpgradeOfAGroup(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	g := f.add(t, "default", 2)
	f.active(t, g.ID)
	before, masters := f.serve("default"), f.autoscaling.In("ovks-"+f.short+"-control-plane", "InService")
	newer := uuid.MustParse(f.engine.AddTemplate("newer"))
	if err := f.db.PutVersionImage(t.Context(), &store.KubernetesVersionImage{
		Version: "1.37", OS: "rocky-9", Patch: "1.37.5", TemplateID: newer,
	}, admin); err != nil {
		t.Fatal(err)
	}
	f.quiet(t, f.id)
	if !maps.Equal(before, f.serve("default")) {
		t.Error("the nodes were replaced without being asked to")
	}

	if _, err := f.db.UpgradeNodeGroup(t.Context(), g.ID, admin); err != nil {
		t.Fatal(err)
	}
	f.until(t, "updating", func() bool { return f.now(t, g.ID).Status == openapi.NodeGroupStatusUPDATING })
	// the last of them has a pod that stays for a while
	for vm := range before {
		f.api.pods[vm] = []string{"shop/db-0"}
	}
	f.until(t, "all but one gone", func() bool {
		var left []uuid.UUID
		for vm := range before {
			if f.autoscaling.Exists(vm) {
				left = append(left, vm)
			}
		}
		if len(left) == 2 {
			for _, vm := range left {
				if f.api.drained[vm] {
					delete(f.api.pods, vm)
				}
			}
			return false
		}
		return len(left) == 1 && f.api.drained[left[0]]
	})
	f.round(t)
	if status := f.now(t, g.ID).Status; status != openapi.NodeGroupStatusUPDATING {
		t.Errorf("%s while a former node is being emptied", status)
	}
	clear(f.api.pods)
	f.active(t, g.ID)
	for vm := range before {
		if f.autoscaling.Exists(vm) {
			t.Errorf("%s is still there", vm)
		}
	}
	if n := len(f.api.drained); n != 2 {
		t.Errorf("%d nodes drained", n)
	}
	if !maps.Equal(masters, f.autoscaling.In("ovks-"+f.short+"-control-plane", "InService")) {
		t.Error("the control plane was replaced")
	}
	// a node is Ready before it is in service: nothing is left to wait for
	groups, err := f.groups.Groups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range groups {
		refreshes, err := f.groups.InstanceRefreshes(t.Context(), group.ID)
		if err != nil || strings.HasSuffix(group.Name, "-ng-default") != (len(refreshes) == 1) || len(refreshes) > 0 && refreshes[0].Preferences.InstanceWarmup != 0 {
			t.Errorf("%s: %+v %v", group.Name, refreshes, err)
		}
	}
	templates, err := f.groups.LaunchTemplates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, template := range templates {
		versions, err := f.groups.LaunchTemplateVersions(t.Context(), template.ID)
		if err != nil {
			t.Fatal(err)
		}
		has := slices.ContainsFunc(versions, func(v autoscaling.LaunchTemplateVersion) bool { return v.TemplateID == newer })
		if has != strings.HasSuffix(template.Name, "-ng-default") {
			t.Errorf("%s: %+v", template.Name, versions)
		}
	}
	f.quiet(t, f.id)
}

// All nodes have the operating system of the cluster, whatever the default one is.
func TestOperatingSystem(t *testing.T) {
	t.Parallel()
	w := start(t)
	debian := uuid.MustParse(w.engine.AddTemplate("debian"))
	if err := w.db.PutVersionImage(t.Context(), &store.KubernetesVersionImage{
		Version: "1.37", OS: "debian-13", Patch: "1.37.3", TemplateID: debian,
	}, "admin@internal"); err != nil {
		t.Fatal(err)
	}
	w.os = "debian-13"
	f := newFarm(t, w)
	f.active(t, f.add(t, "default", 1).ID)
	templates, err := f.groups.LaunchTemplates(t.Context())
	if err != nil || len(templates) != 2 {
		t.Fatal(err, len(templates))
	}
	for _, template := range templates {
		versions, err := f.groups.LaunchTemplateVersions(t.Context(), template.ID)
		if err != nil || len(versions) != 1 || versions[0].TemplateID != debian {
			t.Errorf("%s: %v %+v", template.Name, err, versions)
		}
	}
	if v := f.row(t, f.id).PlatformVersion; *v != "1.37.3" {
		t.Error(*v)
	}
}

// The service may die at any call while a node group is made or deleted.
func TestNodeGroupKilledAtEveryCall(t *testing.T) {
	const shards = 2
	for _, name := range []string{"create", "delete"} {
		for _, after := range []bool{true, false} {
			for shard := range shards {
				t.Run(fmt.Sprintf("%s/%t/%d", name, after, shard), func(t *testing.T) {
					t.Parallel()
					f := startFarm(t)
					before := len(f.objects())
					f.death.after = after
					mortal := func(n int, do func()) bool {
						f.death.mu.Lock()
						f.death.left = n
						f.death.mu.Unlock()
						do()
						f.death.mu.Lock()
						defer f.death.mu.Unlock()
						survived := f.death.left > 0
						f.death.left = 0
						return survived
					}
					for n := shard + 1; ; n += shards {
						f.restart(t)
						g := f.add(t, "default", 1)
						create, remove := 0, 0
						if name == "create" {
							create = n
						} else {
							remove = n
						}
						created := mortal(create, func() { f.active(t, g.ID) })
						if got := len(f.objects()); got != before+3 {
							t.Fatalf("call %d: %d objects, not %d:\n%s", n, got, before+3, strings.Join(f.objects(), "\n"))
						}
						f.deleteGroup(t, g.ID, false)
						deleted := mortal(remove, func() { f.gone(t, g.ID) })
						if got := len(f.objects()); got != before || len(f.workers()) > 0 {
							t.Fatalf("call %d: left behind: %d nodes,\n%s", n, len(f.workers()), strings.Join(f.objects(), "\n"))
						}
						if created || deleted {
							if n < 15 {
								t.Errorf("only %d calls", n)
							}
							t.Logf("less than %d calls", n)
							return
						}
					}
				})
			}
		}
	}
}

func TestWorkerDoesNotJoin(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	f.silent = true
	g := f.add(t, "default", 1)
	name := "ovks-" + f.short + "-ng-default"
	f.until(t, "a VM waits", func() bool { return len(f.autoscaling.Waiting(name)) == 1 })
	first := slices.Collect(maps.Keys(f.autoscaling.Waiting(name)))[0]
	// the time counts from when the service sees it: created_at has the time zone of another database
	f.round(t)
	f.advance(joinTimeout - time.Minute)
	f.round(t)
	if !f.autoscaling.Exists(first) || f.event(t, "NodeBootstrapTimeout") != "" {
		t.Fatal("given up too early")
	}
	f.advance(2 * time.Minute)
	f.silent = false
	f.until(t, "it is replaced", func() bool { return !f.autoscaling.Exists(first) })
	if message := f.event(t, "NodeBootstrapTimeout"); !strings.Contains(message, "has not asked for its configuration") {
		t.Error(message)
	}
	f.active(t, g.ID)

	// one whose host fails is not waited for
	f.silent = true
	f.change(t, g.ID, func(g *store.NodeGroup) { g.DesiredSize = 2 })
	f.until(t, "a VM waits", func() bool { return len(f.autoscaling.Waiting(name)) == 1 })
	fallen := slices.Collect(maps.Keys(f.autoscaling.Waiting(name)))[0]
	f.engine.SetVMStatus(fallen.String(), "down")
	f.silent = false
	f.until(t, "it is replaced", func() bool { return !f.autoscaling.Exists(fallen) })
	f.active(t, g.ID)
	if message := f.event(t, "NodeDown"); message == "" {
		t.Error("it is not told")
	}
	f.change(t, g.ID, func(g *store.NodeGroup) { g.DesiredSize = 1 })
	f.active(t, g.ID)

	// one that fails says so itself
	f.breaks = 1
	f.change(t, g.ID, func(g *store.NodeGroup) { g.DesiredSize = 2 })
	f.active(t, g.ID)
	if message := f.event(t, "NodeBootstrapFailed"); !strings.Contains(message, "no disk space") {
		t.Error(message)
	}
	if nodes, err := f.db.Nodes(t.Context(), f.id); err != nil || len(nodes) != 3 {
		t.Errorf("%v, %d nodes", err, len(nodes))
	}

	// nobody can join: the group says so
	f.silent = true
	f.change(t, g.ID, func(g *store.NodeGroup) { g.DesiredSize = 3 })
	f.round(t)
	f.advance(shortTimeout + time.Minute)
	f.round(t)
	if g := f.now(t, g.ID); g.Status != openapi.NodeGroupStatusDEGRADED || text(g.StatusReason) != "Only 2 of 3 nodes are ready" || f.event(t, "NodeGroupDegraded") == "" {
		t.Errorf("%s %q", g.Status, text(g.StatusReason))
	}
	f.silent = false
	f.active(t, g.ID)
	if g := f.now(t, g.ID); g.StatusReason != nil {
		t.Error(*g.StatusReason)
	}
}

// A PodDisruptionBudget holds the pods: the node waits for them, and the VM for the node.
func TestDrainTakesLong(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	f.settings.Nodes.DrainTimeout = 3 * time.Hour
	f.restart(t)
	g := f.add(t, "default", 2)
	f.active(t, g.ID)
	hold := func(pods ...string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for vm := range f.api.workers {
			f.api.pods[vm] = pods
		}
	}
	hold("shop/db-0")
	f.deleteGroup(t, g.ID, false)
	name := "ovks-" + f.short + "-ng-default"
	f.until(t, "both leave", func() bool { return len(f.autoscaling.In(name, "Terminating:Wait")) == 2 })
	vm := slices.Collect(maps.Keys(f.autoscaling.In(name, "Terminating:Wait")))[0]
	before := f.autoscaling.Action(vm).ExpiresAt
	f.round(t)
	if got := f.autoscaling.Action(vm).ExpiresAt; !got.Equal(before) || len(f.workers()) != 2 {
		t.Errorf("extended to %s from %s, %d nodes", got, before, len(f.workers()))
	}
	f.advance(90 * time.Minute)
	f.round(t)
	if got := f.autoscaling.Action(vm).ExpiresAt; !got.After(before) {
		t.Error("not extended")
	}
	f.advance(80 * time.Minute) // later than the hook alone would wait
	f.round(t)
	if len(f.autoscaling.In(name, "Terminating:Wait")) != 2 || len(f.workers()) != 2 || f.now(t, g.ID) == nil {
		t.Fatal("it did not wait")
	}
	hold()
	f.gone(t, g.ID)
	if f.event(t, "NodeDrainTimeout") != "" {
		t.Error("an event without a reason")
	}

	g = f.add(t, "second", 1)
	f.active(t, g.ID)
	hold("shop/db-0")
	f.deleteGroup(t, g.ID, false)
	f.round(t)
	f.round(t)
	f.advance(3*time.Hour - time.Minute)
	f.round(t)
	if len(f.workers()) != 1 {
		t.Fatal("given up too early")
	}
	f.advance(2 * time.Minute)
	f.gone(t, g.ID)
	if message := f.event(t, "NodeDrainTimeout"); !strings.Contains(message, "shop/db-0") {
		t.Error(message)
	}
}

// The node of a dead VM stays until Kubernetes has let go of its volumes.
func TestDeadNodeWithVolumes(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	g := f.add(t, "default", 2)
	f.active(t, g.ID)
	hold := func(vm uuid.UUID, holds bool) (name string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		name = f.api.workers[vm]
		f.api.holds[name], f.api.asked = holds, nil
		return name
	}
	asked := func(name string) func() bool {
		return func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return slices.Contains(f.api.asked, name)
		}
	}
	stopped := f.any(t, "default")
	name := hold(stopped, true)
	f.engine.SetVMStatus(stopped.String(), "down")
	f.autoscaling.SetUnhealthy(stopped)
	f.until(t, "its volumes are asked for", asked(name))
	f.round(t)
	if f.workers()[stopped] == "" || !f.autoscaling.Exists(stopped) {
		t.Error("the VM or its node is gone before its volumes")
	}
	hold(stopped, false)
	f.until(t, "it is replaced", func() bool { return !f.autoscaling.Exists(stopped) && f.workers()[stopped] == "" })
	f.active(t, g.ID)

	lost := f.any(t, "default")
	name = hold(lost, true)
	f.autoscaling.Lose(lost)
	f.until(t, "its volumes are asked for", asked(name))
	f.round(t)
	if f.workers()[lost] == "" {
		t.Error("the node is gone before its volumes")
	}
	f.mu.Lock()
	f.api.holds = map[string]bool{}
	f.mu.Unlock()
	f.until(t, "it is gone", func() bool { return f.workers()[lost] == "" })
}

// autoscaling keeps an unhealthy VM until another one works. A dead one does not keep its pods so long.
func TestDeadNodeBeforeItsReplacement(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	g := f.add(t, "default", 2)
	f.active(t, g.ID)
	vm := f.any(t, "default")
	f.autoscaling.SetHealth(vm, autoscaling.InstanceHealthStatusUnhealthy)
	f.round(t)
	f.mu.Lock()
	f.api.silent[vm] = true
	f.mu.Unlock()
	f.round(t)
	if f.workers()[vm] == "" {
		t.Error("it runs, only its kubelet does not report")
	}
	f.engine.SetVMStatus(vm.String(), "down")
	f.until(t, "its node is gone", func() bool { return f.workers()[vm] == "" })
	if !f.autoscaling.Exists(vm) {
		t.Error("the VM belongs to autoscaling")
	}
	f.round(t)
}

// The service does not use the floating IP: it has to look whether the users still have it.
func TestFloatingIPMissing(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	f.round(t)
	told := func(what string) func() bool {
		return func() bool {
			message := f.issue(t, openapi.HealthIssueCodeFloatingIPMissing)
			return what == "" && message == "" || what != "" && strings.Contains(message, what)
		}
	}
	if !told("")() {
		t.Fatal(f.row(t, f.id).Issues)
	}
	back := f.ovn.LoseFloatingIPs()
	f.until(t, "it is told", told("is gone. Create it again with the same address"))
	if f.event(t, "FloatingIPMissing") == "" {
		t.Error("no event")
	}
	back(false)
	f.until(t, "it leads nowhere", told("leads nowhere"))
	back(true)
	f.until(t, "it is fine", told(""))
	// the new one is known by its description
	f.remove(t, f.id)
	f.until(t, "the cluster is gone", func() bool { return f.row(t, f.id) == nil })
	f.empty(t)
}

// The port of a VM that is stopped stays: the VM may be started again. Also when somebody has renamed it.
func TestStoppedVMKeepsItsPort(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	g := f.add(t, "default", 2)
	f.active(t, g.ID)
	worker, master := f.any(t, "default"), f.master(t, f.id)
	f.ovn.Stop(worker.String())
	f.ovn.Stop(master.String())
	f.engine.Launch(master.String(), "renamed")
	for range 3 {
		f.round(t)
		f.advance(strayAfter + time.Second)
	}
	f.round(t)
	if n := f.ovn.Stranded(); n != 2 {
		t.Errorf("%d of 2 ports are left", n)
	}
}

// A VM that does not run or is gone takes its node with it, whatever its pods do.
func TestVMGone(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	g := f.add(t, "default", 2)
	f.active(t, g.ID)
	stopped := f.any(t, "default")
	f.mu.Lock()
	f.api.pods[stopped] = []string{"shop/db-0"}
	f.mu.Unlock()
	f.engine.SetVMStatus(stopped.String(), "down")
	f.autoscaling.SetUnhealthy(stopped)
	f.until(t, "the one that is down is replaced", func() bool { return !f.autoscaling.Exists(stopped) })
	if f.workers()[stopped] != "" || f.event(t, "NodeDrainTimeout") != "" {
		t.Error("its node is still there, or was waited for")
	}
	f.active(t, g.ID)

	lost := f.any(t, "default")
	f.autoscaling.Lose(lost)
	f.active(t, g.ID)
	f.round(t)
	nodes, err := f.db.Nodes(t.Context(), f.id)
	if err != nil || len(nodes) != 3 || f.workers()[lost] != "" || len(f.workers()) != 2 {
		t.Errorf("%v, %d nodes, %v", err, len(nodes), f.workers())
	}

	// nothing is concluded from an engine that does not answer
	lost = f.any(t, "default")
	f.autoscaling.Lose(lost)
	f.engine.Fail("getVm", slices.Repeat([]fake.Fault{fake.Status(http.StatusServiceUnavailable)}, 3)...)
	_ = f.pass(t, f.c, f.id)
	if f.workers()[lost] == "" {
		t.Error("deleted without knowing")
	}
	f.until(t, "it is gone", func() bool { return f.workers()[lost] == "" })

	f.active(t, g.ID)
	drained := len(f.api.drained)
	f.deleteGroup(t, g.ID, true)
	f.gone(t, g.ID)
	f.round(t)
	if len(f.api.drained) != drained || len(f.workers()) > 0 {
		t.Errorf("force: %d drained, %v left", len(f.api.drained)-drained, f.workers())
	}
}

func TestNodeSize(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	g := f.add(t, "default", 2)
	f.active(t, g.ID)
	old := f.serve("default")
	f.change(t, g.ID, func(g *store.NodeGroup) { g.CPU = 4 })
	f.round(t)
	if s := f.now(t, g.ID).Status; s != openapi.NodeGroupStatusUPDATING {
		t.Errorf("%s", s)
	}
	f.active(t, g.ID)
	for vm := range f.serve("default") {
		if old[vm] != "" {
			t.Error("a node of the former size")
		}
	}
	if len(f.api.drained) != 2 {
		t.Errorf("%d drained", len(f.api.drained))
	}
	f.quiet(t, f.id)

	count := func() (n int) {
		for _, c := range f.changes() {
			if c == "start_instance_refresh" {
				n++
			}
		}
		return n
	}
	f.change(t, g.ID, func(g *store.NodeGroup) { g.MemoryGB = 8 })
	_ = f.pass(t, f.c, f.id)
	f.autoscaling.FailRefreshes("no host has the memory")
	_ = f.pass(t, f.c, f.id)
	_ = f.pass(t, f.c, f.id)
	if g := f.now(t, g.ID); g.Status != openapi.NodeGroupStatusDEGRADED || !strings.Contains(text(g.StatusReason), "no host has the memory") || count() != 1 {
		t.Errorf("%s %q, %d refreshes", g.Status, text(g.StatusReason), count())
	}
	// another size does not wait, the same one an hour
	f.change(t, g.ID, func(g *store.NodeGroup) { g.MemoryGB = 6 })
	_ = f.pass(t, f.c, f.id)
	f.autoscaling.FailRefreshes("again")
	_ = f.pass(t, f.c, f.id)
	if n := count(); n != 2 {
		t.Errorf("%d refreshes", n)
	}
	f.advance(refreshPause + time.Minute)
	_ = f.pass(t, f.c, f.id)
	if n := count(); n != 3 {
		t.Errorf("%d refreshes", n)
	}
	f.active(t, g.ID)

	// keys are for new nodes only
	if _, err := f.db.ChangeCluster(t.Context(), f.id, "admin@internal", func(c *store.Cluster) { c.SSHAuthorizedKeys = []string{} }); err != nil {
		t.Fatal(err)
	}
	f.forget()
	f.round(t)
	if got := f.changes(); !slices.Equal(got, []string{"create_launch_template_version", "create_launch_template_version"}) {
		t.Errorf("%v", got)
	}
}

func TestNodeGroupRefused(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	f.autoscaling.Fail("create_group", fake.Status(http.StatusUnprocessableEntity))
	g := f.add(t, "default", 1)
	_ = f.pass(t, f.c, f.id)
	if g := f.now(t, g.ID); g.Status != openapi.NodeGroupStatusFAILED || g.StatusReason == nil || f.event(t, "NodeGroupRefused") == "" {
		t.Errorf("%s %q", g.Status, text(g.StatusReason))
	}
	if s := f.row(t, f.id).Status; s != openapi.ClusterStatusACTIVE {
		t.Errorf("the cluster is %s", s)
	}
	f.change(t, g.ID, func(g *store.NodeGroup) { g.CPU = 1 })
	if s := f.now(t, g.ID).Status; s != openapi.NodeGroupStatusCREATING {
		t.Errorf("%s", s)
	}
	f.active(t, g.ID)

	// deleted by hand: a new one is for the user to ask for
	groups, err := f.groups.Groups(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range groups {
		if strings.HasSuffix(a.Name, "-ng-default") {
			if err := f.groups.DeleteGroup(t.Context(), a.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.until(t, "it is noticed", func() bool { return strings.Contains(text(f.now(t, g.ID).StatusReason), "was deleted") })
	f.deleteGroup(t, g.ID, false)
	f.gone(t, g.ID)
	f.until(t, "its nodes are gone", func() bool { return len(f.workers()) == 0 })
	f.active(t, f.add(t, "default", 1).ID)

	// with its cluster it goes at once
	f.remove(t, f.id)
	f.drive(t, f.id, "")
	f.empty(t)
}

// The cluster configuration profile may be made smaller later: the group says so, keeps what it can have
// and does not quarrel with autoscaling about its size.
func TestNodeGroupLargerThanTheProfile(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	// more than the control plane has: that would lose its only VM
	f.autoscaling.CPUMax = 7
	g := f.add(t, "default", 3)
	f.change(t, g.ID, func(g *store.NodeGroup) { g.CPU = 8 })
	limited := func() bool { return strings.Contains(text(f.now(t, g.ID).StatusReason), "allows a group") }
	f.until(t, "nothing fits", limited)
	f.autoscaling.CPUMax = 23
	f.until(t, "two nodes work", func() bool {
		return len(f.workers()) == 2 && f.now(t, g.ID).Status == openapi.NodeGroupStatusDEGRADED && limited()
	})
	for range 3 {
		f.round(t)
		groups, err := f.groups.Groups(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range groups {
			if strings.HasSuffix(a.Name, "-ng-default") && a.DesiredCapacity != 2 {
				t.Errorf("it asks for %d", a.DesiredCapacity)
			}
		}
	}
	f.autoscaling.CPUMax = 100
	f.active(t, g.ID)
	if n := len(f.workers()); n != 3 {
		t.Errorf("%d nodes", n)
	}
}

// The only VM with the data of the cluster is not let go.
func TestControlPlaneLeaves(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	// made before there were data disks
	if err := f.db.Rows.WithContext(t.Context()).Where("kind = ?", store.ResourceDataDisk).Delete(&store.Resource{}).Error; err != nil {
		t.Fatal(err)
	}
	group := "ovks-" + f.short + "-control-plane"
	vm := slices.Collect(maps.Keys(f.autoscaling.In(group, "InService")))[0]
	f.autoscaling.SetUnhealthy(vm)
	f.autoscaling.Pass()
	for range 5 {
		f.advance(90 * time.Minute)
		f.round(t)
	}
	if len(f.autoscaling.In(group, "Terminating:Wait")) != 1 {
		t.Error("it was let go")
	}
	if replacements := f.autoscaling.Waiting(group); len(replacements) != 1 {
		t.Errorf("%v: a second member of etcd", replacements)
	}
	if issues := f.row(t, f.id).Issues; !slices.ContainsFunc(issues, func(i openapi.HealthIssue) bool {
		return i.Code == openapi.HealthIssueCodeControlPlaneUnhealthy && strings.Contains(i.Message, "prod-cp-")
	}) {
		t.Errorf("%+v", issues)
	}
}

// A message, or a user, has the cluster looked at at once; otherwise it is a minute.
func TestTouched(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	c := f.controller(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.Run(ctx) }()
	defer func() { cancel(); <-done }()
	wait := func(what string, fits func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !fits(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("not in time: %s\n%s", what, f.logs)
			}
			if err := f.play(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	calls := func() int { return len(f.autoscaling.Calls()) }
	still := func() {
		t.Helper()
		wait("nothing to do", func() bool {
			before := calls()
			time.Sleep(200 * time.Millisecond)
			return calls() == before
		})
	}
	g := f.add(t, "default", 1)
	wait("the group is active", func() bool { return f.now(t, g.ID).Status == openapi.NodeGroupStatusACTIVE })
	still()
	resources, err := f.db.Resources(t.Context(), f.id)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range resources {
		if r.Kind == store.ResourceAutoscalingGroup {
			before := calls()
			if known, err := f.db.TouchGroup(t.Context(), uuid.MustParse(*r.ExternalID)); err != nil || !known {
				t.Fatal(err, known)
			}
			wait("a pass", func() bool { return calls() > before })
			still()
		}
	}
	if known, err := f.db.TouchGroup(t.Context(), uuid.New()); err != nil || known {
		t.Error(err, known)
	}
}

// The nodes a cluster-autoscaler has chosen go, and no others: however often the service dies.
func TestChosenNodesGo(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	g := f.add(t, "g", 4)
	f.change(t, g.ID, func(g *store.NodeGroup) { g.Autoscaling = true })
	f.active(t, g.ID)
	before := f.serve("g")
	chosen := slices.Sorted(maps.Keys(maps.Collect(func(yield func(string, bool) bool) {
		for vm := range before {
			if !yield(vm.String(), true) {
				return
			}
		}
	})))[:2]
	vms := []uuid.UUID{uuid.MustParse(chosen[0]), uuid.MustParse(chosen[1])}
	if err := f.db.RemoveNodes(t.Context(), g.ID, vms); err != nil {
		t.Fatal(err)
	}
	f.until(t, "forgotten", func() bool { return len(f.now(t, g.ID).Leaving) == 0 })
	f.active(t, g.ID)
	after := f.serve("g")
	for vm := range before {
		if _, stays := after[vm]; stays == slices.Contains(vms, vm) {
			t.Errorf("%s: %t", vm, stays)
		}
	}
	if len(after) != 2 || len(f.api.drained) != 2 {
		t.Errorf("%d nodes, %d drained", len(after), len(f.api.drained))
	}
	// one goes and one comes at the same time
	last := f.any(t, "g")
	if err := f.db.RemoveNodes(t.Context(), g.ID, []uuid.UUID{last}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.ScaleNodeGroup(t.Context(), g.ID, 1); err != nil {
		t.Fatal(err)
	}
	f.until(t, "replaced", func() bool { return len(f.now(t, g.ID).Leaving) == 0 })
	f.active(t, g.ID)
	if now := f.serve("g"); len(now) != 2 || now[last] != "" {
		t.Errorf("%v", now)
	}
	f.quiet(t, f.id)
}

// The engine makes a VM and does not start it: there is no room on the hosts.
func TestEngineStartsNoVM(t *testing.T) {
	t.Parallel()
	const fault = "Cannot run VM. There is no host that satisfies current scheduling constraints. See below for details:, " +
		"The host one did not satisfy internal filter CPUOverloaded because its CPU is too loaded."
	const told = "There is no host that satisfies current scheduling constraints. See below for details: The host one did not satisfy"
	f := startFarm(t)
	g := f.add(t, "workers", 1)
	f.active(t, g.ID)
	f.engine.CannotRun(fault)
	f.change(t, g.ID, func(g *store.NodeGroup) { g.DesiredSize = 2 })
	f.until(t, "a VM is there", func() bool { return len(f.autoscaling.In("ovks-"+f.short+"-ng-workers", "Pending")) == 1 })
	f.round(t)
	if row := f.now(t, g.ID); row.StatusReason != nil {
		t.Errorf("told too early: %s", *row.StatusReason)
	}
	f.advance(notStarted + time.Second)
	f.until(t, "the group tells why", func() bool {
		row := f.now(t, g.ID)
		return row.Status == openapi.NodeGroupStatusDEGRADED && strings.Contains(text(row.StatusReason), told)
	})
	// the last reason stays as long as nodes are missing and there is no other
	f.silent = true
	f.engine.CannotRun("")
	f.round(t)
	f.advance(shortTimeout + time.Minute)
	f.round(t)
	if row := f.now(t, g.ID); !strings.Contains(text(row.StatusReason), told) {
		t.Errorf("no longer told: %q", text(row.StatusReason))
	}
	f.silent = false
	f.active(t, g.ID)
	if row := f.now(t, g.ID); row.StatusReason != nil {
		t.Errorf("still told: %s", *row.StatusReason)
	}

	w := start(t)
	w.engine.CannotRun(fault)
	id, c := w.cluster(t, "prod"), w.controller(t)
	for range 3 {
		_ = w.pass(t, c, id)
		w.autoscaling.Pass()
	}
	c.now = func() time.Time { return time.Now().Add(notStarted + time.Second) }
	_ = w.pass(t, c, id)
	if s := w.step(t, id, openapi.ClusterStepNameControlPlaneInit); !strings.Contains(text(s.Message), told) {
		t.Errorf("%s %q", s.State, text(s.Message))
	}
}

func TestEngineMakesNoVM(t *testing.T) {
	t.Parallel()
	const fault = "[Cannot add VM. Low disk space on Storage Domain data.]"
	f := startFarm(t)
	g := f.add(t, "workers", 1)
	f.active(t, g.ID)
	f.autoscaling.Refuse(fault)
	f.change(t, g.ID, func(g *store.NodeGroup) { g.DesiredSize = 2 })
	f.until(t, "the group tells why", func() bool {
		row := f.now(t, g.ID)
		return row.Status == openapi.NodeGroupStatusDEGRADED &&
			text(row.StatusReason) == "The engine makes no VM: Cannot add VM. Low disk space on Storage Domain data."
	})
	if message := f.event(t, "NodeGroupDegraded"); !strings.Contains(message, "Low disk space") {
		t.Errorf("event %q", message)
	}
	f.autoscaling.Refuse("")
	f.active(t, g.ID)

	w := start(t)
	w.autoscaling.Refuse(fault)
	id, c := w.cluster(t, "prod"), w.controller(t)
	for range 10 {
		_ = w.pass(t, c, id)
		w.autoscaling.Pass()
	}
	if s := w.step(t, id, openapi.ClusterStepNameControlPlaneInit); !strings.Contains(text(s.Message), "Low disk space") {
		t.Errorf("%s %q", s.State, text(s.Message))
	}
	w.autoscaling.Refuse("")
	w.drive(t, id, openapi.ClusterStatusACTIVE)
}
