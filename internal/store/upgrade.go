package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// maxSkew is how many minor versions a kubelet may be older than the API.
const maxSkew = 3

var (
	// ErrUpdating tells that the control plane is being replaced.
	ErrUpdating = errors.New("the control plane is being upgraded")
	// ErrNotActive tells that a cluster does not work (yet).
	ErrNotActive = errors.New("the cluster is not active")
	// ErrNoDataDisk tells that the data of a cluster cannot move to another VM.
	ErrNoDataDisk = errors.New("the control plane has no data disk")
)

// VersionError tells why a cluster cannot get a version. Users read it.
type VersionError struct{ Reason string }

func (e *VersionError) Error() string { return e.Reason }

// SkewError tells which node groups are too old for a version.
type SkewError struct{ Groups []string }

func (e *SkewError) Error() string { return "too old: " + strings.Join(e.Groups, ", ") }

// Offers tells whether an image is another one than that of the control plane, and not an older one. In
// an upgrade any other one is good: the new VM may not come up with the one it has.
func (c *Cluster) Offers(image *KubernetesVersionImage) bool {
	return image != nil && c.TemplateID != nil && image.TemplateID != *c.TemplateID &&
		(c.PlatformVersion == nil || c.Status == openapi.ClusterStatusUPDATING || !older(image.Patch, *c.PlatformVersion))
}

// older compares versions like 1.37.4.
func older(a, b string) bool {
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(left), len(right)) {
		x, _ := strconv.Atoi(left[i])
		y, _ := strconv.Atoi(right[i])
		if x != y {
			return x < y
		}
	}
	return len(left) < len(right)
}

// minor is the 37 of 1.37.
func minor(version string) int {
	_, text, _ := strings.Cut(version, ".")
	number, _ := strconv.Atoi(text)
	return number
}

// UpgradeCluster gives the control plane the image the catalog has now for a version, "" for the one
// the cluster has; the controller replaces the VM. With that image already nothing changes. In an
// upgrade only another image of the same version is taken: that is the way out of a broken one.
func (s *Store) UpgradeCluster(ctx context.Context, id uuid.UUID, version, user string) (*Cluster, error) {
	var row *Cluster
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		if row, err = lockCluster(tx, id); err != nil {
			return err
		}
		switch row.Status {
		case openapi.ClusterStatusDELETING:
			return ErrClusterClosed
		case openapi.ClusterStatusUPDATING:
			if version != "" && version != row.KubernetesVersion {
				return ErrUpdating
			}
		case openapi.ClusterStatusACTIVE:
		default:
			return ErrNotActive
		}
		if has, err := hasDataDisk(tx, id); err != nil {
			return err
		} else if !has || row.TemplateID == nil {
			return ErrNoDataDisk
		}
		if version == "" {
			version = row.KubernetesVersion
		}
		image, err := upgradeImage(tx, row, version)
		if err != nil {
			return err
		}
		if image.TemplateID == *row.TemplateID {
			if row.Status == openapi.ClusterStatusUPDATING {
				return ErrUpdating
			}
			return nil
		}
		now := time.Now().UTC()
		row.KubernetesVersion, row.PlatformVersion, row.TemplateID = version, &image.Patch, &image.TemplateID
		row.Status, row.StatusReason, row.UpdatingSince = openapi.ClusterStatusUPDATING, nil, &now
		if err := tx.Model(row).Select("kubernetes_version", "platform_version", "template_id", "status", "status_reason", "updating_since", "updated_at").
			Updates(*row).Error; err != nil {
			return err
		}
		if err := tx.Create(&Event{
			ClusterID: id, Type: openapi.EventTypeNormal, Reason: "ClusterUpgrade", UserName: &user,
			Message: "The upgrade of the control plane to the image of " + image.Patch + " was asked for",
		}).Error; err != nil {
			return err
		}
		return touch(tx, id)
	})
	return row, err
}

// upgradeImage returns the image of a version for a control plane, if it may have it.
func upgradeImage(tx *gorm.DB, row *Cluster, version string) (*KubernetesVersionImage, error) {
	step := minor(version) - minor(row.KubernetesVersion)
	switch {
	case step < 0:
		return nil, &VersionError{"is older than the one the cluster has, " + row.KubernetesVersion}
	case step > 1:
		return nil, &VersionError{"is more than one after " + row.KubernetesVersion + ": take them one at a time"}
	}
	var entry KubernetesVersion
	err := notFound(withImages(tx).Take(&entry, "version = ?", version).Error)
	if errors.Is(err, ErrNotFound) {
		return nil, &VersionError{"is not in the catalog"}
	}
	if err != nil {
		return nil, err
	}
	if step > 0 && entry.Status != openapi.KubernetesVersionStatusAvailable {
		return nil, &VersionError{"is " + string(entry.Status) + ": clusters cannot be upgraded to it"}
	}
	image := entry.Image(row.OS)
	if image == nil {
		return nil, ErrNoImage
	}
	if step == 0 && image.TemplateID != *row.TemplateID && !row.Offers(image) {
		return nil, &VersionError{fmt.Sprintf("has an older image in the catalog, %s, than the control plane, %s", image.Patch, *row.PlatformVersion)}
	}
	var groups []NodeGroup
	if err := tx.Where("cluster_id = ?", row.ID).Order("name").Find(&groups).Error; err != nil {
		return nil, err
	}
	var late []string
	for _, g := range groups {
		if minor(version)-minor(g.KubernetesVersion) > maxSkew {
			late = append(late, g.Name)
		}
	}
	if len(late) > 0 {
		return nil, &SkewError{late}
	}
	return image, nil
}
