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
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/etcd"
)

// startSeveral is a cluster with three control plane nodes.
func startSeveral(t *testing.T) *farm {
	t.Helper()
	w := start(t)
	w.masters = 3
	return newFarm(t, w)
}

func (f *farm) masterGroup() string { return "ovks-" + f.short + "-control-plane" }

func (f *farm) threes() map[uuid.UUID]string { return f.autoscaling.In(f.masterGroup(), "InService") }

// fine checks that three nodes with a member of etcd each are there, and nothing else.
func (f *farm) fine(t *testing.T) {
	t.Helper()
	f.until(t, "three nodes work", func() bool {
		f.mu.Lock()
		members, nodes := len(f.api.members), len(f.api.masters)
		f.mu.Unlock()
		return len(f.threes()) == 3 && members == 3 && nodes == 3 && len(f.row(t, f.id).Issues) == 0
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	for vm, name := range f.threes() {
		if !slices.ContainsFunc(f.api.members, func(m etcd.Member) bool { return m.Name == name }) || f.api.masters[vm] != name {
			t.Errorf("%s is no member of %+v, or no node", name, f.api.members)
		}
	}
	if len(f.api.harm) > 0 {
		t.Errorf("etcd had no quorum after %v", f.api.harm)
	}
}

func (f *farm) fail(vms ...uuid.UUID) {
	for _, vm := range vms {
		f.engine.SetVMStatus(vm.String(), "down")
		f.autoscaling.SetHealth(vm, autoscaling.InstanceHealthStatusUnhealthy)
	}
}

func (f *farm) rounds(t *testing.T, n int) {
	t.Helper()
	for range n {
		f.round(t)
	}
}

func (f *farm) issue(t *testing.T, code openapi.HealthIssueCode) string {
	t.Helper()
	for _, i := range f.row(t, f.id).Issues {
		if i.Code == code {
			return i.Message
		}
	}
	return ""
}

func TestSeveral(t *testing.T) {
	t.Parallel()
	f := startSeveral(t)
	f.fine(t)
	if !f.autoscaling.Suspended(f.masterGroup()) {
		t.Error("ovirt-autoscaling replaces them by itself")
	}
	if disks := f.engine.Disks(); len(disks) != 0 {
		t.Errorf("their data is not on a disk of its own: %v", disks)
	}
	if state := f.step(t, f.id, openapi.ClusterStepNameControlPlaneJoin).State; state != openapi.ClusterStepStateDone {
		t.Error(state)
	}
	f.quiet(t, f.id)
	// somebody has resumed it
	f.autoscaling.Resume(f.masterGroup())
	f.until(t, "it is suspended again", func() bool { return f.autoscaling.Suspended(f.masterGroup()) })
	f.remove(t, f.id)
	f.drive(t, f.id, "")
	f.empty(t)
}

// A VM that does not work is replaced, but not before its host had the time to come back.
func TestSeveralOneBreaks(t *testing.T) {
	t.Parallel()
	f := startSeveral(t)
	before := f.threes()
	broken := f.anyMaster(before)
	f.fail(broken)
	f.rounds(t, 5)
	if !f.autoscaling.InService(broken) {
		t.Fatal("it is replaced at once")
	}
	f.advance(blip + time.Second)
	f.until(t, "it is told", func() bool {
		return strings.Contains(f.issue(t, openapi.HealthIssueCodeControlPlaneUnhealthy), "2 of 3 control plane nodes work")
	})
	f.silent = true
	f.round(t)
	if f.issue(t, openapi.HealthIssueCodeControlPlaneUnhealthy) == "" {
		t.Error("it is forgotten when the API does not answer once")
	}
	f.silent = false
	f.round(t)
	f.advance(brokenTimeout)
	f.until(t, "it goes", func() bool { return !f.autoscaling.Exists(broken) })
	f.fine(t)
	now := f.threes()
	if _, old := now[broken]; old {
		t.Error("it is still there")
	}
	for vm := range before {
		if _, stays := now[vm]; !stays && vm != broken {
			t.Error("another one was replaced too")
		}
	}
	if message := f.event(t, "ControlPlaneReplaced"); !strings.Contains(message, before[broken]) {
		t.Error(message)
	}
	// one that comes back in time stays
	back := f.anyMaster(now)
	f.fail(back)
	f.advance(brokenTimeout - time.Minute)
	f.rounds(t, 3)
	f.engine.SetVMStatus(back.String(), "up")
	f.autoscaling.SetHealth(back, autoscaling.InstanceHealthStatusHealthy)
	f.rounds(t, 2)
	f.advance(2 * brokenTimeout)
	f.fine(t)
	if !f.autoscaling.InService(back) {
		t.Error("it was replaced although it works")
	}
}

func (f *farm) anyMaster(of map[uuid.UUID]string) uuid.UUID {
	return slices.SortedFunc(maps.Keys(of), func(a, b uuid.UUID) int { return strings.Compare(of[a], of[b]) })[0]
}

// Without a quorum nothing is replaced, whatever happens: the VMs have the data. A storage that hangs
// stops all of them, and they go on afterwards.
func TestSeveralLoseTheQuorum(t *testing.T) {
	t.Parallel()
	for _, n := range []int{2, 3} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			f := startSeveral(t)
			before := f.threes()
			lost := slices.Collect(maps.Keys(before))[:n]
			f.fail(lost...)
			f.rounds(t, 3)
			f.advance(time.Hour)
			f.rounds(t, 5)
			f.advance(time.Hour)
			f.rounds(t, 5)
			if now := f.threes(); !maps.Equal(now, before) {
				t.Fatalf("%v, before %v", now, before)
			}
			if message := f.issue(t, openapi.HealthIssueCodeEtcdQuorumLost); !strings.Contains(message, fmt.Sprintf("%d of 3 control plane VMs work, and etcd needs 2", 3-n)) {
				t.Error(message)
			}
			// one that is to go is held
			f.autoscaling.SetUnhealthy(lost[0])
			f.advance(time.Hour)
			f.rounds(t, 3)
			f.advance(time.Hour)
			f.rounds(t, 3)
			if !f.autoscaling.Exists(lost[0]) {
				t.Fatal("a VM with the data is gone")
			}
			for _, vm := range lost {
				f.engine.SetVMStatus(vm.String(), "up")
				f.autoscaling.SetHealth(vm, autoscaling.InstanceHealthStatusHealthy)
			}
			f.fine(t)
			if _, there := f.threes()[lost[0]]; there {
				t.Error("it was to go")
			}
		})
	}
}

