package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// LoadBalancers returns the application load balancers of a cluster as they were seen last.
func (s *Store) LoadBalancers(ctx context.Context, cluster uuid.UUID) ([]openapi.LoadBalancer, error) {
	var row ClusterLoadBalancers
	err := s.take(ctx, &row, "cluster_id = ?", cluster)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return row.Items, err
}

// SetLoadBalancers stores the application load balancers of a cluster.
func (s *Store) SetLoadBalancers(ctx context.Context, cluster uuid.UUID, items []openapi.LoadBalancer) error {
	// UpdateAll would leave out a column with a default
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "cluster_id"}}, DoUpdates: clause.AssignmentColumns([]string{"items", "updated_at"}),
	}).Create(&ClusterLoadBalancers{ClusterID: cluster, Items: append([]openapi.LoadBalancer{}, items...)}).Error
}
