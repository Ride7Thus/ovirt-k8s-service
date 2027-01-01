package volumes

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/fake"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store/storetest"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/validation"
)

const gib = 1 << 30

type world struct {
	*Service
	t       *testing.T
	db      *storetest.DB
	fake    *fake.Engine
	cluster *store.Cluster
	// domain is the id of the storage domain nfs
	domain string
	clock  time.Time
}

func start(t *testing.T) *world {
	t.Helper()
	db, server := storetest.New(t), fake.NewEngine(t)
	web, err := clients.NewHTTP("", clients.Timeout)
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, db: db, fake: server, clock: time.Now()}
	w.Service = New(db.Store, engine.New(server.URL, fake.Username, fake.Password, web), []string{"nfs", "san"})
	w.now = func() time.Time { return w.clock }
	w.domain = server.AddStorageDomain("nfs", "nfs", 100*gib, "")
	w.cluster = w.addCluster("prod")
	return w
}

func (w *world) addCluster(name string) *store.Cluster {
	w.t.Helper()
	cluster := w.db.AddCluster(w.t, name)
	cluster.VnicProfileID = uuid.MustParse(w.fake.AddVnicProfile(name, name))
	w.db.Save(w.t, cluster)
	return cluster
}

func (w *world) addNode(cluster *store.Cluster) string {
	w.t.Helper()
	vm := uuid.New()
	w.fake.Launch(vm.String(), "node")
	w.db.Insert(w.t, &store.Node{
		VMID: vm, ClusterID: cluster.ID, Name: vm.String()[:8], Role: openapi.NodeRoleControlPlane,
		BootstrapState: openapi.NodeBootstrapStateReady,
	})
	return vm.String()
}

func request(name string, size int64, parameters ...string) *openapi.VolumeCreate {
	given := map[string]string{}
	for pair := range slices.Chunk(parameters, 2) {
		given[pair[0]] = pair[1]
	}
	return &openapi.VolumeCreate{Name: name, SizeBytes: size, Parameters: &given}
}

// step creates a volume and expects a status.
func (w *world) step(want openapi.VolumeStatus, r *openapi.VolumeCreate) *openapi.Volume {
	w.t.Helper()
	v, err := w.Create(w.t.Context(), w.cluster.ID, r)
	if err != nil {
		w.t.Fatal(err)
	}
	if v.Status != want {
		w.t.Fatalf("%s, not %s", v.Status, want)
	}
	return v
}

// ready makes a volume and returns its id.
func (w *world) ready(name string, size int64) string {
	w.t.Helper()
	w.step(openapi.VolumeStatusCreating, request(name, size))
	w.step(openapi.VolumeStatusCreating, request(name, size))
	return w.step(openapi.VolumeStatusReady, request(name, size)).ID.String()
}

// reasons are the events of the cluster, the oldest first.
func (w *world) reasons() string {
	w.t.Helper()
	return strings.Join(w.db.Events(w.t, w.cluster.ID), " ")
}

func (w *world) conflict(err error, text string) {
	w.t.Helper()
	var conflict *ConflictError
	if !errors.As(err, &conflict) || !strings.Contains(conflict.Reason, text) {
		w.t.Errorf("no conflict with %q: %v", text, err)
	}
}

func (w *world) gone(want bool) func(bool, error) {
	w.t.Helper()
	return func(gone bool, err error) {
		w.t.Helper()
		if err != nil || gone != want {
			w.t.Fatalf("gone %t, not %t: %v", gone, want, err)
		}
	}
}