// The VMs do not all come back at the same moment: the last one is not replaced because the others were away.
func TestSeveralComeBackOneByOne(t *testing.T) {
	t.Parallel()
	f := startSeveral(t)
	before := f.threes()
	vms := slices.Collect(maps.Keys(before))
	f.fail(vms[0])
	f.rounds(t, 2)
	f.fail(vms[1])
	f.rounds(t, 2)
	f.advance(time.Hour)
	f.rounds(t, 2)
	f.engine.SetVMStatus(vms[0].String(), "up")
	f.engine.SetVMStatus(vms[1].String(), "up")
	f.autoscaling.SetHealth(vms[1], autoscaling.InstanceHealthStatusHealthy)
	f.rounds(t, 4)
	f.autoscaling.SetHealth(vms[0], autoscaling.InstanceHealthStatusHealthy)
	f.fine(t)
	if now := f.threes(); !maps.Equal(now, before) {
		t.Errorf("%v, before %v", now, before)
	}
}

// One is broken while another one is to go: that one has to wait until the broken one is replaced, or two
// of three were gone.
func TestSeveralOneLeavesWhileOneIsBroken(t *testing.T) {
	t.Parallel()
	f := startSeveral(t)
	before := f.threes()
	vms := slices.Collect(maps.Keys(before))
	broken, leaves := vms[0], vms[1]
	works := func() {
		t.Helper()
		if fine, err := f.api.quorum(t.Context(), 0); err != nil || !fine {
			t.Fatalf("etcd has no quorum: %v", err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.api.members) < 2 {
			t.Fatal("the data is on one disk only")
		}
	}
	// nobody takes their places for now
	f.engine.CannotRun("no host has enough memory")
	f.fail(broken)
	f.autoscaling.SetUnhealthy(leaves)
	f.until(t, "it is held back", func() bool { works(); return f.autoscaling.In(f.masterGroup(), "Terminating:Wait")[leaves] != "" })
	f.rounds(t, 5)
	if !f.autoscaling.Exists(leaves) || !f.autoscaling.Exists(broken) {
		t.Fatal("one is gone already")
	}
	f.advance(brokenTimeout + time.Second)
	f.until(t, "the broken one goes", func() bool { works(); return !f.autoscaling.Exists(broken) })
	f.rounds(t, 5)
	works()
	if !f.autoscaling.Exists(leaves) {
		t.Fatal("the data is on one disk only")
	}
	f.engine.CannotRun("")
	f.until(t, "the other one may go", func() bool { works(); return !f.autoscaling.Exists(leaves) })
	f.fine(t)
}

// Somebody deletes a VM in the engine: its member of etcd and its node go too.
func TestSeveralOneIsDeletedByHand(t *testing.T) {
	t.Parallel()
	f := startSeveral(t)
	before := f.threes()
	for range 3 {
		f.autoscaling.Lose(f.anyMaster(f.threes()))
		f.rounds(t, 1)
		f.fine(t)
	}
	for vm := range f.threes() {
		if _, old := before[vm]; old {
			t.Log("one was not the first in turn")
		}
	}
	f.quiet(t, f.id)
}

// One that fails after kubeadm made it a member of etcd does not stay one, and keeps nobody out.
func TestSeveralJoinFails(t *testing.T) {
	t.Parallel()
	w := start(t)
	w.masters = 3
	f := newFarm(t, w)
	f.mu.Lock()
	f.breaks = 2
	f.mu.Unlock()
	f.autoscaling.Lose(f.anyMaster(f.threes()))
	f.fine(t)
	f.mu.Lock()
	left := f.breaks
	f.mu.Unlock()
	if left != 0 || !strings.Contains(f.event(t, "NodeBootstrapFailed"), "no disk space") {
		t.Errorf("%d nodes were to fail: %s", left, f.event(t, "NodeBootstrapFailed"))
	}
	// one that never started has no name; one whose node is forgotten has nobody
	f.mu.Lock()
	f.api.members = append(f.api.members, etcd.Member{ID: 1000, Learner: true}, etcd.Member{ID: 1001, Name: "prod-cp-forgotten"})
	f.mu.Unlock()
	f.round(t)
	f.advance(time.Minute)
	f.fine(t)
}

// kubeadm takes the version from the cluster: it has to be there before the first new VM. Two nodes
// serve all the time.
func TestUpgradeOfSeveral(t *testing.T) {
	t.Parallel()
	f := startSeveral(t)
	g := f.add(t, "default", 1)
	f.active(t, g.ID)
	workers, before := f.serve("default"), f.threes()
	template := f.offer(t, "1.38", "1.38.1")
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "1.38", admin); err != nil {
		t.Fatal(err)
	}
	f.until(t, "the first one goes", func() bool {
		if len(f.threes()) < 2 {
			t.Fatal("two at once")
		}
		return len(f.threes()) == 2
	})
	f.mu.Lock()
	version := f.api.version
	f.mu.Unlock()
	if version != "1.38.1" {
		t.Errorf("the next node gets the version %q", version)
	}
	f.until(t, "it is over", func() bool {
		if len(f.threes()) < 2 {
			t.Fatal("two at once")
		}
		return f.row(t, f.id).Status == openapi.ClusterStatusACTIVE
	})
	f.fine(t)
	for vm := range f.threes() {
		if _, old := before[vm]; old {
			t.Error("one was left out")
		}
	}
	row := f.row(t, f.id)
	if row.KubernetesVersion != "1.38" || *row.TemplateID != template || row.StatusReason != nil {
		t.Errorf("%+v", row)
	}
	if !maps.Equal(workers, f.serve("default")) {
		t.Error("the workers were replaced")
	}
	f.quiet(t, f.id)
}

