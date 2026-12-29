package controller

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// master is the control plane VM in service.
func (w *world) master(t *testing.T, id uuid.UUID) uuid.UUID {
	t.Helper()
	all := slices.Collect(maps.Keys(w.autoscaling.In("ovks-"+id.String()[:8]+"-control-plane", "InService")))
	if len(all) != 1 {
		t.Fatalf("%d control plane VMs", len(all))
	}
	return all[0]
}

// offer puts an image of 1.37 or a later version into the catalog.
func (w *world) offer(t *testing.T, version, patch string) uuid.UUID {
	t.Helper()
	template := uuid.MustParse(w.engine.AddTemplate("ovks-" + patch))
	image := store.KubernetesVersionImage{Version: version, OS: "rocky-9", Patch: patch, TemplateID: template}
	var err error
	if version == "1.37" {
		err = w.db.PutVersionImage(t.Context(), &image, admin)
	} else {
		err = w.db.AddVersion(t.Context(), &store.KubernetesVersion{
			Version: version, Status: openapi.KubernetesVersionStatusAvailable, DefaultOS: "rocky-9", Images: []store.KubernetesVersionImage{image},
		}, admin)
	}
	if err != nil {
		t.Fatal(err)
	}
	return template
}

// whole checks that the new control plane has the data, and nothing is left of the one before.
func (f *farm) whole(t *testing.T, before uuid.UUID) {
	t.Helper()
	now := f.master(t, f.id)
	if now == before {
		t.Error("the VM is the same")
	}
	disks := f.engine.Disks()
	if len(disks) != 1 || disks[dataDiskID(f.id)].VM != now.String() {
		t.Errorf("the disks: %+v", disks)
	}
	f.until(t, "only the new node is there", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		_, has := f.api.masters[now]
		return has && len(f.api.masters) == 1
	})
	if issues := f.row(t, f.id).Issues; len(issues) > 0 {
		t.Errorf("%+v", issues)
	}
}

func TestDataDisk(t *testing.T) {
	t.Parallel()
	for kind, sparse := range map[string]bool{"nfs": true, "iscsi": false} {
		w := start(t)
		w.engine.SetTemplateDomain(kind)
		id := w.cluster(t, "prod")
		w.drive(t, id, openapi.ClusterStatusACTIVE)
		disk := w.engine.Disks()[dataDiskID(id)]
		if disk.Format != "raw" || disk.Sparse != sparse || disk.Size != dataDiskSize || disk.VM != w.master(t, id).String() ||
			!strings.Contains(disk.Description, "do not delete") {
			t.Errorf("%s: %+v", kind, disk)
		}
	}
}

// ovirt-autoscaling replaces the VM when it is down: the next one goes on with the data.
func TestControlPlaneIsReplaced(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	g := f.add(t, "default", 1)
	f.active(t, g.ID)
	workers, before := f.serve("default"), f.master(t, f.id)
	f.autoscaling.SetUnhealthy(before)
	f.autoscaling.Pass()
	f.until(t, "it is told", func() bool {
		return slices.ContainsFunc(f.row(t, f.id).Issues, func(i openapi.HealthIssue) bool {
			return i.Code == openapi.HealthIssueCodeControlPlaneUnhealthy && strings.Contains(i.Message, "the data is kept")
		})
	})
	f.until(t, "another one is there", func() bool {
		all := f.autoscaling.In("ovks-"+f.short+"-control-plane", "InService")
		_, old := all[before]
		return len(all) == 1 && !old && len(f.row(t, f.id).Issues) == 0
	})
	f.whole(t, before)
	if message := f.event(t, "ControlPlaneReplaced"); !strings.Contains(message, "goes on with the data") {
		t.Error(message)
	}
	f.quiet(t, f.id)
	if !maps.Equal(workers, f.serve("default")) {
		t.Error("the workers were replaced")
	}
	// the disk goes with the cluster
	f.remove(t, f.id)
	f.drive(t, f.id, "")
	f.empty(t)
}

