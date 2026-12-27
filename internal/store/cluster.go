package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Cluster returns a cluster, or ErrNotFound.
func (s *Store) Cluster(ctx context.Context, id uuid.UUID) (*Cluster, error) {
	var row Cluster
	err := s.db.WithContext(ctx).Where("id = ?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// AddEvent stores something that happened to a cluster. Users read the message: no secrets.
func (s *Store) AddEvent(ctx context.Context, event Event) error {
	return s.db.WithContext(ctx).Create(&event).Error
}