// An image that does not work stops the upgrade at the first node, and the cluster works on.
func TestUpgradeOfSeveralToABrokenImage(t *testing.T) {
	t.Parallel()
	f := startSeveral(t)
	before := f.threes()
	f.offer(t, "1.37", "1.37.5")
	f.mu.Lock()
	f.breaks = 1000
	f.mu.Unlock()
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "", admin); err != nil {
		t.Fatal(err)
	}
	f.rounds(t, 40)
	stay := 0
	for vm := range before {
		if f.autoscaling.InService(vm) {
			stay++
		}
	}
	if row := f.row(t, f.id); stay != 2 || row.Status != openapi.ClusterStatusUPDATING || !strings.Contains(text(row.StatusReason), "no disk space") && !strings.Contains(text(row.StatusReason), "control plane") {
		t.Errorf("%d of the nodes before: %s %q", stay, row.Status, text(row.StatusReason))
	}
	f.mu.Lock()
	f.breaks = 0
	f.mu.Unlock()
	f.offer(t, "1.37", "1.37.6")
	if _, err := f.db.UpgradeCluster(t.Context(), f.id, "", admin); err != nil {
		t.Fatal(err)
	}
	f.until(t, "the good image helps", func() bool { return f.row(t, f.id).Status == openapi.ClusterStatusACTIVE })
	f.fine(t)
}

// The service may die at any call while it makes, replaces or upgrades several control plane nodes.
func TestSeveralKilledAtEveryCall(t *testing.T) {
	const shards = 4
	for _, after := range []bool{true, false} {
		for shard := range shards {
			t.Run(fmt.Sprintf("%t/%d", after, shard), func(t *testing.T) {
				t.Parallel()
				f := startSeveral(t)
				f.death.after = after
				for n := shard + 1; ; n += shards {
					f.offer(t, "1.37", fmt.Sprintf("1.37.%d", 10+n))
					if _, err := f.db.UpgradeCluster(t.Context(), f.id, "", admin); err != nil {
						t.Fatal(err)
					}
					f.death.mu.Lock()
					f.death.left = n
					f.death.mu.Unlock()
					f.until(t, "it is upgraded", func() bool { return f.row(t, f.id).Status == openapi.ClusterStatusACTIVE })
					f.death.mu.Lock()
					survived := f.death.left > 0
					f.death.left = 0
					f.death.mu.Unlock()
					f.fine(t)
					if survived {
						t.Logf("%d calls", n)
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
