package controller

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/volumes"
)

// storage makes the volumes of a farm as its CSI driver does.
func (f *farm) storage() *volumes.Service {
	return volumes.New(f.db.Store, f.account, []string{"nfs"})
}

// volume makes a volume, attached to a VM unless that is uuid.Nil.
func (f *farm) volume(t *testing.T, name string, vm uuid.UUID) string {
	t.Helper()
	for range 5 {
		v, err := f.storage().Create(t.Context(), f.id, &openapi.VolumeCreate{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if v.Status != openapi.VolumeStatusReady {
			continue
		}
		if vm != uuid.Nil {
			if _, err := f.storage().Attach(t.Context(), f.id, v.ID.String(), vm.String()); err != nil {
				t.Fatal(err)
			}
		}
		return v.ID.String()
	}
	t.Fatal("the volume does not become ready")
	return ""
}

func startWithVolumes(t *testing.T) (*farm, *store.NodeGroup) {
	t.Helper()
	f := startFarm(t)
	f.engine.AddStorageDomain("nfs", "nfs", 1<<40, "")
	g := f.add(t, "default", 1)
	f.active(t, g.ID)
	return f, g
}

// Kubernetes detaches the volumes some time after the pods have left.
func TestNodeWaitsForItsVolumes(t *testing.T) {
	t.Parallel()
	f, g := startWithVolumes(t)
	vm := f.any(t, "default")
	id := f.volume(t, "data", vm)
	f.deleteGroup(t, g.ID, false)
	f.until(t, "drained", func() bool { return f.api.drained[vm] })
	for range 3 {
		f.round(t)
	}
	if !f.autoscaling.Exists(vm) || f.workers()[vm] == "" {
		t.Fatal("the node is gone before its volume")
	}
	if gone, err := f.storage().Detach(t.Context(), f.id, id, vm.String()); !gone || err != nil {
		t.Fatalf("%t, %v", gone, err)
	}
	f.gone(t, g.ID)
	if message := f.event(t, "NodeDrainTimeout"); message != "" {
		t.Error(message)
	}

	g = f.add(t, "second", 1)
	f.active(t, g.ID)
	f.volume(t, "data", f.any(t, "second"))
	f.deleteGroup(t, g.ID, false)
	f.round(t)
	f.round(t)
	f.advance(16 * time.Minute)
	f.gone(t, g.ID)
	if message := f.event(t, "NodeDrainTimeout"); !strings.Contains(message, "the volume data") {
		t.Errorf("event %q", message)
	}
	if len(f.engine.Disks()) != 2 {
		t.Error("the disk is gone with the VM")
	}
}

// Nobody else detaches the volumes of a VM that does not run.
func TestVolumesOfAVMThatIsDown(t *testing.T) {
	t.Parallel()
	f, _ := startWithVolumes(t)
	vm := f.any(t, "default")
	free, held := f.volume(t, "free", vm), f.volume(t, "held", vm)
	f.engine.Snapshot(held, true)
	f.engine.Forget()
	f.engine.SetVMStatus(vm.String(), "down")
	f.autoscaling.SetUnhealthy(vm)
	f.until(t, "one volume is held", func() bool { return f.event(t, "VolumeNotDetached") != "" })
	f.round(t)
	if !f.autoscaling.Exists(vm) {
		t.Error("the VM is gone with a snapshot")
	}
	f.engine.Snapshot(held, false)
	f.until(t, "it is replaced", func() bool { return !f.autoscaling.Exists(vm) })
	if n := len(slices.DeleteFunc(f.engine.Changes(), func(c string) bool { return c != "deleteDiskAttachment" })); n < 2 {
		t.Errorf("%d volumes were detached before the VM was let go", n)
	}
	if message := f.event(t, "VolumeNotDetached"); !strings.Contains(message, "held") || !strings.Contains(message, "snapshot") {
		t.Errorf("event %q", message)
	}
	if disks := f.engine.Disks(); disks[free].Status != "ok" || disks[held].Status != "ok" {
		t.Errorf("%+v", disks)
	}
}

func TestDeletionWithVolumes(t *testing.T) {
	t.Parallel()
	f, _ := startWithVolumes(t)
	f.volume(t, "data", f.any(t, "default"))
	f.volume(t, "spare", uuid.Nil)
	if _, err := f.db.DeleteCluster(t.Context(), f.id, admin, false); err == nil {
		t.Fatal("deleted with its volumes")
	}
	if _, err := f.db.DeleteCluster(t.Context(), f.id, admin, true); err != nil {
		t.Fatal(err)
	}
	if message := f.event(t, "ClusterDeleting"); !strings.Contains(message, "data of its 2 persistent volumes") {
		t.Errorf("event %q", message)
	}
	f.drive(t, f.id, "")
	f.empty(t)
	if left := f.engine.Disks(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}
