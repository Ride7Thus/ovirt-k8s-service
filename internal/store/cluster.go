package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// ErrProtected tells that the deletion protection of a cluster is on.
var ErrProtected = errors.New("the deletion protection is on")

// Steps of the creation of a cluster, in their order.
var Steps = []openapi.ClusterStepName{
	openapi.ClusterStepNameCertificates, openapi.ClusterStepNameSecurityGroups, openapi.ClusterStepNameLoadBalancer,
	openapi.ClusterStepNameFloatingIP, openapi.ClusterStepNameControlPlaneGroup, openapi.ClusterStepNameControlPlaneInit,
	openapi.ClusterStepNameAPIAvailable, openapi.ClusterStepNameClusterNetwork, openapi.ClusterStepNameControlPlaneJoin,
	openapi.ClusterStepNameReady,
}

// Cluster returns a cluster, or ErrNotFound.
func (s *Store) Cluster(ctx context.Context, id uuid.UUID) (*Cluster, error) {
	var row Cluster
	if err := s.take(ctx, &row, "id = ?", id); err != nil {
		return nil, err
	}
	return &row, nil
}

// Clusters returns all clusters by their names.
func (s *Store) Clusters(ctx context.Context) ([]Cluster, error) {
	var rows []Cluster
	err := s.db.WithContext(ctx).Order("name").Find(&rows).Error
	return rows, err
}

// AddCluster stores a new cluster with the event of its creation. The ids are made here.
// ErrExists: the name is taken. ErrNotFound: the version is not in the catalog any more.
func (s *Store) AddCluster(ctx context.Context, row *Cluster, user string) error {
	row.ID = uuid.New()
	row.ShortID = row.ID.String()[:8]
	row.Status = openapi.ClusterStatusCREATING
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(row).Error; err != nil {
			return err
		}
		return tx.Create(&Event{
			ClusterID: row.ID, Type: openapi.EventTypeNormal, Reason: "ClusterCreated", UserName: &user,
			Message: "The creation of the cluster was asked for",
		}).Error
	})
	if errors.Is(err, gorm.ErrForeignKeyViolated) {
		return ErrNotFound
	}
	return exists(err)
}

// ChangeCluster changes the settings of a cluster a user may change. ErrClusterClosed: it is being
// deleted.
func (s *Store) ChangeCluster(ctx context.Context, id uuid.UUID, user string, change func(*Cluster)) (*Cluster, error) {
	var row *Cluster
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		if row, err = lockCluster(tx, id); err != nil {
			return err
		}
		if row.Status == openapi.ClusterStatusDELETING {
			return ErrClusterClosed
		}
		before := *row
		change(row)
		if err := tx.Model(row).Select("tags", "deletion_protection", "ssh_authorized_keys", "updated_at").Updates(*row).Error; err != nil {
			return err
		}
		if changes := differences(&before, row); changes != "" {
			if err := tx.Create(&Event{
				ClusterID: id, Type: openapi.EventTypeNormal, Reason: "ClusterChanged", UserName: &user,
				Message: "Settings were changed: " + changes,
			}).Error; err != nil {
				return err
			}
		}
		return touch(tx, id)
	})
	return row, err
}

// differences tells users what ChangeCluster has changed, "" for nothing.
func differences(before, after *Cluster) string {
	var changes []string
	if before.DeletionProtection != after.DeletionProtection {
		state := "off"
		if after.DeletionProtection {
			state = "on"
		}
		changes = append(changes, "the deletion protection is "+state)
	}
	if !slices.Equal(before.SSHAuthorizedKeys, after.SSHAuthorizedKeys) {
		changes = append(changes, "the SSH keys of new nodes")
	}
	if !maps.Equal(before.Tags, after.Tags) {
		changes = append(changes, "the tags")
	}
	return strings.Join(changes, ", ")
}

// DeleteCluster marks a cluster for deletion; the controller does the rest. ErrProtected: it is not
// allowed. *VolumesError: it has volumes, and they are not to be deleted with it.
func (s *Store) DeleteCluster(ctx context.Context, id uuid.UUID, user string, volumes bool) (*Cluster, error) {
	var row *Cluster
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		if row, err = lockCluster(tx, id); err != nil {
			return err
		}
		if row.Status == openapi.ClusterStatusDELETING {
			return nil
		}
		if row.DeletionProtection {
			return ErrProtected
		}
		message := "The deletion of the cluster was asked for"
		if count, err := volumesWithData(tx, id); err != nil {
			return err
		} else if count > 0 {
			if !volumes {
				return &VolumesError{count}
			}
			message += fmt.Sprintf(", with the data of its %d persistent volumes", count)
		}
		row.Status, row.StatusReason = openapi.ClusterStatusDELETING, nil
		if err := tx.Model(row).Select("status", "status_reason", "updated_at").Updates(*row).Error; err != nil {
			return err
		}
		return tx.Create(&Event{
			ClusterID: id, Type: openapi.EventTypeNormal, Reason: "ClusterDeleting", UserName: &user,
			Message: message,
		}).Error
	})
	return row, err
}

// RemoveCluster forgets a cluster, once nothing of it is left in the other services.
func (s *Store) RemoveCluster(ctx context.Context, id uuid.UUID) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row := Cluster{ID: id}
		result := tx.Clauses(clause.Returning{}).Where("status = ?", openapi.ClusterStatusDELETING).Delete(&row)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		// its own events are gone with it
		return tellEngine(tx, EngineEvent{Severity: severityNormal, Message: "The cluster is deleted", OvirtClusterID: row.OvirtClusterID},
			"Kubernetes cluster "+row.Name, "")
	})
}