func TestLifeOfAVolume(t *testing.T) {
	w := start(t)
	ctx, cluster := t.Context(), w.cluster.ID
	id := w.ready("pvc-1", 1)
	disk := w.fake.Disks()[id]
	if disk.Size != mib || disk.Format != "raw" || !disk.Sparse || disk.Domain != w.domain ||
		disk.Name != "ovks-"+w.cluster.ShortID+"-pvc-1" || !strings.Contains(disk.Description, "ovks:cluster-id="+cluster.String()) {
		t.Errorf("%+v", disk)
	}
	// the size of a repeated request does not matter
	if v := w.step(openapi.VolumeStatusReady, request("pvc-1", 5*gib)); v.ID.String() != id || v.SizeBytes != mib || len(w.fake.Disks()) != 1 {
		t.Errorf("%+v", v)
	}

	first, second := w.addNode(w.cluster), w.addNode(w.cluster)
	for range 2 {
		a, err := w.Attach(ctx, cluster, id, first)
		if err != nil || a.DiskID != id || a.DiskInterface != "virtio_scsi" || a.Status != openapi.VolumeAttachmentStatusAttached {
			t.Fatalf("%+v, %v", a, err)
		}
	}
	_, err := w.Attach(ctx, cluster, id, second)
	w.conflict(err, "not shareable")
	_, err = w.Delete(ctx, cluster, id)
	w.conflict(err, "attached to the VM "+first)
	if v := w.step(openapi.VolumeStatusReady, request("pvc-1", 1)); v.ID.String() != id {
		t.Error("a refused deletion has changed the volume")
	}

	v, err := w.Expand(ctx, cluster, id, 2*mib+1)
	if err != nil || v.Status != openapi.VolumeStatusExpanding || v.SizeBytes != mib {
		t.Fatalf("%+v, %v", v, err)
	}
	if v, err = w.Get(ctx, cluster, id); err != nil || v.Status != openapi.VolumeStatusExpanding || v.SizeBytes != mib {
		t.Fatalf("%+v, %v", v, err)
	}
	// it never gets smaller
	if v, err = w.Expand(ctx, cluster, id, mib); err != nil || v.Status != openapi.VolumeStatusReady || v.SizeBytes != 3*mib {
		t.Fatalf("%+v, %v", v, err)
	}

	w.gone(true)(w.Detach(ctx, cluster, id, second))
	w.gone(true)(w.Detach(ctx, cluster, id, first))
	w.gone(true)(w.Detach(ctx, cluster, id, first))
	w.gone(false)(w.Delete(ctx, cluster, id))
	if _, err := w.Get(ctx, cluster, id); !errors.Is(err, ErrNotFound) {
		t.Errorf("being deleted: %v", err)
	}
	_, err = w.Create(ctx, cluster, request("pvc-1", 1))
	w.conflict(err, "being deleted")
	w.gone(false)(w.Delete(ctx, cluster, id))
	w.gone(true)(w.Delete(ctx, cluster, id))
	w.gone(true)(w.Delete(ctx, cluster, id))
	if left := w.fake.Disks(); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	if got := w.reasons(); got != "VolumeCreated VolumeExpanded VolumeDeleted" {
		t.Errorf("events: %s", got)
	}
}

// Whatever becomes of an answer, there is one disk.
func TestCreationWithoutAnAnswer(t *testing.T) {
	for name, fault := range map[string]fake.Fault{
		"not carried out": fake.Status(http.StatusServiceUnavailable), "carried out": fake.Cut().After(),
	} {
		t.Run(name, func(t *testing.T) {
			w := start(t)
			w.fake.Fail("addDisk", fault)
			if _, err := w.Create(t.Context(), w.cluster.ID, request("a", gib)); err == nil {
				t.Fatal("no error")
			}
			v := w.step(openapi.VolumeStatusCreating, request("a", gib))
			for v.Status == openapi.VolumeStatusCreating {
				var err error
				if v, err = w.Get(t.Context(), w.cluster.ID, v.ID.String()); err != nil {
					t.Fatal(err)
				}
			}
			if disks := w.fake.Disks(); v.Status != openapi.VolumeStatusReady || len(disks) != 1 || disks[v.ID.String()].Size != gib {
				t.Errorf("%+v, %v", v, disks)
			}
		})
	}
}

// A disk whose creation got no answer may appear after the volume was deleted.
func TestDeletionWaitsForALateDisk(t *testing.T) {
	w := start(t)
	w.fake.Fail("addDisk", fake.Status(http.StatusGatewayTimeout))
	if _, err := w.Create(t.Context(), w.cluster.ID, request("a", gib)); err == nil {
		t.Fatal("no error")
	}
	v, err := w.db.VolumeNamed(t.Context(), w.cluster.ID, "a")
	if err != nil {
		t.Fatal(err)
	}
	w.gone(false)(w.Delete(t.Context(), w.cluster.ID, v.ID.String()))
	w.clock = w.clock.Add(settle)
	w.gone(true)(w.Delete(t.Context(), w.cluster.ID, v.ID.String()))
	if got := w.reasons(); got != "" {
		t.Errorf("events: %s", got)
	}
}

func TestRefusedCreation(t *testing.T) {
	w := start(t)
	ctx, cluster := t.Context(), w.cluster.ID
	var full *NoSpaceError
	if _, err := w.Create(ctx, cluster, request("a", 200*gib, thinProvisioning, "false")); !errors.As(err, &full) || !strings.Contains(full.Reason, "Low disk space") {
		t.Errorf("no space: %v", err)
	}
	// nothing is left of it: the next request can choose again
	w.fake.AddStorageDomain("san", "iscsi", 300*gib, "")
	v := w.step(openapi.VolumeStatusCreating, request("a", 200*gib))
	if disk := w.fake.Disks()[v.ID.String()]; disk.Format != "cow" || !disk.Sparse {
		t.Errorf("%+v", disk)
	}
}

