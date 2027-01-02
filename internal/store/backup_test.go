package store

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

func TestBackups(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	ctx, id := t.Context(), s.addCluster(t, "prod")
	add := func() (*Backup, error) { return s.AddBackup(ctx, id, openapi.BackupReasonUser, "admin@internal") }
	if _, err := s.AddBackup(ctx, uuid.New(), openapi.BackupReasonUser, ""); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	patch := "1.37.5"
	s.set(t, &Cluster{ID: id}, "platform_version", patch)
	s.set(t, &Cluster{ID: id}, "template_id", id)
	for status, want := range map[openapi.ClusterStatus]error{
		openapi.ClusterStatusCREATING: ErrNotActive, openapi.ClusterStatusFAILED: ErrNotActive, openapi.ClusterStatusUPDATING: ErrNotActive,
		openapi.ClusterStatusDELETING: ErrClusterClosed,
	} {
		s.set(t, &Cluster{ID: id}, "status", status)
		if _, err := add(); !errors.Is(err, want) {
			t.Errorf("%s: %v", status, err)
		}
	}
	s.set(t, &Cluster{ID: id}, "status", openapi.ClusterStatusACTIVE)
	first, err := add()
	if err != nil || first.Patch != patch || first.TemplateID != id || first.KubernetesVersion != "1.37" {
		t.Fatalf("%v %+v", err, first)
	}
	if again, err := add(); err != nil || again.ID != first.ID {
		t.Errorf("two at once: %v %+v", err, again)
	}
	now, size := time.Now().UTC().Truncate(time.Microsecond), int64(7)
	first.SizeBytes, first.DataBytes, first.SHA256 = &size, &size, []byte{1}
	if err := s.SetBackupDone(ctx, first, now); err != nil {
		t.Fatal(err)
	}
	if row, err := s.Backup(ctx, id, first.ID); err != nil || row.Status != openapi.BackupStatusAVAILABLE || !row.FinishedAt.Equal(now) || *row.SizeBytes != size || len(row.SHA256) != 1 {
		t.Errorf("%v %+v", err, row)
	}
	if err := s.SetBackupDone(ctx, first, now); !errors.Is(err, ErrNotFound) {
		t.Error("done twice")
	}
	second, err := add()
	if err != nil || second.ID == first.ID {
		t.Fatalf("%v %+v", err, second)
	}
	if rows, err := s.Backups(ctx, id); err != nil || len(rows) != 2 || rows[0].ID != second.ID {
		t.Errorf("%v %+v", err, rows)
	}
	// deleted while it is made
	if err := s.RemoveBackup(ctx, second, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBackupDone(ctx, second, now); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
}

func TestRestoreCluster(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	ctx, id := t.Context(), s.addCluster(t, "prod")
	restore := func(backup uuid.UUID) error {
		_, err := s.RestoreCluster(ctx, id, backup, "admin@internal")
		return err
	}
	s.set(t, &Cluster{ID: id}, "platform_version", "1.37.5")
	s.set(t, &Cluster{ID: id}, "template_id", id)
	s.set(t, &Cluster{ID: id}, "status", openapi.ClusterStatusACTIVE)
	backup, err := s.AddBackup(ctx, id, openapi.BackupReasonUser, "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := restore(backup.ID); !errors.Is(err, ErrNoBackup) {
		t.Errorf("it is not done: %v", err)
	}
	if err := s.SetBackupDone(ctx, backup, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := restore(uuid.New()); !errors.Is(err, ErrNoBackup) {
		t.Error(err)
	}
	for status, want := range map[openapi.ClusterStatus]error{
		openapi.ClusterStatusCREATING: ErrNotActive, openapi.ClusterStatusFAILED: ErrNotActive, openapi.ClusterStatusDELETING: ErrClusterClosed,
	} {
		s.set(t, &Cluster{ID: id}, "status", status)
		if err := restore(backup.ID); !errors.Is(err, want) {
			t.Errorf("%s: %v", status, err)
		}
	}
	s.set(t, &Cluster{ID: id}, "status", openapi.ClusterStatusACTIVE)
	disk := "disk"
	resource, err := s.AddResource(ctx, Resource{ClusterID: id, Kind: ResourceDataDisk, Name: "data", Step: "x"})
	if err != nil {
		t.Fatal(err)
	}
	resource.ExternalID = &disk
	if err := s.SaveResource(ctx, resource); err != nil {
		t.Fatal(err)
	}
	vm := uuid.New()
	s.insert(t, &Node{VMID: vm, ClusterID: id, Name: "m", Role: openapi.NodeRoleControlPlane, IsInit: true, BootstrapState: openapi.NodeBootstrapStateIssued})

	s.set(t, backup, "kubernetes_version", "1.36")
	var unfit *VersionError
	if err := restore(backup.ID); !errors.As(err, &unfit) {
		t.Errorf("the version is not in the catalog: %v", err)
	}
	s.set(t, backup, "kubernetes_version", "1.37")
	if err := restore(backup.ID); err != nil {
		t.Fatal(err)
	}
	row, err := s.Cluster(ctx, id)
	if err != nil || row.Status != openapi.ClusterStatusUPDATING || *row.RestoreID != backup.ID || row.DataGeneration != 1 || row.UpdatingSince == nil {
		t.Errorf("%v %+v", err, row)
	}
	if rows, err := s.Resources(ctx, id); err != nil || len(rows) != 1 || rows[0].ExternalID != nil {
		t.Errorf("%v %+v", err, rows)
	}
	// the old VM gets nothing any more
	if _, _, err := s.InitNode(ctx, vm); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
	if err := s.RemoveBackup(ctx, backup, "x"); !errors.Is(err, ErrInUse) {
		t.Errorf("the backup is needed: %v", err)
	}
	if err := restore(backup.ID); err != nil {
		t.Errorf("once more: %v", err)
	}
}

// Of several nodes none of before has the init role any more, and a new one gets it when they are gone.
func TestRestoreSeveral(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	ctx, id := t.Context(), s.addCluster(t, "prod")
	for column, value := range map[string]any{
		"platform_version": "1.37.5", "template_id": id, "status": openapi.ClusterStatusACTIVE, "control_plane_replicas": 3, "api_seen_at": time.Now(),
	} {
		s.set(t, &Cluster{ID: id}, column, value)
	}
	backup, err := s.AddBackup(ctx, id, openapi.BackupReasonUser, "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetBackupDone(ctx, backup, time.Now()); err != nil {
		t.Fatal(err)
	}
	var old []uuid.UUID
	for i := range 3 {
		vm := uuid.New()
		old = append(old, vm)
		s.insert(t, &Node{VMID: vm, ClusterID: id, Name: vm.String(), Role: openapi.NodeRoleControlPlane, IsInit: i == 0, BootstrapState: openapi.NodeBootstrapStateReady})
	}
	for range 2 { // once more while it is under way
		row, err := s.RestoreCluster(ctx, id, backup.ID, "admin@internal")
		if err != nil || row.APISeenAt != nil || row.RestoreID == nil {
			t.Fatalf("%v %+v", err, row)
		}
	}
	if row, err := s.Cluster(ctx, id); err != nil || row.APISeenAt != nil {
		t.Errorf("%v %+v", err, row)
	}
	first, second := claimOf(id, nil), claimOf(id, nil)
	for _, vm := range old {
		if turn := s.claim(t, first); turn != (NodeTurn{}) {
			t.Fatalf("one of before is there: %+v", turn)
		}
		if err := s.RemoveNode(ctx, vm); err != nil {
			t.Fatal(err)
		}
	}
	if turn := s.claim(t, first); turn.Action != openapi.BootstrapActionInit {
		t.Errorf("%+v", turn)
	}
	if turn := s.claim(t, second); turn.Action != "" || turn.InitVM == nil || *turn.InitVM != first.VMID {
		t.Errorf("%+v", turn)
	}
	// its VM is lost before the API has answered: another one takes the backup
	if err := s.ReleaseInit(ctx, id, first.VMID); err != nil {
		t.Fatal(err)
	}
	if turn := s.claim(t, second); turn.Action != openapi.BootstrapActionInit {
		t.Errorf("%+v", turn)
	}
}

func TestStorageTotals(t *testing.T) {
	t.Parallel()
	s := migrated(t)
	ctx, id := t.Context(), s.addCluster(t, "prod")
	s.addCluster(t, "empty")
	if totals, err := s.StorageTotals(ctx); err != nil || len(totals) != 0 {
		t.Fatalf("%v %+v", err, totals)
	}
	for name, state := range map[string]string{"a": VolumeReady, "b": VolumeReady, "c": VolumeCreating} {
		s.insert(t, &Volume{ID: uuid.New(), ClusterID: id, Name: name, SizeBytes: 5 << 40, StorageDomainID: uuid.New(), Format: "cow", Sparse: true, State: state})
	}
	last := time.Now().UTC().Truncate(time.Microsecond)
	for _, finished := range []*time.Time{new(last.Add(-time.Hour)), &last, nil} {
		status := openapi.BackupStatusAVAILABLE
		if finished == nil {
			status = openapi.BackupStatusCREATING
		}
		s.insert(t, &Backup{
			ID: uuid.New(), ClusterID: id, Status: status, Reason: openapi.BackupReasonUser,
			KubernetesVersion: "1.37", Patch: "1.37.5", TemplateID: uuid.New(), FinishedAt: finished,
		})
	}
	totals, err := s.StorageTotals(ctx)
	if total := totals[id]; err != nil || len(totals) != 1 || total.Volumes != 2 || total.VolumeBytes != 10<<40 ||
		total.LastBackup == nil || !total.LastBackup.Equal(last) {
		t.Errorf("%v %+v", err, totals)
	}
}
