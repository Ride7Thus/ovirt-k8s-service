package httpapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// noFiles is Backups for rows without files.
type noFiles struct{ *store.Store }

func (n noFiles) Delete(ctx context.Context, cluster, id uuid.UUID, user string) error {
	row, err := n.Backup(ctx, cluster, id)
	if err != nil {
		return err
	}
	return n.RemoveBackup(ctx, row, user)
}

func TestBackups(t *testing.T) {
	t.Parallel()
	s := startService(t)
	cluster := s.db.AddCluster(t, "prod")
	path := clustersPath + "/" + cluster.ID.String() + "/backups"
	if got := s.send(t, 200, get, path, ""); strings.TrimSpace(got) != "[]" {
		t.Error(got)
	}
	contains(t, s.send(t, 409, post, path, ""), "is not active")
	template := uuid.New()
	cluster.Status, cluster.TemplateID = openapi.ClusterStatusACTIVE, &template
	s.db.Save(t, cluster)
	var made, again openapi.Backup
	for _, to := range []*openapi.Backup{&made, &again} {
		if err := json.Unmarshal([]byte(s.send(t, 202, post, path, "")), to); err != nil {
			t.Fatal(err)
		}
	}
	if made.ID != again.ID || made.Status != openapi.BackupStatusCREATING || made.Reason != openapi.BackupReasonUser ||
		made.PlatformVersion != "1.37.4" || made.User == nil || made.SizeBytes != nil {
		t.Errorf("%+v %+v", made, again)
	}
	contains(t, s.send(t, 200, get, path, ""), made.ID.String())
	contains(t, s.send(t, 404, remove, path+"/"+uuid.NewString(), ""), "Backup not found")
	s.send(t, 204, remove, path+"/"+made.ID.String(), "")
	for _, method := range []string{get, post} {
		contains(t, s.send(t, 404, method, clustersPath+"/"+uuid.NewString()+"/backups", ""), "Cluster not found")
	}
	contains(t, s.send(t, 404, remove, clustersPath+"/"+uuid.NewString()+"/backups/"+made.ID.String(), ""), "Cluster not found")

	from := &store.Backup{
		ID: uuid.New(), ClusterID: cluster.ID, Status: openapi.BackupStatusAVAILABLE, Reason: openapi.BackupReasonSchedule,
		KubernetesVersion: "1.37", Patch: "1.37.4", TemplateID: template, CreatedAt: time.Now(),
	}
	s.db.Insert(t, from)
	restore, body := clustersPath+"/"+cluster.ID.String()+"/restore", `{"backup_id":"`+from.ID.String()+`"}`
	contains(t, s.send(t, 422, post, restore, `{"backup_id":"`+uuid.NewString()+`"}`), `"field":"backup_id"`, "not a finished backup")
	contains(t, s.send(t, 404, post, clustersPath+"/"+uuid.NewString()+"/restore", body), "Cluster not found")
	contains(t, s.send(t, 200, post, restore, body), `"status":"UPDATING"`)
	contains(t, s.send(t, 409, remove, path+"/"+from.ID.String(), ""), "is being restored from")
	contains(t, s.send(t, 409, post, path, ""), "is not active")
	var err error
	if cluster, err = s.db.Cluster(t.Context(), cluster.ID); err != nil {
		t.Fatal(err)
	}
	cluster.Status = openapi.ClusterStatusDELETING
	s.db.Save(t, cluster)
	contains(t, s.send(t, 409, post, path, ""), "being deleted")
	contains(t, s.send(t, 409, post, restore, body), "being deleted")
}