func TestUpgradeOfTheControlPlane(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	g := f.add(t, "default", 1)
	f.active(t, g.ID)
	workers, before := f.serve("default"), f.master(t, f.id)
	template := f.offer(t, "1.38", "1.38.1")
	f.quiet(t, f.id)
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "1.38", admin); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.UpgradeNodeGroup(t.Context(), g.ID, admin); err == nil {
		t.Error("the kubelets would be newer than the API")
	}
	f.until(t, "the reason is told", func() bool { return strings.Contains(text(f.row(t, f.id).StatusReason), "another one takes its place") })
	if issues := f.row(t, f.id).Issues; len(issues) > 0 {
		t.Errorf("an upgrade is no problem: %+v", issues)
	}
	f.drive(t, f.id, openapi.ClusterStatusACTIVE)
	f.whole(t, before)
	row := f.row(t, f.id)
	if row.KubernetesVersion != "1.38" || text(row.PlatformVersion) != "1.38.1" || *row.TemplateID != template || row.StatusReason != nil {
		t.Errorf("%+v", row)
	}
	if message := f.event(t, "ClusterUpgraded"); !strings.Contains(message, "1.38.1") {
		t.Error(message)
	}
	f.quiet(t, f.id)
	if !maps.Equal(workers, f.serve("default")) {
		t.Error("the workers were replaced")
	}
	// and now they may follow
	if _, err := f.db.UpgradeNodeGroup(t.Context(), g.ID, admin); err != nil {
		t.Fatal(err)
	}
	f.active(t, g.ID)
	if now := f.now(t, g.ID); now.Patch != "1.38.1" || now.TemplateID != template {
		t.Errorf("%+v", now)
	}
}

// An upgrade that does not end is told, and goes on.
func TestUpgradeTakesLong(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	before := f.master(t, f.id)
	f.offer(t, "1.37", "1.37.5")
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "", admin); err != nil {
		t.Fatal(err)
	}
	// the first new VM breaks, the ones after it say nothing for a while
	f.breaks = 1
	f.until(t, "the VM broke", func() bool { return f.breaks == 0 })
	f.silent = true
	f.until(t, "the VM is gone", func() bool { return !f.autoscaling.Exists(before) })
	f.advance(upgradeTimeout + time.Minute)
	f.until(t, "it is told", func() bool {
		return slices.ContainsFunc(f.row(t, f.id).Issues, func(i openapi.HealthIssue) bool { return strings.Contains(i.Message, "is not done after 30 minutes") })
	})
	f.silent = false
	f.drive(t, f.id, openapi.ClusterStatusACTIVE)
	f.whole(t, before)
}

// No VM comes up with the new image: the administrator puts another one into the catalog.
func TestUpgradeToABrokenImage(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	before := f.master(t, f.id)
	f.offer(t, "1.37", "1.37.5")
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "", admin); err != nil {
		t.Fatal(err)
	}
	f.breaks = 1000
	f.until(t, "three VMs have failed", func() bool { return f.breaks <= 997 })
	good := f.offer(t, "1.37", "1.37.4")
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "", admin); err != nil {
		t.Fatal(err)
	}
	f.breaks = 0
	f.drive(t, f.id, openapi.ClusterStatusACTIVE)
	f.whole(t, before)
	if row := f.row(t, f.id); *row.TemplateID != good || *row.PlatformVersion != "1.37.4" {
		t.Errorf("%+v", row)
	}
}

// The service may die at any call of an upgrade.
func TestKilledWhileUpgrading(t *testing.T) {
	for _, after := range []bool{true, false} {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			t.Parallel()
			w := start(t)
			id := w.cluster(t, "prod")
			w.drive(t, id, openapi.ClusterStatusACTIVE)
			w.death.after = after
			for n := 1; ; n++ {
				before := w.master(t, id)
				w.offer(t, "1.37", "1.37.4")
				if _, err := w.db.UpgradeCluster(t.Context(), id, "", admin); err != nil {
					t.Fatal(err)
				}
				w.engine.ExpireTokens()
				survived := w.driveMortal(t, id, openapi.ClusterStatusACTIVE, n)
				now := w.master(t, id)
				if disk := w.engine.Disks()[dataDiskID(id)]; now == before || disk.VM != now.String() {
					t.Fatalf("call %d: the VM %s, the disk is at %s", n, now, disk.VM)
				}
				w.expect(t, id, false)
				if survived {
					if n < 20 {
						t.Errorf("only %d calls", n)
					}
					return
				}
			}
		})
	}
}
