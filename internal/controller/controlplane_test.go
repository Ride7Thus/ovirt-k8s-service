package controller

import (
	"errors"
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
	err := w.db.PutVersionImage(t.Context(), &image, admin)
	if errors.Is(err, store.ErrNotFound) {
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
	if len(disks) != 1 || disks[dataDiskID(f.id, f.row(t, f.id).DataGeneration)].VM != now.String() {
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
		disk := w.engine.Disks()[dataDiskID(id, 0)]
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

// The host of a VM that takes the place of another one fails: nobody waits for it until the hook times out.
func TestControlPlaneFallsWhileItStarts(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	before, group := f.master(t, f.id), "ovks-"+f.short+"-control-plane"
	f.silent = true
	f.autoscaling.SetUnhealthy(before)
	f.until(t, "another one starts", func() bool { return len(f.autoscaling.Waiting(group)) == 1 })
	next := slices.Collect(maps.Keys(f.autoscaling.Waiting(group)))[0]

	// nothing is concluded from an engine that does not answer
	f.engine.SetVMStatus(next.String(), "unknown")
	f.round(t)
	if !f.autoscaling.Exists(next) {
		t.Fatal("given up without knowing")
	}
	f.engine.SetVMStatus(next.String(), "down")
	f.silent = false
	f.until(t, "it is given up", func() bool { return !f.autoscaling.Exists(next) })
	f.until(t, "the third one works", func() bool {
		return len(f.autoscaling.In(group, "InService")) == 1 && len(f.row(t, f.id).Issues) == 0
	})
	f.whole(t, before)
	if message := f.event(t, "NodeDown"); !strings.Contains(message, "went down before it was a node") {
		t.Error(message)
	}
}

// A control plane VM that is deleted before it starts Kubernetes must not stay among the nodes.
func TestControlPlaneThatNeverStarted(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	master := f.master(t, f.id)
	lost := &store.Node{
		VMID: uuid.New(), ClusterID: f.id, Name: "prod-cp-lost", Role: openapi.NodeRoleControlPlane,
		BootstrapState: openapi.NodeBootstrapStateIssued, BootstrapKeyHash: []byte("key"),
	}
	f.db.Insert(t, lost)
	f.until(t, "it is forgotten", func() bool {
		nodes, err := f.db.Nodes(t.Context(), f.id)
		if err != nil {
			t.Fatal(err)
		}
		return !slices.ContainsFunc(nodes, func(n store.Node) bool { return n.VMID == lost.VMID })
	})
	if message := f.event(t, "NodeDeleted"); !strings.Contains(message, lost.Name) {
		t.Error(message)
	}
	if now := f.master(t, f.id); now != master {
		t.Errorf("the control plane is %s, and was %s", now, master)
	}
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
	f.mu.Lock()
	f.api.pods[before] = []string{"kube-system/coredns-1"}
	f.mu.Unlock()
	f.until(t, "the node is being emptied", func() bool {
		return strings.Contains(text(f.row(t, f.id).StatusReason), "it still has kube-system/coredns-1")
	})
	if !f.autoscaling.InService(before) {
		t.Error("the VM goes with its pods")
	}
	f.mu.Lock()
	delete(f.api.pods, before)
	f.mu.Unlock()
	f.until(t, "the reason is told", func() bool { return strings.Contains(text(f.row(t, f.id).StatusReason), "another one takes its place") })
	if issues := f.row(t, f.id).Issues; len(issues) > 0 {
		t.Errorf("an upgrade is no problem: %+v", issues)
	}
	data := dataDiskID(f.id, f.row(t, f.id).DataGeneration)
	f.engine.Snapshot(data, true)
	f.until(t, "the snapshot is told", func() bool { return strings.Contains(text(f.row(t, f.id).StatusReason), "is in a snapshot") })
	f.engine.Snapshot(data, false)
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

	// a pod that never leaves does not hold it back for ever
	before = f.master(t, f.id)
	f.mu.Lock()
	f.api.pods[before] = []string{"default/stubborn"}
	f.mu.Unlock()
	f.offer(t, "1.38", "1.38.2")
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "", admin); err != nil {
		t.Fatal(err)
	}
	f.until(t, "it waits", func() bool { return strings.Contains(text(f.row(t, f.id).StatusReason), "default/stubborn") })
	f.advance(controlPlaneDrain + time.Minute)
	f.until(t, "it goes on", func() bool { return f.row(t, f.id).Status == openapi.ClusterStatusACTIVE })
	f.whole(t, before)
}

// The cluster is backed up first, with the version it had.
func TestUpgradeWaitsForTheBackup(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	before := f.master(t, f.id)
	f.db.BackUpFirst = true
	f.offer(t, "1.38", "1.38.1")
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "1.38", admin); err != nil {
		t.Fatal(err)
	}
	pending := func() *store.Backup {
		t.Helper()
		rows, err := f.db.Backups(t.Context(), f.id)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			return nil
		}
		return &rows[0]
	}
	waits := func(reason string) {
		t.Helper()
		f.until(t, "it waits: "+reason, func() bool { return strings.Contains(text(f.row(t, f.id).StatusReason), reason) })
		if !f.autoscaling.Exists(before) {
			t.Fatal("the VM is gone")
		}
	}
	waits("is being backed up")
	row := pending()
	if row == nil || row.KubernetesVersion != "1.37" || row.Patch != "1.37.4" || row.Reason != openapi.BackupReasonUpgrade {
		t.Fatalf("%+v", row)
	}
	if err := f.db.SetBackupProblem(t.Context(), row, "the disk is full"); err != nil {
		t.Fatal(err)
	}
	waits("cannot be backed up: the disk is full")
	if issues := f.row(t, f.id).Issues; len(issues) != 1 || issues[0].Code != openapi.HealthIssueCodeBackupFailed {
		t.Errorf("%+v", issues)
	}
	if err := f.db.SetBackupDone(t.Context(), row, time.Now()); err != nil {
		t.Fatal(err)
	}
	f.drive(t, f.id, openapi.ClusterStatusACTIVE)
	f.whole(t, before)

	// without the API there is no backup, and the upgrade may be what helps
	before = f.master(t, f.id)
	f.offer(t, "1.38", "1.38.2")
	f.mu.Lock()
	f.api.down = true
	f.mu.Unlock()
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "", admin); err != nil {
		t.Fatal(err)
	}
	f.until(t, "the VM is gone", func() bool { return !f.autoscaling.Exists(before) })
	if row := pending(); row.Status != openapi.BackupStatusAVAILABLE {
		t.Errorf("it would have the wrong version: %+v", row)
	}
	f.mu.Lock()
	f.api.down = false
	f.mu.Unlock()
	f.drive(t, f.id, openapi.ClusterStatusACTIVE)
	f.whole(t, before)
}

