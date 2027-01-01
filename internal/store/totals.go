package store

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// StorageTotal is what a cluster has of volumes and backups.
type StorageTotal struct {
	Volumes, VolumeBytes int64
	// LastBackup is when the newest backup was finished, nil without one
	LastBackup *time.Time
}

// StorageTotals returns the ones of the clusters that have any.
func (s *Store) StorageTotals(ctx context.Context) (map[uuid.UUID]StorageTotal, error) {
	var volumes []struct {
		ClusterID    uuid.UUID
		Count, Bytes int64
	}
	if err := s.db.WithContext(ctx).Model(&Volume{}).Where("state = ?", VolumeReady).Group("cluster_id").
		Select("cluster_id, COUNT(*) AS count, SUM(size_bytes)::bigint AS bytes").Scan(&volumes).Error; err != nil {
		return nil, err
	}
	var backups []struct {
		ClusterID uuid.UUID
		Last      time.Time
	}
	if err := s.db.WithContext(ctx).Model(&Backup{}).Where("status = ? AND finished_at IS NOT NULL", openapi.BackupStatusAVAILABLE).Group("cluster_id").
		Select("cluster_id, MAX(finished_at) AS last").Scan(&backups).Error; err != nil {
		return nil, err
	}
	totals := map[uuid.UUID]StorageTotal{}
	for _, v := range volumes {
		totals[v.ClusterID] = StorageTotal{Volumes: v.Count, VolumeBytes: v.Bytes}
	}
	for _, b := range backups {
		total := totals[b.ClusterID]
		total.LastBackup = &b.Last
		totals[b.ClusterID] = total
	}
	return totals, nil
}
