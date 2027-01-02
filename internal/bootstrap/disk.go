package bootstrap

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// etcdDirectory is where kubeadm has the data of etcd.
const etcdDirectory = "/var/lib/etcd"

// dataDisk gives the VM that runs `kubeadm init` the disk with the data of the cluster; nil: the cluster
// has none. The engine attaches it to one VM only, so nobody else writes to it. WaitError: the VM does
// not have it yet.
func (s *Service) dataDisk(ctx context.Context, cluster *store.Cluster, vm uuid.UUID) (*openapi.DataDisk, error) {
	resources, err := s.Store.Resources(ctx, cluster.ID)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(resources, func(r store.Resource) bool { return r.Kind == store.ResourceDataDisk })
	if i < 0 {
		return nil, nil
	}
	if resources[i].ExternalID == nil {
		// a restore makes a new one
		return nil, s.waits(ctx, cluster, vm, "the data disk is not there yet")
	}
	id, err := uuid.Parse(*resources[i].ExternalID)
	if err != nil {
		return nil, err
	}
	attachment, err := s.Engine.Attachment(ctx, vm.String(), id.String())
	if clients.IsNotFound(err) {
		attachment, err = s.Engine.AttachDisk(ctx, vm.String(), id.String())
	}
	reason := ""
	switch {
	case clients.IsRefused(err):
		reason = "the engine does not attach the data disk yet: " + clients.Describe(err)
	case err != nil:
		return nil, &UnavailableError{"the engine", err}
	case !attachment.Active:
		reason = "the data disk is attached, but not active"
	default:
		disk := &openapi.DataDisk{ID: id, Path: etcdDirectory, MayBeEmpty: cluster.APISeenAt == nil}
		if cluster.RestoreID != nil {
			if disk.Snapshot, err = s.snapshotOf(ctx, cluster); err != nil {
				return nil, err
			}
		}
		return disk, nil
	}
	return nil, s.waits(ctx, cluster, vm, reason)
}

// snapshotOf describes the backup a cluster goes back to.
func (s *Service) snapshotOf(ctx context.Context, cluster *store.Cluster) (*openapi.DataSnapshot, error) {
	from, err := s.Store.Backup(ctx, cluster.ID, *cluster.RestoreID)
	if err != nil {
		return nil, fmt.Errorf("the backup %s: %w", cluster.RestoreID, err)
	}
	return &openapi.DataSnapshot{ID: from.ID, SizeBytes: *from.DataBytes, Sha256: hex.EncodeToString(from.SHA256)}, nil
}

func (s *Service) waits(ctx context.Context, cluster *store.Cluster, vm uuid.UUID, reason string) error {
	if err := s.Store.SetNodeWaits(ctx, vm, reason); err != nil {
		return err
	}
	s.Logger.WithField("cluster", cluster.ID).WithField("vm", vm).Info(reason)
	return &WaitError{waitFor}
}

// Snapshot returns the data a control plane node is to start with, and its size. It has all secrets of the
// cluster: only the node with the init role gets it, with its key, as the private keys of the cluster.
func (s *Service) Snapshot(ctx context.Context, vm uuid.UUID, key, token secret.Text) (io.ReadCloser, int64, error) {
	if _, err := s.identify(ctx, vm, token); err != nil {
		return nil, 0, err
	}
	node, cluster, err := s.Store.InitNode(ctx, vm)
	// a node that has told how far it is, is Running
	if errors.Is(err, store.ErrNotFound) || err == nil && (node.BootstrapState != openapi.NodeBootstrapStateIssued &&
		node.BootstrapState != openapi.NodeBootstrapStateRunning ||
		subtle.ConstantTimeCompare(node.BootstrapKeyHash, hash(key)) != 1 || cluster.RestoreID == nil) {
		return nil, 0, &ForbiddenError{"There is no snapshot for this node"}
	}
	if err != nil {
		return nil, 0, err
	}
	from, err := s.Store.Backup(ctx, cluster.ID, *cluster.RestoreID)
	if err != nil {
		return nil, 0, err
	}
	data, err := s.Backups.Open(from)
	if err != nil {
		return nil, 0, &UnavailableError{"the file of the backup", err}
	}
	return data, *from.DataBytes, nil
}
