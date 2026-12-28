package store

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// NodeGroups returns the node groups of clusters by their names.
func (s *Store) NodeGroups(ctx context.Context, clusters ...uuid.UUID) ([]NodeGroup, error) {
	var rows []NodeGroup
	err := s.db.WithContext(ctx).Where("cluster_id IN ?", clusters).Order("name").Find(&rows).Error
	return rows, err
}

// NodeGroup returns a node group, or ErrNotFound.
func (s *Store) NodeGroup(ctx context.Context, id uuid.UUID) (*NodeGroup, error) {
	var row NodeGroup
	if err := s.take(ctx, &row, "id = ?", id); err != nil {
		return nil, err
	}
	return &row, nil
}

// AddNodeGroup stores a new node group; its id is made here. ErrNotFound: there is no such cluster.
// ErrClusterClosed: it failed or is being deleted. ErrExists: the name is taken in the cluster.
func (s *Store) AddNodeGroup(ctx context.Context, row *NodeGroup, user string) error {
	row.ID, row.Status = uuid.New(), openapi.NodeGroupStatusCREATING
	return exists(s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		cluster, err := lockCluster(tx, row.ClusterID)
		if err != nil {
			return err
		}
		if cluster.Status == openapi.ClusterStatusDELETING || cluster.Status == openapi.ClusterStatusFAILED {
			return ErrClusterClosed
		}
		if err := tx.Create(row).Error; err != nil {
			return err
		}
		return groupEvent(tx, row, user, "NodeGroupCreated", "The creation of the node group "+row.Name+" was asked for")
	}))
}

// groupEvent stores what a user has asked for, and has the controller look at it.
func groupEvent(tx *gorm.DB, row *NodeGroup, user, reason, message string) error {
	id := row.ID.String()
	if err := tx.Create(&Event{
		ClusterID: row.ClusterID, Type: openapi.EventTypeNormal, Reason: reason, Message: message, ResourceID: &id, UserName: &user,
	}).Error; err != nil {
		return err
	}
	return touch(tx, row.ClusterID)
}

func touch(tx *gorm.DB, cluster uuid.UUID) error {
	// not updated_at: the cluster itself has not changed
	return tx.Model(&Cluster{ID: cluster}).UpdateColumn("touched_at", gorm.Expr("clock_timestamp()")).Error
}

// TouchGroup has the controller look at the cluster of a group of ovirt-autoscaling now. It returns
// false when the group is not one of this service.
func (s *Store) TouchGroup(ctx context.Context, group uuid.UUID) (bool, error) {
	var resource Resource
	err := s.take(ctx, &resource, "kind = ? AND external_id = ?", ResourceAutoscalingGroup, group.String())
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, touch(s.db.WithContext(ctx), resource.ClusterID)
}

// ErrGroupClosed tells that a node group is being deleted.
var ErrGroupClosed = errors.New("the node group is being deleted")

// ChangeNodeGroup changes what a user may change of a node group. An error of change is returned as
// it is, and nothing is stored. ErrGroupClosed, ErrClusterClosed: it is being deleted.
func (s *Store) ChangeNodeGroup(ctx context.Context, id uuid.UUID, user string, change func(*NodeGroup) error) (*NodeGroup, error) {
	var row NodeGroup
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockNodeGroup(tx, id, &row); err != nil {
			return err
		}
		if row.Status == openapi.NodeGroupStatusDELETING {
			return ErrGroupClosed
		}
		cluster, err := lockCluster(tx, row.ClusterID)
		if err != nil {
			return err
		}
		if cluster.Status == openapi.ClusterStatusDELETING {
			return ErrClusterClosed
		}
		labels, taints := row.Labels, row.Taints
		if err := change(&row); err != nil {
			return err
		}
		retire(&row, labels, taints)
		if row.Status == openapi.NodeGroupStatusFAILED {
			// maybe it was what is changed now
			row.Status, row.StatusReason = openapi.NodeGroupStatusCREATING, nil
		}
		// it has its time for the new size
		row.ShortSince = nil
		if err := tx.Model(&row).Select("min_size", "desired_size", "max_size", "cpu", "memory_gb", "disk_size_gb", "labels", "taints",
			"retired_labels", "retired_taints", "status", "status_reason", "short_since", "updated_at").Updates(row).Error; err != nil {
			return err
		}
		return groupEvent(tx, &row, user, "NodeGroupChanged", "A change of the node group "+row.Name+" was asked for")
	})
	return &row, err
}