// Two requests at the same time for one disk would lock it for good: after one without an answer the next
// one waits until the disk cannot appear any more.
func TestNoSecondRequestWhileADiskMayAppear(t *testing.T) {
	w := start(t)
	ctx, cluster := t.Context(), w.cluster.ID
	w.fake.Fail("addDisk", fake.Status(http.StatusGatewayTimeout))
	if _, err := w.Create(ctx, cluster, request("a", gib)); err == nil {
		t.Fatal("no error")
	}
	w.step(openapi.VolumeStatusCreating, request("a", gib))
	if n := len(w.fake.Disks()); n != 0 {
		t.Errorf("%d disks", n)
	}
	w.clock = w.clock.Add(settle)
	w.fake.Fail("addDisk", fake.Status(http.StatusConflict))
	_, err := w.Create(ctx, cluster, request("a", gib))
	w.conflict(err, "")
	if _, err := w.db.VolumeNamed(ctx, cluster, "a"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the volume is not forgotten: %v", err)
	}
	w.ready("a", gib)
}

// A volume that was never told to be ready, and that nobody asks for any more, goes with its disk.
func TestAbandonedVolumes(t *testing.T) {
	w := start(t)
	ctx, cluster := t.Context(), w.cluster.ID
	sweep := func(want bool) {
		t.Helper()
		if more, err := w.Sweep(ctx, cluster); err != nil || more != want {
			t.Fatalf("more %t: %v", more, err)
		}
	}
	ready := w.ready("ready", gib)
	waited := w.step(openapi.VolumeStatusCreating, request("a00", gib)).ID.String()
	for i := range sweepAtOnce + 2 {
		w.step(openapi.VolumeStatusCreating, request(fmt.Sprintf("b%02d", i), gib))
	}
	w.clock = w.clock.Add(abandoned - time.Minute)
	sweep(false)
	w.fake.SetDisk(waited, "locked")
	w.step(openapi.VolumeStatusCreating, request("a00", gib))
	w.clock = w.clock.Add(2 * time.Minute)
	sweep(true)
	for range 8 {
		w.clock = w.clock.Add(asked + time.Minute)
		if _, err := w.Sweep(ctx, cluster); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := w.db.Volumes(ctx, cluster)
	if err != nil {
		t.Fatal(err)
	}
	left := w.fake.Disks()
	if _, there := left[ready]; !there || len(left) != 2 || len(rows) != 2 || rows[0].Name != "a00" {
		t.Errorf("left: %v, %d rows", left, len(rows))
	}
}

func TestRefusedExpansion(t *testing.T) {
	w := start(t)
	thick := request("a", gib, thinProvisioning, "false")
	w.step(openapi.VolumeStatusCreating, thick)
	w.step(openapi.VolumeStatusCreating, thick)
	id := w.step(openapi.VolumeStatusReady, thick).ID.String()
	var full *NoSpaceError
	if _, err := w.Expand(t.Context(), w.cluster.ID, id, 200*gib); !errors.As(err, &full) {
		t.Errorf("no space: %v", err)
	}
	if v := w.step(openapi.VolumeStatusReady, thick); v.SizeBytes != gib {
		t.Errorf("%+v", v)
	}
	if got := w.reasons(); got != "VolumeCreated" {
		t.Errorf("events: %s", got)
	}
}

func TestFailedCreation(t *testing.T) {
	w := start(t)
	ctx, cluster := t.Context(), w.cluster.ID
	// the engine gives up and deletes the disk itself
	lost := w.step(openapi.VolumeStatusCreating, request("a", gib))
	w.fake.LoseDisk(lost.ID.String())
	if v, err := w.Get(ctx, cluster, lost.ID.String()); err != nil || v.Status != openapi.VolumeStatusFailed || v.Error == nil {
		t.Fatalf("%+v, %v", v, err)
	}
	again := w.step(openapi.VolumeStatusCreating, request("a", gib))
	if again.ID == lost.ID {
		t.Error("the same id")
	}
	// it leaves a broken disk behind
	w.fake.SetDisk(again.ID.String(), "illegal")
	if v := w.step(openapi.VolumeStatusFailed, request("a", gib)); !strings.Contains(*v.Error, "illegal") {
		t.Errorf("%+v", v)
	}
	for i := 0; ; i++ {
		v, err := w.Create(ctx, cluster, request("a", gib))
		if err != nil || i == 10 {
			t.Fatalf("%+v, %v", v, err)
		}
		if v.Status == openapi.VolumeStatusReady {
			break
		}
	}
	if disks := w.fake.Disks(); len(disks) != 1 {
		t.Errorf("%v", disks)
	}
}

// A volume with data is never made anew.
func TestLostDisk(t *testing.T) {
	w := start(t)
	id := w.ready("a", gib)
	w.fake.LoseDisk(id)
	if v := w.step(openapi.VolumeStatusFailed, request("a", gib)); v.ID.String() != id || !strings.Contains(*v.Error, "was deleted") {
		t.Errorf("%+v", v)
	}
	if len(w.fake.Disks()) != 0 {
		t.Error("a new disk")
	}
	_, err := w.Expand(t.Context(), w.cluster.ID, id, 2*gib)
	w.conflict(err, "not ready")
	w.gone(true)(w.Delete(t.Context(), w.cluster.ID, id))
}

func TestPlace(t *testing.T) {
	w := start(t)
	san := w.fake.AddStorageDomain("san", "fcp", 50*gib, "")
	w.fake.AddStorageDomain("secret", "nfs", 900*gib, "")
	w.Domains = append(w.Domains, "far", "cinder")
	w.fake.AddStorageDomain("far", "nfs", 900*gib, uuid.NewString())
	gold := w.fake.AddDiskProfile("gold", san)
	w.fake.AddDiskProfile("silver", w.fake.AddStorageDomain("other", "nfs", gib, ""))
	for name, c := range map[string]struct {
		parameters []string
		domain     string
		format     string
		sparse     bool
		profile    string
	}{
		"most-space": {nil, w.domain, "raw", true, ""},
		"ignored":    {[]string{"fsType", "xfs", "FSTYPE", "xfs", "csi.storage.k8s.io/pvc/name", "a"}, w.domain, "raw", true, ""},
		"named":      {[]string{storageDomainName, "san", storageDomainSelectionPolicy, leastUsed}, san, "cow", true, ""},
		"thick":      {[]string{storageDomainName, "san", thinProvisioning, "false"}, san, "raw", false, ""},
		"profile":    {[]string{diskProfileName, "gold", thinProvisioning, "true"}, san, "cow", true, gold},
	} {
		v := w.step(openapi.VolumeStatusCreating, request(name, gib, c.parameters...))
		disk := w.fake.Disks()[v.ID.String()]
		if disk.Domain != c.domain || disk.Format != c.format || disk.Sparse != c.sparse || disk.Profile != c.profile {
			t.Errorf("%s: %+v", name, disk)
		}
	}
	for field, parameters := range map[string][]string{
		storageDomainName:            {storageDomainName, "secret"},
		storageDomainSelectionPolicy: {storageDomainSelectionPolicy, "random"},
		diskProfileName:              {diskProfileName, "silver"},
		thinProvisioning:             {thinProvisioning, "maybe"},
		"typo":                       {"typo", ""},
	} {
		_, err := w.Create(t.Context(), w.cluster.ID, request("bad", gib, parameters...))
		var errs validation.Errors
		if !errors.As(err, &errs) || len(errs) != 1 || errs[0].Field != "parameters."+field {
			t.Errorf("%s: %v", field, err)
		}
	}
	if _, err := w.Create(t.Context(), w.cluster.ID, request("bad", gib, storageDomainName, "san", diskProfileName, "gold")); err == nil {
		t.Error("a domain and a profile")
	}
	_, err := w.Create(t.Context(), w.cluster.ID, request("bad", gib, storageDomainName, "far"))
	w.conflict(err, "data center")
	w.fake.AddStorageDomain("cinder", "managed_block_storage", gib, "")
	_, err = w.Create(t.Context(), w.cluster.ID, request("bad", gib, storageDomainName, "cinder"))
	w.conflict(err, "managed_block_storage")
	w.Domains = nil
	_, err = w.Create(t.Context(), w.cluster.ID, request("bad", gib))
	w.conflict(err, "storage-domains is not set")
	// what is there stays usable
	w.step(openapi.VolumeStatusCreating, request("named", gib))
}

func TestOthersAreOutOfReach(t *testing.T) {
	w := start(t)
	ctx := t.Context()
	id, node := w.ready("a", gib), w.addNode(w.cluster)
	other := w.addCluster("other")
	foreign := w.addNode(other)
	for _, volume := range []string{id, uuid.NewString(), "no-uuid"} {
		if _, err := w.Get(ctx, other.ID, volume); !errors.Is(err, ErrNotFound) {
			t.Errorf("read %s: %v", volume, err)
		}
		if _, err := w.Expand(ctx, other.ID, volume, 9*gib); !errors.Is(err, ErrNotFound) {
			t.Errorf("expand %s: %v", volume, err)
		}
		if _, err := w.Attach(ctx, other.ID, volume, foreign); !errors.Is(err, ErrNotFound) {
			t.Errorf("attach %s: %v", volume, err)
		}
		w.gone(true)(w.Delete(ctx, other.ID, volume))
	}
	for _, vm := range []string{foreign, uuid.NewString(), "no-uuid"} {
		if _, err := w.Attach(ctx, w.cluster.ID, id, vm); !errors.Is(err, ErrNoNode) {
			t.Errorf("to %s: %v", vm, err)
		}
		w.gone(true)(w.Detach(ctx, w.cluster.ID, id, vm))
	}
	if _, err := w.Attach(ctx, w.cluster.ID, id, node); err != nil {
		t.Fatal(err)
	}
	w.gone(true)(w.Detach(ctx, other.ID, id, node))
	if disk := w.fake.Disks()[id]; disk.VM != node || disk.Status != "ok" {
		t.Errorf("%+v", disk)
	}
}

func TestSnapshotKeepsTheVolume(t *testing.T) {
	w := start(t)
	ctx, cluster := t.Context(), w.cluster.ID
	id, node := w.ready("a", gib), w.addNode(w.cluster)
	if _, err := w.Attach(ctx, cluster, id, node); err != nil {
		t.Fatal(err)
	}
	w.fake.Snapshot(id, true)
	for range 3 {
		_, err := w.Detach(ctx, cluster, id, node)
		w.conflict(err, "has a snapshot")
	}
	w.fake.Snapshot(id, false)
	w.gone(true)(w.Detach(ctx, cluster, id, node))
	if got := w.reasons(); got != "VolumeCreated VolumeNotDetached" {
		t.Errorf("events: %s", got)
	}
}

// Only the engine itself can say that a volume is not attached.
func TestDetachIsSureOfIt(t *testing.T) {
	w := start(t)
	ctx, cluster := t.Context(), w.cluster.ID
	id, node := w.ready("a", gib), w.addNode(w.cluster)
	if _, err := w.Attach(ctx, cluster, id, node); err != nil {
		t.Fatal(err)
	}
	w.fake.Fail("getDiskAttachment", fake.Status(http.StatusInternalServerError))
	if gone, err := w.Detach(ctx, cluster, id, node); gone || err == nil {
		t.Errorf("%t, %v", gone, err)
	}
	w.fake.Fail("deleteDiskAttachment", fake.Cut())
	if gone, err := w.Detach(ctx, cluster, id, node); gone || err == nil {
		t.Errorf("%t, %v", gone, err)
	}
	w.fake.Deactivate(id)
	_, err := w.Attach(ctx, cluster, id, node)
	w.conflict(err, "deactivated")
	// with the VM the attachment goes, and the disk stays
	w.fake.Remove(node)
	w.gone(true)(w.Detach(ctx, cluster, id, node))
	if _, err := w.Attach(ctx, cluster, id, node); !errors.Is(err, ErrNoNode) {
		t.Errorf("a deleted VM: %v", err)
	}
}

func TestDeletionOfTheCluster(t *testing.T) {
	w := start(t)
	ctx, cluster := t.Context(), w.cluster.ID
	id := w.ready("data", gib)
	var volumes *store.VolumesError
	if _, err := w.db.DeleteCluster(ctx, cluster, "admin@internal", false); !errors.As(err, &volumes) || volumes.Count != 1 {
		t.Fatalf("with a volume: %v", err)
	}
	w.gone(false)(w.Delete(ctx, cluster, id))
	w.step(openapi.VolumeStatusCreating, request("unfinished", gib))
	if _, err := w.db.DeleteCluster(ctx, cluster, "admin@internal", false); err != nil {
		t.Fatal(err)
	}
	_, err := w.Create(ctx, cluster, request("late", gib))
	w.conflict(err, "cluster is being deleted")
	for i := 0; ; i++ {
		left, err := w.Clean(ctx, cluster)
		if err != nil || i == 10 {
			t.Fatalf("%q, %v", left, err)
		}
		if left == "" {
			break
		}
	}
	if err := w.db.RemoveCluster(ctx, cluster); err != nil || len(w.fake.Disks()) != 0 {
		t.Errorf("%v, disks %v", err, w.fake.Disks())
	}
}
