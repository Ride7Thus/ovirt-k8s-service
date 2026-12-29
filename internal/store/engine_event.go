package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
)

// Severities of the engine.
const (
	severityNormal  = "normal"
	severityWarning = "warning"
	severityError   = "error"
	// severityAlert stays in the alerts of the engine until somebody dismisses it
	severityAlert = "alert"
)

// severities are the ones of events that are more than a warning.
var severities = map[string]string{
	"ClusterFailed": severityError,
	string(openapi.HealthIssueCodeControlPlaneUnhealthy): severityError,
	"NodeIdentityRejected":                               severityAlert,
}

// AfterCreate sends every event of a cluster to the engine too: GORM calls it, in the transaction
// of the event.
func (e *Event) AfterCreate(tx *gorm.DB) error {
	var cluster Cluster
	if err := tx.Select("name", "ovirt_cluster_id").Where("id = ?", e.ClusterID).Take(&cluster).Error; err != nil {
		return err
	}
	row := EngineEvent{Time: e.Time, Severity: severities[e.Reason], Message: e.Message, OvirtClusterID: cluster.OvirtClusterID}
	if row.Severity == "" {
		row.Severity = severityNormal
		if e.Type == openapi.EventTypeWarning {
			row.Severity = severityWarning
		}
	}
	if vm, err := uuid.Parse(deref(e.ResourceID)); err == nil && ofNode(e.Reason) {
		row.VMID = &vm
	}
	return tellEngine(tx, row, "Kubernetes cluster "+cluster.Name, deref(e.UserName))
}

// ofNode tells whether the resource of an event is a VM.
func ofNode(reason string) bool {
	return reason == "InitNodeLost" || reason == "VolumeNotDetached" || strings.HasPrefix(reason, "Node") && !strings.HasPrefix(reason, "NodeGroup")
}

func deref(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}

// tellEngine stores an event for the engine. about is what it tells of, user who asked for it, "" for
// nobody.
func tellEngine(tx *gorm.DB, row EngineEvent, about, user string) error {
	row.Message = about + ": " + row.Message
	if user != "" {
		row.Message += fmt.Sprintf(" (%s)", user)
	}
	// not a sequence: after a new start with an empty database the engine would take the events for
	// ones it has
	row.CustomID = int32(uuid.New().ID() >> 1) // #nosec G115 -- 31 bits
	return tx.Create(&row).Error
}

// EngineEvents returns the oldest events the engine does not have yet.
func (s *Store) EngineEvents(ctx context.Context, limit int) ([]EngineEvent, error) {
	var rows []EngineEvent
	err := s.db.WithContext(ctx).Order("id").Limit(limit).Find(&rows).Error
	return rows, err
}

// RemoveEngineEvent forgets an event the engine has.
func (s *Store) RemoveEngineEvent(ctx context.Context, id int64) error {
	return s.db.WithContext(ctx).Delete(&EngineEvent{ID: id}).Error
}

// DropEngineEvents gives up the events of before a time and returns how many there were.
func (s *Store) DropEngineEvents(ctx context.Context, before time.Time) (int64, error) {
	result := s.db.WithContext(ctx).Where("time < ?", before).Delete(&EngineEvent{})
	return result.RowsAffected, result.Error
}
