package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// Backups has the files of the backups; *backups.Service does.
type Backups interface {
	Delete(ctx context.Context, cluster, id uuid.UUID, user string) error
}

var errNoBackup = &Error{Status: http.StatusNotFound, Detail: "Backup not found"}

func backupOf(row *store.Backup) openapi.Backup {
	return openapi.Backup{
		ID: row.ID, Status: row.Status, StatusReason: row.StatusReason, Reason: row.Reason,
		KubernetesVersion: row.KubernetesVersion, PlatformVersion: row.Patch, SizeBytes: row.SizeBytes, User: row.UserName,
		CreatedAt: row.CreatedAt, FinishedAt: row.FinishedAt,
	}
}

// ListBackups returns the backups of a cluster.
func (h handlers) ListBackups(ctx context.Context, request openapi.ListBackupsRequestObject) (openapi.ListBackupsResponseObject, error) {
	if _, err := h.cluster(ctx, request.ClusterID); err != nil {
		return nil, err
	}
	rows, err := h.Clusters.Backups(ctx, request.ClusterID)
	if err != nil {
		return nil, err
	}
	answer := openapi.ListBackups200JSONResponse{}
	for i := range rows {
		answer = append(answer, backupOf(&rows[i]))
	}
	return answer, nil
}

// CreateBackup asks for a backup; package backups makes it.
func (h handlers) CreateBackup(ctx context.Context, request openapi.CreateBackupRequestObject) (openapi.CreateBackupResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	row, err := h.Clusters.AddBackup(ctx, request.ClusterID, openapi.BackupReasonUser, user)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, errNoCluster
	case errors.Is(err, store.ErrClusterClosed):
		return nil, &Error{Status: http.StatusConflict, Detail: "The cluster is being deleted"}
	case errors.Is(err, store.ErrNotActive):
		return nil, &Error{Status: http.StatusConflict, Detail: "The cluster is not active"}
	case err != nil:
		return nil, err
	}
	return openapi.CreateBackup202JSONResponse(backupOf(row)), nil
}

// DeleteBackup deletes a backup and its file.
func (h handlers) DeleteBackup(ctx context.Context, request openapi.DeleteBackupRequestObject) (openapi.DeleteBackupResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := h.cluster(ctx, request.ClusterID); err != nil {
		return nil, err
	}
	err = h.Backups.Delete(ctx, request.ClusterID, request.BackupID, user)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, errNoBackup
	case errors.Is(err, store.ErrInUse):
		return nil, &Error{Status: http.StatusConflict, Detail: "The cluster is being restored from this backup"}
	}
	return openapi.DeleteBackup204Response{}, err
}

// RestoreCluster has a cluster go back to a backup; the controller replaces the control plane VM.
func (h handlers) RestoreCluster(ctx context.Context, request openapi.RestoreClusterRequestObject) (openapi.RestoreClusterResponseObject, error) {
	user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	row, err := h.Clusters.RestoreCluster(ctx, request.ClusterID, request.Body.BackupID, user)
	conflict := func(detail string) (openapi.RestoreClusterResponseObject, error) {
		return nil, &Error{Status: http.StatusConflict, Detail: detail}
	}
	var (
		newer *store.NewerError
		unfit *store.VersionError
	)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, errNoCluster
	case errors.Is(err, store.ErrNoBackup):
		return nil, invalid("backup_id", "is not a finished backup of this cluster")
	case errors.Is(err, store.ErrClusterClosed):
		return conflict("The cluster is being deleted")
	case errors.Is(err, store.ErrNotActive):
		return conflict("The cluster is not active")
	case errors.Is(err, store.ErrSeveral):
		return conflict("This version of the service restores only clusters with one control plane node")
	case errors.Is(err, store.ErrNoDataDisk):
		return conflict("The control plane has no data disk: it cannot be replaced")
	case errors.As(err, &newer):
		return conflict("These node groups are newer than the backup, delete them first: " + strings.Join(newer.Groups, ", "))
	case errors.As(err, &unfit):
		return conflict(unfit.Reason)
	case err != nil:
		return nil, err
	}
	c, err := h.one(ctx, row)
	return openapi.RestoreCluster200JSONResponse(c), err
}
