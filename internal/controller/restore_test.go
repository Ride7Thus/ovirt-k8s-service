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

func (f *farm) goBack(t *testing.T, backup uuid.UUID) {
	t.Helper()
	if _, err := f.db.RestoreCluster(t.Context(), f.id, backup, admin); err != nil {
		t.Fatal(err)
	}
}

// others checks that none of the VMs of before is left, and that the cluster is whole.
func (f *farm) others(t *testing.T, before map[uuid.UUID]string) {
	t.Helper()
	f.until(t, "it is restored", func() bool { return f.row(t, f.id).Status == openapi.ClusterStatusACTIVE })
	f.fine(t)
	for vm := range f.threes() {
		if before[vm] != "" {
			t.Errorf("%s has the data of before", before[vm])
		}
	}
	if row := f.row(t, f.id); row.RestoreID != nil || row.APISeenAt == nil || row.StatusReason != nil || row.DataOldest != row.DataGeneration {
		t.Errorf("%+v", row)
	}
	if nodes, err := f.db.Nodes(t.Context(), f.id); err != nil || slices.ContainsFunc(nodes, func(n store.Node) bool { return n.Superseded }) {
		t.Errorf("%v %+v", err, nodes)
	}
}

// All VMs go, one starts from the backup when they are gone, and the others join it.
func TestRestoreOfSeveral(t *testing.T) {
	t.Parallel()
	f := startSeveral(t)
	g := f.add(t, "default", 2)
	f.active(t, g.ID)
	backup, image := f.backup(t, f.id), *f.row(t, f.id).TemplateID
	f.offer(t, "1.38", "1.38.1")
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "1.38", admin); err != nil {
		t.Fatal(err)
	}
	f.until(t, "it is upgraded", func() bool { return f.row(t, f.id).Status == openapi.ClusterStatusACTIVE })
	f.fine(t)

	before, late := f.threes(), f.any(t, "default")
	f.db.BackUpFirst = true
	f.goBack(t, backup)
	f.until(t, "it waits for a backup", func() bool { return strings.Contains(text(f.row(t, f.id).StatusReason), "being backed up") })
	f.rounds(t, 3)
	if !maps.Equal(before, f.threes()) {
		t.Fatal("the VMs go before the backup is done")
	}
	rows, err := f.db.Backups(t.Context(), f.id)
	if err != nil || rows[0].Reason != openapi.BackupReasonRestore {
		t.Fatalf("%v %+v", err, rows)
	}
	if err := f.db.SetBackupDone(t.Context(), &rows[0], time.Now()); err != nil {
		t.Fatal(err)
	}
	f.until(t, "one is gone", func() bool { return len(f.threes()) < 3 })
	f.mu.Lock()
	for vm := range before {
		if !f.api.drained[vm] {
			t.Error("the pods of a node were not moved")
		}
	}
	// one of the workers has joined after the backup
	delete(f.api.workers, late)
	f.mu.Unlock()
	f.others(t, before)
	if row := f.row(t, f.id); row.KubernetesVersion != "1.37" || *row.TemplateID != image || *row.PlatformVersion != "1.37.4" {
		t.Errorf("%+v", row)
	}
	if message := f.event(t, "ClusterRestored"); !strings.Contains(message, "1.37.4") {
		t.Error(message)
	}
	f.until(t, "another worker is there", func() bool { serve := f.serve("default"); return len(serve) == 2 && serve[late] == "" })
	if disks := f.engine.Disks(); len(disks) != 0 {
		t.Errorf("%v", disks)
	}
	f.quiet(t, f.id)
	f.remove(t, f.id)
	f.drive(t, f.id, "")
	f.empty(t)
}

// This is what a backup is for: etcd has no quorum and will not get one again.
func TestRestoreWithoutTheQuorum(t *testing.T) {
	t.Parallel()
	for name, lose := range map[string]func(f *farm, vm uuid.UUID){
		"down":    func(f *farm, vm uuid.UUID) { f.fail(vm) },
		"deleted": func(f *farm, vm uuid.UUID) { f.autoscaling.Lose(vm) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := startSeveral(t)
			before, backup := f.threes(), f.backup(t, f.id)
			for _, vm := range slices.Collect(maps.Keys(before))[:2] {
				lose(f, vm)
			}
			f.advance(time.Minute)
			f.rounds(t, 5)
			if message := f.issue(t, openapi.HealthIssueCodeEtcdQuorumLost); !strings.Contains(message, "restore the cluster from a backup") {
				t.Errorf("%+v", f.row(t, f.id).Issues)
			}
			f.db.BackUpFirst = true // nobody can make one now
			f.goBack(t, backup)
			f.others(t, before)
		})
	}
}

