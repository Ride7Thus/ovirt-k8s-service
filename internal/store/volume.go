package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// The states of a Volume.
const (
	VolumeCreating = "creating"
	VolumeReady    = "ready"
	VolumeDeleting = "deleting"
)

// VolumesError tells that a cluster has volumes with data.
type VolumesError struct{ Count int64 }

func (e *VolumesError) Error() string {
	return fmt.Sprintf("the cluster has %d persistent volumes", e.Count)
}

// AddVolume stores a volume before its disk is made. The id is made here. ErrExists: the cluster has
// one with this name. ErrClusterClosed: it is being deleted.
func (s *Store) AddVolume(ctx context.Context, row *Volume) error {
	row.ID, row.State = uuid.New(), VolumeCreating
	return exists(s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		cluster, err := lockCluster(tx, row.ClusterID)
		if err != nil {
			return err
		}
		if cluster.Status == openapi.ClusterStatusDELETING {
			return ErrClusterClosed
		}
		return tx.Create(row).Error
	}))
}

// Volume returns a volume of a cluster, or ErrNotFound.
func (s *Store) Volume(ctx context.Context, cluster, id uuid.UUID) (*Volume, error) {
	var row Volume
	return &row, s.take(ctx, &row, "cluster_id = ? AND id = ?", cluster, id)
}

// VolumeNamed returns the volume of a cluster with a name, or ErrNotFound.
func (s *Store) VolumeNamed(ctx context.Context, cluster uuid.UUID, name string) (*Volume, error) {
	var row Volume
	return &row, s.take(ctx, &row, "cluster_id = ? AND name = ?", cluster, name)
}

// Volumes returns the volumes of a cluster by their names.
func (s *Store) Volumes(ctx context.Context, cluster uuid.UUID) ([]Volume, error) {
	var rows []Volume
	err := s.db.WithContext(ctx).Where("cluster_id = ?", cluster).Order("name").Find(&rows).Error
	return rows, err
}

// TryVolume stores that the disk of a volume is about to be asked for. ErrNotFound: nobody wants the
// volume any more.
func (s *Store) TryVolume(ctx context.Context, row *Volume, now time.Time) error {
	// as exact as the database, for ForgetVolume
	now = now.Truncate(time.Microsecond)
	row.TriedAt = &now
	return s.changeVolume(ctx, row, "tried_at")
}

// UntryVolume stores that the engine has not got the last request for the disk.
func (s *Store) UntryVolume(ctx context.Context, row *Volume) error {
	row.TriedAt = nil
	return s.changeVolume(ctx, row, "tried_at")
}

// TouchVolume stores that somebody waits for a volume that is being made.
func (s *Store) TouchVolume(ctx context.Context, row *Volume, now time.Time) error {
	row.UpdatedAt = now
	result := s.db.WithContext(ctx).Model(row).Where("state = ?", VolumeCreating).UpdateColumn("updated_at", now)
	if result.Error == nil && result.RowsAffected == 0 {
		return ErrNotFound
	}
	return result.Error
}

// SetVolumeMade stores that the engine has the disk.
func (s *Store) SetVolumeMade(ctx context.Context, row *Volume) error {
	row.Made = true
	return s.changeVolume(ctx, row, "made")
}

func (s *Store) changeVolume(ctx context.Context, row *Volume, column string) error {
	result := s.db.WithContext(ctx).Model(row).Where("state = ?", VolumeCreating).Select(column, "updated_at").Updates(*row)
	if result.Error == nil && result.RowsAffected == 0 {
		return ErrNotFound
	}
	return result.Error
}

// SetVolumeReady stores that a new volume can be used, with an event.
func (s *Store) SetVolumeReady(ctx context.Context, row *Volume) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row.State, row.Made = VolumeReady, true
		result := tx.Model(row).Where("state = ?", VolumeCreating).Select("state", "made", "updated_at").Updates(*row)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		return volumeEvent(tx, row, openapi.EventTypeNormal, "VolumeCreated", "The volume "+row.Name+" is created")
	})
}

// SetVolumeSize stores the size a user has asked for, with an event.
func (s *Store) SetVolumeSize(ctx context.Context, row *Volume, size int64) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row.SizeBytes = size
		if err := tx.Model(row).Select("size_bytes", "updated_at").Updates(*row).Error; err != nil {
			return err
		}
		return volumeEvent(tx, row, openapi.EventTypeNormal, "VolumeExpanded",
			fmt.Sprintf("The volume %s gets %d MiB", row.Name, size>>20))
	})
}

// SetVolumeProblem stores why a volume cannot be detached from a VM, "" when it was, with an event
// for a new reason.
func (s *Store) SetVolumeProblem(ctx context.Context, row *Volume, vm uuid.UUID, problem string) error {
	if deref(row.Problem) == problem {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row.Problem = nil
		if problem != "" {
			row.Problem = &problem
		}
		if err := tx.Model(row).Select("problem", "updated_at").Updates(*row).Error; err != nil || problem == "" {
			return err
		}
		id := vm.String()
		return tx.Create(&Event{
			ClusterID: row.ClusterID, Type: openapi.EventTypeWarning, Reason: "VolumeNotDetached", ResourceID: &id,
			Message: "The volume " + row.Name + " cannot be detached from the VM " + id + ": " + problem,
		}).Error
	})
}

// MarkVolumeDeleting has nobody use a volume any more, and reads the row again. ErrNotFound: it is
// deleted.
func (s *Store) MarkVolumeDeleting(ctx context.Context, row *Volume) error {
	row.State = VolumeDeleting
	result := s.db.WithContext(ctx).Model(row).Clauses(clause.Returning{}).Select("state", "updated_at").Updates(*row)
	if result.Error == nil && result.RowsAffected == 0 {
		return ErrNotFound
	}
	return result.Error
}

// RemoveVolume forgets a volume whose disk is gone, with an event if there was one.
func (s *Store) RemoveVolume(ctx context.Context, row *Volume) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Delete(&Volume{ID: row.ID})
		if result.Error != nil || result.RowsAffected == 0 || !row.Made {
			return result.Error
		}
		return volumeEvent(tx, row, openapi.EventTypeNormal, "VolumeDeleted", "The volume "+row.Name+" is deleted")
	})
}

// ForgetVolume forgets a volume that could not be made, unless another request is at it.
func (s *Store) ForgetVolume(ctx context.Context, row *Volume) error {
	return s.db.WithContext(ctx).Where("state = ? AND tried_at = ?", VolumeCreating, row.TriedAt).Delete(&Volume{ID: row.ID}).Error
}

func volumeEvent(tx *gorm.DB, row *Volume, kind openapi.EventType, reason, message string) error {
	id := row.ID.String()
	return tx.Create(&Event{ClusterID: row.ClusterID, Type: kind, Reason: reason, ResourceID: &id, Message: message}).Error
}

// NodeOf returns a node of a cluster, or ErrNotFound.
func (s *Store) NodeOf(ctx context.Context, cluster, vm uuid.UUID) (*Node, error) {
	var row Node
	return &row, s.take(ctx, &row, "cluster_id = ? AND vm_id = ?", cluster, vm)
}

// volumesWithData counts the volumes of a cluster that may hold data. The lock on the cluster keeps new
// ones out.
func volumesWithData(tx *gorm.DB, cluster uuid.UUID) (int64, error) {
	var count int64
	err := tx.Model(&Volume{}).Where("cluster_id = ? AND state = ?", cluster, VolumeReady).Count(&count).Error
	return count, err
}