// lockNodeGroup comes before a lock of the cluster. The lock is the weaker one: a node that is added
// to the group, with the cluster locked, does not wait for it.
func lockNodeGroup(tx *gorm.DB, id uuid.UUID, row *NodeGroup) error {
	return notFound(tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"}).Where("id = ?", id).Take(row).Error)
}

// retire remembers the labels and taints a change has taken away: a node may still have them, now or
// when it comes with the configuration of before.
func retire(row *NodeGroup, labels map[string]string, taints []openapi.Taint) {
	for key := range labels {
		if !slices.Contains(row.RetiredLabels, key) {
			row.RetiredLabels = append(row.RetiredLabels, key)
		}
	}
	row.RetiredLabels = slices.DeleteFunc(row.RetiredLabels, func(key string) bool { _, has := row.Labels[key]; return has })
	slices.Sort(row.RetiredLabels)
	same := func(a openapi.Taint) func(openapi.Taint) bool {
		return func(b openapi.Taint) bool { return a.Key == b.Key && a.Effect == b.Effect }
	}
	for _, taint := range taints {
		if !slices.ContainsFunc(row.RetiredTaints, same(taint)) {
			row.RetiredTaints = append(row.RetiredTaints, taint)
		}
	}
	row.RetiredTaints = slices.DeleteFunc(row.RetiredTaints, func(t openapi.Taint) bool { return slices.ContainsFunc(row.Taints, same(t)) })
	// nil would be stored as NULL
	row.RetiredLabels, row.RetiredTaints = append([]string{}, row.RetiredLabels...), append([]openapi.Taint{}, row.RetiredTaints...)
	row.Taints = append([]openapi.Taint{}, row.Taints...)
	if row.Labels == nil {
		row.Labels = map[string]string{}
	}
}

// DeleteNodeGroup marks a node group for deletion; the controller does the rest. now: without
// draining the nodes; it can be asked for later too.
func (s *Store) DeleteNodeGroup(ctx context.Context, id uuid.UUID, user string, now bool) (*NodeGroup, error) {
	var row NodeGroup
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockNodeGroup(tx, id, &row); err != nil {
			return err
		}
		if row.Status == openapi.NodeGroupStatusDELETING && (row.DeleteNow || !now) {
			return nil
		}
		row.Status, row.StatusReason, row.DeleteNow = openapi.NodeGroupStatusDELETING, nil, now
		if err := tx.Model(&row).Select("status", "status_reason", "delete_now", "updated_at").Updates(row).Error; err != nil {
			return err
		}
		message := "The deletion of the node group " + row.Name + " was asked for"
		if now {
			message += ", without draining its nodes"
		}
		if err := groupEvent(tx, &row, user, "NodeGroupDeleting", message); err != nil {
			return err
		}
		// nothing was made for it yet, and without its row nothing will be: the cluster may be FAILED,
		// and then no pass looks at it
		var made int64
		if err := tx.Model(&Resource{}).Where("node_group_id = ?", id).Count(&made).Error; err != nil || made > 0 {
			return err
		}
		return forget(tx, &row)
	})
	return &row, err
}

// SetNodeGroupStatus stores what the controller has found out, unless a user has deleted the group.
// The event is for a status that is new.
func (s *Store) SetNodeGroupStatus(ctx context.Context, row *NodeGroup, status openapi.NodeGroupStatus, reason *string, short *time.Time, event *Event) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&NodeGroup{ID: row.ID}).Where("status = ?", row.Status).
			Select("status", "status_reason", "short_since", "updated_at").
			Updates(NodeGroup{Status: status, StatusReason: reason, ShortSince: short})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		row.Status, row.StatusReason, row.ShortSince = status, reason, short
		if event == nil {
			return nil
		}
		id := row.ID.String()
		event.ClusterID, event.ResourceID = row.ClusterID, &id
		return tx.Create(event).Error
	})
}

// RemoveNodeGroup forgets a node group, once nothing of it is left in ovirt-autoscaling.
func (s *Store) RemoveNodeGroup(ctx context.Context, row *NodeGroup) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("node_group_id = ?", row.ID).Delete(&Resource{}).Error; err != nil {
			return err
		}
		return forget(tx, row)
	})
}

func forget(tx *gorm.DB, row *NodeGroup) error {
	if err := tx.Delete(&NodeGroup{ID: row.ID}).Error; err != nil {
		return err
	}
	id := row.ID.String()
	return tx.Create(&Event{
		ClusterID: row.ClusterID, Type: openapi.EventTypeNormal, Reason: "NodeGroupDeleted", ResourceID: &id,
		Message: "The node group " + row.Name + " is deleted",
	}).Error
}
