package store

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

var (
	// ErrExists tells that the name is taken.
	ErrExists = errors.New("the name is taken")
	// ErrInUse tells that something still needs the row.
	ErrInUse = errors.New("in use")
)

// Versions returns the catalog.
func (s *Store) Versions(ctx context.Context) ([]KubernetesVersion, error) {
	var rows []KubernetesVersion
	// 1.9 before 1.10
	err := s.db.WithContext(ctx).Order("string_to_array(version, '.')::int[]").Find(&rows).Error
	return rows, err
}

// Version returns a version of the catalog, or ErrNotFound.
func (s *Store) Version(ctx context.Context, version string) (*KubernetesVersion, error) {
	var row KubernetesVersion
	if err := s.take(ctx, &row, "version = ?", version); err != nil {
		return nil, err
	}
	return &row, nil
}

// AddVersion adds a version, or returns ErrExists.
func (s *Store) AddVersion(ctx context.Context, row *KubernetesVersion) error {
	return exists(s.db.WithContext(ctx).Create(row).Error)
}

func exists(err error) error {
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return ErrExists
	}
	return err
}

// UpdateVersion stores the patch, the template and the status of a version.
func (s *Store) UpdateVersion(ctx context.Context, row *KubernetesVersion) error {
	return changed(s.db.WithContext(ctx).Model(row).Select("patch", "template_id", "status", "updated_at").Updates(*row))
}

func changed(result *gorm.DB) error {
	if result.Error == nil && result.RowsAffected == 0 {
		return ErrNotFound
	}
	return result.Error
}

// DeleteVersion deletes a version, unless a cluster has it: ErrInUse.
func (s *Store) DeleteVersion(ctx context.Context, version string) error {
	err := changed(s.db.WithContext(ctx).Delete(&KubernetesVersion{Version: version}))
	if errors.Is(err, gorm.ErrForeignKeyViolated) {
		return ErrInUse
	}
	return err
}
