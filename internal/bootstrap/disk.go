package bootstrap

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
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
	i := slices.IndexFunc(resources, func(r store.Resource) bool { return r.Kind == store.ResourceDataDisk && r.ExternalID != nil })
	if i < 0 {
		return nil, nil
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
		return &openapi.DataDisk{ID: id, Path: etcdDirectory, MayBeEmpty: cluster.APISeenAt == nil}, nil
	}
	if err := s.Store.SetNodeWaits(ctx, vm, reason); err != nil {
		return nil, err
	}
	s.Logger.WithField("cluster", cluster.ID).WithField("vm", vm).Info(reason)
	return nil, &WaitError{waitFor}
}