type forgotten struct{ clusters []uuid.UUID }

func (f *forgotten) Forget(cluster uuid.UUID) error {
	f.clusters = append(f.clusters, cluster)
	if len(f.clusters) == 1 {
		return errors.New("permission denied")
	}
	return nil
}

func TestBackupsGoWithTheCluster(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	files := &forgotten{}
	f.c.Backups = files
	f.remove(t, f.id)
	f.until(t, "it is told", func() bool {
		return strings.Contains(text(f.row(t, f.id).StatusReason), "backups of the cluster cannot be deleted")
	})
	if _, err := f.c.Pass(t.Context(), f.id); err != nil || !slices.Equal(files.clusters, []uuid.UUID{f.id, f.id}) {
		t.Errorf("%v %v", err, files.clusters)
	}
	if _, err := f.db.Cluster(t.Context(), f.id); !errors.Is(err, store.ErrNotFound) {
		t.Error(err)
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
				if disk := w.engine.Disks()[dataDiskID(id, 0)]; now == before || disk.VM != now.String() {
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

// backup is one of the cluster as it is now, made some time ago.
func (w *world) backup(t *testing.T, id uuid.UUID) uuid.UUID {
	t.Helper()
	c, size, now := w.row(t, id), int64(1), time.Now()
	b := &store.Backup{
		ID: uuid.New(), ClusterID: id, Status: openapi.BackupStatusAVAILABLE, Reason: openapi.BackupReasonSchedule, KubernetesVersion: c.KubernetesVersion,
		Patch: *c.PlatformVersion, TemplateID: *c.TemplateID, DataBytes: &size, SHA256: []byte{1}, SizeBytes: &size, CreatedAt: now, FinishedAt: &now,
	}
	w.db.Insert(t, b)
	return b.ID
}

func TestRestore(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	g := f.add(t, "default", 2)
	f.active(t, g.ID)
	backup, image := f.backup(t, f.id), f.row(t, f.id).TemplateID
	f.offer(t, "1.38", "1.38.1")
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "1.38", admin); err != nil {
		t.Fatal(err)
	}
	f.drive(t, f.id, openapi.ClusterStatusACTIVE)

	before, late := f.master(t, f.id), f.any(t, "default")
	if _, err := f.db.RestoreCluster(t.Context(), f.id, backup, admin); err != nil {
		t.Fatal(err)
	}
	// one of the workers has joined after the backup
	f.until(t, "the VM is gone", func() bool { return !f.autoscaling.Exists(before) })
	f.mu.Lock()
	delete(f.api.workers, late)
	f.mu.Unlock()
	if len(f.engine.Disks()) != 2 {
		t.Errorf("the old data goes too early: %+v", f.engine.Disks())
	}
	f.drive(t, f.id, openapi.ClusterStatusACTIVE)
	f.whole(t, before)
	row := f.row(t, f.id)
	if row.KubernetesVersion != "1.37" || *row.PlatformVersion != "1.37.4" || *row.TemplateID != *image || row.RestoreID != nil || row.DataGeneration != 1 {
		t.Errorf("%+v", row)
	}
	if message := f.event(t, "ClusterRestored"); !strings.Contains(message, "1.37.4") {
		t.Error(message)
	}
	f.active(t, g.ID)
	f.until(t, "another worker is there", func() bool {
		serve := f.serve("default")
		return len(serve) == 2 && serve[late] == "" && len(f.workers()) == 2
	})
	f.quiet(t, f.id)

	// the VM is lost later: the same data goes on
	before = f.master(t, f.id)
	f.autoscaling.SetUnhealthy(before)
	f.autoscaling.Pass()
	f.until(t, "another one is there", func() bool {
		return !f.autoscaling.Exists(before) && len(f.autoscaling.In("ovks-"+f.short+"-control-plane", "InService")) == 1
	})
	f.whole(t, before)
	f.remove(t, f.id)
	f.drive(t, f.id, "")
	f.empty(t)
}

// The storage is lost with the VMs, their disks and the template: only the backup is left.
func TestRestoreWithoutTheStorage(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	g := f.add(t, "default", 1)
	f.active(t, g.ID)
	backup, before, worker := f.backup(t, f.id), f.master(t, f.id), f.any(t, "default")
	f.engine.LoseStorage()
	f.ovn.StrandPorts(true)
	f.autoscaling.Lose(before)
	f.autoscaling.Lose(worker)
	f.ovn.StrandPorts(false)
	f.mu.Lock()
	clear(f.api.masters)
	clear(f.api.workers)
	f.mu.Unlock()
	f.until(t, "it is told", func() bool {
		return slices.ContainsFunc(f.row(t, f.id).Issues, func(i openapi.HealthIssue) bool {
			return i.Code == openapi.HealthIssueCodeControlPlaneUnhealthy && strings.Contains(i.Message, "restore the cluster from a backup")
		})
	})
	if n := f.ovn.Stranded(); n != 2 {
		t.Errorf("%d ports: they go too early, the engine may be about to delete them", n)
	}
	f.advance(strayAfter + time.Second)
	f.until(t, "the ports are gone", func() bool { return f.ovn.Stranded() == 0 })
	if _, err := f.db.RestoreCluster(t.Context(), f.id, backup, admin); err != nil {
		t.Fatal(err)
	}
	f.until(t, "it waits for an image", func() bool {
		return strings.Contains(text(f.row(t, f.id).StatusReason), "with Kubernetes 1.37.4 and rocky-9, is not in the engine any more. Put an image with Kubernetes 1.37 and rocky-9")
	})
	image := f.offer(t, "1.37", "1.37.5")
	f.drive(t, f.id, openapi.ClusterStatusACTIVE)
	f.whole(t, before)
	if row := f.row(t, f.id); *row.TemplateID != image || *row.PlatformVersion != "1.37.5" || row.StatusReason != nil {
		t.Errorf("%+v", row)
	}

	f.until(t, "the group misses a node", func() bool { return f.now(t, g.ID).ShortSince != nil })
	f.advance(shortTimeout + time.Minute)
	f.until(t, "it is told", func() bool {
		return strings.Contains(text(f.now(t, g.ID).StatusReason), "upgrade the group to the image in the catalog")
	})
	if _, err := f.db.UpgradeNodeGroup(t.Context(), g.ID, admin); err != nil {
		t.Fatal(err)
	}
	f.active(t, g.ID)
}

// The ports the engine has left behind do not hold back the deletion of a cluster.
func TestDeletionWithoutTheStorage(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	f.engine.LoseStorage()
	f.ovn.StrandPorts(true)
	f.autoscaling.Lose(f.master(t, f.id))
	f.remove(t, f.id)
	f.until(t, "it waits for the port", func() bool { return strings.Contains(text(f.row(t, f.id).StatusReason), "a port of a VM that is gone") })
	f.advance(strayAfter + time.Second)
	f.until(t, "the cluster is gone", func() bool { return f.row(t, f.id) == nil })
	f.empty(t)
}

// Nothing comes up with the new version: the cluster goes back.
func TestRestoreEndsAnUpgrade(t *testing.T) {
	t.Parallel()
	f := startFarm(t)
	before, backup := f.master(t, f.id), f.backup(t, f.id)
	f.offer(t, "1.38", "1.38.1")
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "1.38", admin); err != nil {
		t.Fatal(err)
	}
	f.breaks = 1000
	f.until(t, "two VMs have failed", func() bool { return f.breaks <= 998 })
	f.db.BackUpFirst = true
	if _, err := f.db.RestoreCluster(t.Context(), f.id, backup, admin); err != nil {
		t.Fatal(err)
	}
	f.breaks = 0
	f.drive(t, f.id, openapi.ClusterStatusACTIVE)
	f.whole(t, before)
	if row := f.row(t, f.id); row.KubernetesVersion != "1.37" {
		t.Errorf("%+v", row)
	}

	// what works is backed up first
	before = f.master(t, f.id)
	if _, err := f.db.RestoreCluster(t.Context(), f.id, backup, admin); err != nil {
		t.Fatal(err)
	}
	f.until(t, "it waits", func() bool { return strings.Contains(text(f.row(t, f.id).StatusReason), "being backed up") })
	rows, err := f.db.Backups(t.Context(), f.id)
	if err != nil || len(rows) != 2 || rows[0].Reason != openapi.BackupReasonRestore || !f.autoscaling.Exists(before) {
		t.Fatalf("%v %+v", err, rows)
	}
	if err := f.db.SetBackupDone(t.Context(), &rows[0], time.Now()); err != nil {
		t.Fatal(err)
	}
	f.drive(t, f.id, openapi.ClusterStatusACTIVE)
	f.whole(t, before)
}

// The service may die at any call of a restore.
func TestKilledWhileRestoring(t *testing.T) {
	for _, after := range []bool{true, false} {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			t.Parallel()
			w := start(t)
			id := w.cluster(t, "prod")
			w.drive(t, id, openapi.ClusterStatusACTIVE)
			backup := w.backup(t, id)
			w.death.after = after
			for n := 1; ; n++ {
				before := w.master(t, id)
				if _, err := w.db.RestoreCluster(t.Context(), id, backup, admin); err != nil {
					t.Fatal(err)
				}
				w.engine.ExpireTokens()
				survived := w.driveMortal(t, id, openapi.ClusterStatusACTIVE, n)
				now, disks := w.master(t, id), w.engine.Disks()
				if disk := disks[dataDiskID(id, w.row(t, id).DataGeneration)]; now == before || disk.VM != now.String() || len(disks) != 1 {
					t.Fatalf("call %d: the VM %s, the disks %+v", n, now, disks)
				}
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
