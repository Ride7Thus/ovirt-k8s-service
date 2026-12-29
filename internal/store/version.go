package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	// ErrExists tells that the name is taken.
	ErrExists = errors.New("the name is taken")
	// ErrInUse tells that something still needs the row.
	ErrInUse = errors.New("in use")
	// ErrNoImage tells that a version has no image of an operating system.
	ErrNoImage = errors.New("there is no such image")
)

func withImages(db *gorm.DB) *gorm.DB {
	return db.Preload("Images", func(db *gorm.DB) *gorm.DB { return db.Order("os") })
}

// Versions returns the catalog.
func (s *Store) Versions(ctx context.Context) ([]KubernetesVersion, error) {
	var rows []KubernetesVersion
	// 1.9 before 1.10
	err := withImages(s.db.WithContext(ctx)).Order("string_to_array(version, '.')::int[]").Find(&rows).Error
	return rows, err
}

// Version returns a version of the catalog, or ErrNotFound.
func (s *Store) Version(ctx context.Context, version string) (*KubernetesVersion, error) {
	var row KubernetesVersion
	if err := notFound(withImages(s.db.WithContext(ctx)).Take(&row, "version = ?", version).Error); err != nil {
		return nil, err
	}
	return &row, nil
}

// AddVersion adds a version with its images, or returns ErrExists.
func (s *Store) AddVersion(ctx context.Context, row *KubernetesVersion, user string) error {
	names := make([]string, len(row.Images))
	for i, image := range row.Images {
		names[i] = image.Patch + " with " + image.OS
	}
	return exists(s.catalog(ctx, row.Version, user, "Added to the catalog: "+strings.Join(names, ", "), func(tx *gorm.DB) error {
		return tx.Create(row).Error
	}))
}

// catalog changes a version and tells the engine.
func (s *Store) catalog(ctx context.Context, version, user, message string, change func(*gorm.DB) error) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := change(tx); err != nil {
			return err
		}
		return tellEngine(tx, EngineEvent{Severity: severityNormal, Message: message}, "Kubernetes version "+version, user)
	})
}

func exists(err error) error {
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return ErrExists
	}
	return err
}

// UpdateVersion stores the status and the default operating system of a version. ErrNoImage: the
// version has no image of it.
func (s *Store) UpdateVersion(ctx context.Context, row *KubernetesVersion, user string) error {
	message := fmt.Sprintf("Changed in the catalog: %s, by default with %s", row.Status, row.DefaultOS)
	err := s.catalog(ctx, row.Version, user, message, func(tx *gorm.DB) error {
		return changed(tx.Model(row).Select("status", "default_os", "updated_at").Updates(*row))
	})
	if errors.Is(err, gorm.ErrForeignKeyViolated) {
		return ErrNoImage
	}
	return err
}

// PutVersionImage adds an image to a version, or replaces the one with the same operating system.
// ErrNotFound: there is no such version.
func (s *Store) PutVersionImage(ctx context.Context, row *KubernetesVersionImage, user string) error {
	message := fmt.Sprintf("New clusters and node groups with %s get the image of %s, the template %s", row.OS, row.Patch, row.TemplateID)
	err := s.catalog(ctx, row.Version, user, message, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "version"}, {Name: "os"}},
			DoUpdates: clause.AssignmentColumns([]string{"patch", "template_id", "updated_at"}),
		}).Create(row).Error
	})
	if errors.Is(err, gorm.ErrForeignKeyViolated) {
		return ErrNotFound
	}
	return err
}

// DeleteVersionImage deletes an image, unless it is the default one or a cluster or a node group has it: ErrInUse.
func (s *Store) DeleteVersionImage(ctx context.Context, version, os, user string) error {
	err := s.catalog(ctx, version, user, "The image with "+os+" was removed from the catalog", func(tx *gorm.DB) error {
		return changed(tx.Delete(&KubernetesVersionImage{Version: version, OS: os}))
	})
	if errors.Is(err, gorm.ErrForeignKeyViolated) {
		return ErrInUse
	}
	return err
}

func changed(result *gorm.DB) error {
	if result.Error == nil && result.RowsAffected == 0 {
		return ErrNotFound
	}
	return result.Error
}

// DeleteVersion deletes a version, unless a cluster has it: ErrInUse.
func (s *Store) DeleteVersion(ctx context.Context, version, user string) error {
	err := s.catalog(ctx, version, user, "Removed from the catalog", func(tx *gorm.DB) error {
		return changed(tx.Delete(&KubernetesVersion{Version: version}))
	})
	if errors.Is(err, gorm.ErrForeignKeyViolated) {
		return ErrInUse
	}
	return err
}