// A VM of before that runs holds the restore: it would answer at the same address.
func TestRestoreWaitsForAVMThatStays(t *testing.T) {
	t.Parallel()
	f := startSeveral(t)
	before, backup := f.threes(), f.backup(t, f.id)
	stays := f.anyMaster(before)
	f.autoscaling.Detach(stays)
	f.rounds(t, 1)
	f.goBack(t, backup)
	f.until(t, "it is told", func() bool {
		return strings.Contains(text(f.row(t, f.id).StatusReason), before[stays]+", with the data of before, is not deleted yet")
	})
	f.rounds(t, 10)
	if row := f.row(t, f.id); row.APISeenAt != nil || len(f.threes()) > 0 {
		t.Fatal("another one has started")
	}
	f.engine.Remove(stays.String())
	f.others(t, before)
}

// Three VMs fail, and then the first one in service stops working: each time another one takes the backup.
func TestRestoreOfSeveralFailsAtFirst(t *testing.T) {
	t.Parallel()
	f := startSeveral(t)
	before, backup := f.threes(), f.backup(t, f.id)
	f.mu.Lock()
	f.breaks = 3
	f.mu.Unlock()
	f.goBack(t, backup)
	f.until(t, "one is in service", func() bool { now := f.threes(); return len(now) == 1 && before[f.anyMaster(now)] == "" })
	if message := f.event(t, "NodeBootstrapFailed"); !strings.Contains(message, "no disk space") {
		t.Error(message)
	}
	broken := f.anyMaster(f.threes())
	if f.row(t, f.id).APISeenAt == nil {
		f.fail(broken)
		f.rounds(t, 3)
		f.advance(brokenTimeout + time.Second)
		f.until(t, "it goes", func() bool { return !f.autoscaling.Exists(broken) })
	} else {
		t.Error("its API has answered too soon for this test")
	}
	f.others(t, before)
}

// The only VM with the data is lost before the others have joined: the cluster can be restored again.
func TestRestoreOfSeveralTwice(t *testing.T) {
	t.Parallel()
	f := startSeveral(t)
	before, backup := f.threes(), f.backup(t, f.id)
	f.goBack(t, backup)
	f.until(t, "the API answers", func() bool { return f.row(t, f.id).APISeenAt != nil })
	f.autoscaling.Lose(f.anyMaster(f.threes()))
	f.until(t, "it is told", func() bool { return strings.Contains(text(f.row(t, f.id).StatusReason), "restore the cluster again") })
	f.rounds(t, 5)
	if f.row(t, f.id).Status != openapi.ClusterStatusUPDATING {
		t.Fatal("it is done without the data")
	}
	f.goBack(t, backup)
	f.others(t, before)
}

// The storage is lost with the VMs and the template: the image of the catalog does.
func TestRestoreOfSeveralWithoutTheStorage(t *testing.T) {
	t.Parallel()
	f := startSeveral(t)
	before, backup := f.threes(), f.backup(t, f.id)
	f.engine.LoseStorage()
	for vm := range before {
		f.autoscaling.Lose(vm)
	}
	f.rounds(t, 3)
	f.goBack(t, backup)
	f.until(t, "it waits for an image", func() bool {
		return strings.Contains(text(f.row(t, f.id).StatusReason), "is not in the engine any more. Put an image")
	})
	image := f.offer(t, "1.37", "1.37.5")
	f.others(t, before)
	if row := f.row(t, f.id); *row.TemplateID != image {
		t.Errorf("%+v", row)
	}
}

// The service may die at any call while it restores several control plane nodes.
func TestRestoreOfSeveralKilledAtEveryCall(t *testing.T) {
	const shards = 4
	for _, after := range []bool{true, false} {
		for shard := range shards {
			t.Run(fmt.Sprintf("%t/%d", after, shard), func(t *testing.T) {
				t.Parallel()
				f := startSeveral(t)
				backup := f.backup(t, f.id)
				f.death.after = after
				for n := shard + 1; ; n += shards {
					before := f.threes()
					f.goBack(t, backup)
					f.death.mu.Lock()
					f.death.left = n
					f.death.mu.Unlock()
					f.until(t, "it is restored", func() bool { return f.row(t, f.id).Status == openapi.ClusterStatusACTIVE })
					f.death.mu.Lock()
					survived := f.death.left > 0
					f.death.left = 0
					f.death.mu.Unlock()
					f.others(t, before)
					if survived {
						t.Logf("%d calls", n)
						if n < 20 {
							t.Error("that is too few")
						}
						return
					}
					if n > 2000 {
						t.Fatal("it never survives")
					}
				}
			})
		}
	}
}