// SetClusterStatus moves a cluster from one status to another, with an event. It returns false when
// the cluster has another status: a user may have deleted it.
func (s *Store) SetClusterStatus(ctx context.Context, id uuid.UUID, from, to openapi.ClusterStatus, reason *string, event Event) (bool, error) {
	moved := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&Cluster{ID: id}).Where("status = ?", from).Select("status", "status_reason", "updated_at").
			Updates(Cluster{Status: to, StatusReason: reason})
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		moved = true
		event.ClusterID = id
		return tx.Create(&event).Error
	})
	return moved, err
}

// SetClusterFacts stores what the controller has found out about a cluster: the named columns.
func (s *Store) SetClusterFacts(ctx context.Context, row *Cluster, columns ...string) error {
	return s.db.WithContext(ctx).Model(row).Select(append(columns, "updated_at")).Updates(*row).Error
}

// SetClusterIssues stores what is wrong with a cluster, with an event for what is new and one when
// nothing is left.
func (s *Store) SetClusterIssues(ctx context.Context, row *Cluster, issues []openapi.HealthIssue) error {
	before := row.Issues
	// nil would be stored as NULL
	row.Issues = append([]openapi.HealthIssue{}, issues...)
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(row).Select("issues", "updated_at").Updates(*row).Error; err != nil {
			return err
		}
		for _, issue := range issues {
			if slices.ContainsFunc(before, func(old openapi.HealthIssue) bool { return old.Code == issue.Code && old.Message == issue.Message }) {
				continue
			}
			if err := tx.Create(&Event{
				ClusterID: row.ID, Type: openapi.EventTypeWarning, Reason: string(issue.Code), Message: issue.Message,
			}).Error; err != nil {
				return err
			}
		}
		// an upgrade tells itself how it ends
		if len(issues) > 0 || len(before) == 0 || row.Status == openapi.ClusterStatusUPDATING {
			return nil
		}
		return tx.Create(&Event{
			ClusterID: row.ID, Type: openapi.EventTypeNormal, Reason: "ClusterHealthy", Message: "The cluster is healthy again",
		}).Error
	})
}

// SetAPISeen stores the first answer of the API of a cluster. ClaimNode sees it from then on.
func (s *Store) SetAPISeen(ctx context.Context, id uuid.UUID, now time.Time) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row, err := lockCluster(tx, id)
		if err != nil || row.APISeenAt != nil {
			return err
		}
		row.APISeenAt = &now
		return tx.Model(row).Select("api_seen_at", "updated_at").Updates(*row).Error
	})
}

// ClusterSteps returns the steps of the creation of clusters, all of them in their order.
func (s *Store) ClusterSteps(ctx context.Context, clusters ...uuid.UUID) (map[uuid.UUID][]ClusterStep, error) {
	var rows []ClusterStep
	if err := s.db.WithContext(ctx).Where("cluster_id IN ?", clusters).Find(&rows).Error; err != nil {
		return nil, err
	}
	steps := map[uuid.UUID][]ClusterStep{}
	for _, id := range clusters {
		for _, name := range Steps {
			step := ClusterStep{ClusterID: id, Step: name, State: openapi.ClusterStepStatePending}
			if i := slices.IndexFunc(rows, func(r ClusterStep) bool { return r.ClusterID == id && r.Step == name }); i >= 0 {
				step = rows[i]
			}
			steps[id] = append(steps[id], step)
		}
	}
	return steps, nil
}

// SetClusterStep stores a step.
func (s *Store) SetClusterStep(ctx context.Context, step ClusterStep) error {
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&step).Error
}

// AddEvent stores something that happened to a cluster. Users read the message: no secrets.
func (s *Store) AddEvent(ctx context.Context, event Event) error {
	return s.db.WithContext(ctx).Create(&event).Error
}

// Events returns the last events of a cluster, the newest first.
func (s *Store) Events(ctx context.Context, cluster uuid.UUID, limit int) ([]Event, error) {
	var rows []Event
	err := s.db.WithContext(ctx).Where("cluster_id = ?", cluster).Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// AllEvents returns the last events of all clusters, the newest first.
func (s *Store) AllEvents(ctx context.Context, limit int) ([]Event, error) {
	var rows []Event
	err := s.db.WithContext(ctx).Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// Resources returns the objects clusters have in the other services.
func (s *Store) Resources(ctx context.Context, clusters ...uuid.UUID) ([]Resource, error) {
	var rows []Resource
	err := s.db.WithContext(ctx).Where("cluster_id IN ?", clusters).Order("id").Find(&rows).Error
	return rows, err
}

// AddResource stores an object that is going to be created, unless it is there already, and
// returns the stored one.
func (s *Store) AddResource(ctx context.Context, row Resource) (*Resource, error) {
	db := s.db.WithContext(ctx)
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return nil, err
	}
	query, args := "cluster_id = ? AND kind = ? AND node_group_id IS NULL", []any{row.ClusterID, row.Kind}
	if row.NodeGroupID != nil {
		query, args = "cluster_id = ? AND kind = ? AND node_group_id = ?", append(args, *row.NodeGroupID)
	}
	var stored Resource
	return &stored, s.take(ctx, &stored, query, args...)
}

// SaveResource stores ExternalID and TriedAt of an object.
func (s *Store) SaveResource(ctx context.Context, row *Resource) error {
	return s.db.WithContext(ctx).Model(row).Select("external_id", "tried_at").Updates(*row).Error
}
