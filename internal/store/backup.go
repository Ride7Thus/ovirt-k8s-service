package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/seal"
)

// backupTime names a backup for users.
const backupTime = "2006-01-02 15:04 UTC"

// Keys are the ones that encrypt the secrets.
func (s *Store) Keys() *seal.Keys { return s.keys }

// AddBackup asks for a backup of a cluster; user is "" for one of the service itself. While one is being
// made that one is returned. ErrNotActive: the cluster has no data yet. ErrClusterClosed: it is being
// deleted.
func (s *Store) AddBackup(ctx context.Context, cluster uuid.UUID, reason openapi.BackupReason, user string) (*Backup, error) {
	var row Backup
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		of, err := lockCluster(tx, cluster)
		if err != nil {
			return err
		}
		switch {
		case of.Status == openapi.ClusterStatusDELETING:
			return ErrClusterClosed
		// in an upgrade the cluster has the version it is to get
		case of.Status != openapi.ClusterStatusACTIVE, of.PlatformVersion == nil, of.TemplateID == nil:
			return ErrNotActive
		}
		return addBackup(tx, of, &row, reason, user)
	})
	return &row, err
}

func addBackup(tx *gorm.DB, of *Cluster, row *Backup, reason openapi.BackupReason, user string) error {
	err := notFound(tx.Take(row, "cluster_id = ? AND status = ?", of.ID, openapi.BackupStatusCREATING).Error)
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	*row = Backup{
		ID: uuid.New(), ClusterID: of.ID, Status: openapi.BackupStatusCREATING, Reason: reason,
		KubernetesVersion: of.KubernetesVersion, Patch: *of.PlatformVersion, TemplateID: *of.TemplateID,
	}
	if user != "" {
		row.UserName = &user
	}
	return tx.Create(row).Error
}

// Backups returns the backups of a cluster, the newest first.
func (s *Store) Backups(ctx context.Context, cluster uuid.UUID) ([]Backup, error) {
	var rows []Backup
	err := s.db.WithContext(ctx).Where("cluster_id = ?", cluster).Order("created_at DESC, id").Find(&rows).Error
	return rows, err
}

// Backup returns a backup of a cluster, or ErrNotFound.
func (s *Store) Backup(ctx context.Context, cluster, id uuid.UUID) (*Backup, error) {
	var row Backup
	return &row, s.take(ctx, &row, "cluster_id = ? AND id = ?", cluster, id)
}

// SetBackupProblem stores why a backup could not be made, with an event for a new reason.
func (s *Store) SetBackupProblem(ctx context.Context, row *Backup, problem string) error {
	if deref(row.StatusReason) == problem {
		return nil
	}
	row.StatusReason = &problem
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(row).Select("status_reason").Updates(*row)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		return tx.Create(&Event{ClusterID: row.ClusterID, Type: openapi.EventTypeWarning, Reason: "BackupFailed", Message: "The cluster is not backed up: " + problem}).Error
	})
}

// SetBackupDone stores that the file of a backup is there. ErrNotFound: nobody wants it any more. There
// is an event for the ones users have asked for, and when the one before had a problem.
func (s *Store) SetBackupDone(ctx context.Context, row *Backup, now time.Time) error {
	tell := row.UserName != nil || row.StatusReason != nil
	row.Status, row.StatusReason, row.FinishedAt = openapi.BackupStatusAVAILABLE, nil, &now
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(row).Where("status = ?", openapi.BackupStatusCREATING).
			Select("status", "status_reason", "finished_at", "data_bytes", "sha256", "size_bytes").Updates(*row)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		if tell {
			if err := tx.Create(&Event{ClusterID: row.ClusterID, Type: openapi.EventTypeNormal, Reason: "BackupCreated", UserName: row.UserName, Message: "The cluster is backed up"}).Error; err != nil {
				return err
			}
		}
		return touch(tx, row.ClusterID)
	})
}

// RemoveBackup forgets a backup, with an event when a user has asked for that. ErrInUse: the cluster is
// going back to it.
func (s *Store) RemoveBackup(ctx context.Context, row *Backup, user string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		cluster, err := lockCluster(tx, row.ClusterID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if cluster.RestoreID != nil && *cluster.RestoreID == row.ID {
			return ErrInUse
		}
		result := tx.Delete(&Backup{ID: row.ID})
		if result.Error != nil || result.RowsAffected == 0 || user == "" {
			return result.Error
		}
		return tx.Create(&Event{
			ClusterID: row.ClusterID, Type: openapi.EventTypeNormal, Reason: "BackupDeleted", UserName: &user,
			Message: "The backup of " + row.CreatedAt.UTC().Format(backupTime) + " is deleted",
		}).Error
	})
}
