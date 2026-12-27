package store

import (
	"context"

	"github.com/google/uuid"
)

// Cluster returns a cluster, or ErrNotFound.
func (s *Store) Cluster(ctx context.Context, id uuid.UUID) (*Cluster, error) {
	var row Cluster
	if err := s.take(ctx, &row, "id = ?", id); err != nil {
		return nil, err
	}
	return &row, nil
}

// AddEvent stores something that happened to a cluster. Users read the message: no secrets.
func (s *Store) AddEvent(ctx context.Context, event Event) error {
	return s.db.WithContext(ctx).Create(&event).Error
}
