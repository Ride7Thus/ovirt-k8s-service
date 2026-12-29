package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/addons"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	// dataDiskSize has room for the largest database etcd should have, 8 GiB
	dataDiskSize = 10 << 30
	// upgradeTimeout is after how long an upgrade is told as a problem; it goes on
	upgradeTimeout = 30 * time.Minute
)

// dataDiskID is known before the disk is there: no second one can be made.
func dataDiskID(cluster uuid.UUID) string { return uuid.NewSHA1(cluster, []byte("data")).String() }

// dataDisk makes the disk with the data of etcd, where the disks of the VMs are.
func (p *pass) dataDisk(ctx context.Context) error {
	id, err := p.ensure(ctx, object{
		kind: store.ResourceDataDisk, name: p.name("data"), step: openapi.ClusterStepNameControlPlaneGroup,
		find: func(ctx context.Context) (string, error) {
			disk, err := p.Engine.Disk(ctx, dataDiskID(p.cluster.ID))
			return disk.ID, notFoundIsFine(err)
		},
		create: func(ctx context.Context) (string, error) {
			disk := engine.NewDisk{
				ID: dataDiskID(p.cluster.ID), Name: p.name("data"), Size: dataDiskSize, Format: "raw",
				Description: "Data of the Kubernetes cluster " + p.cluster.Name + ": do not delete. " + p.marker(),
			}
			domain, err := p.dataDomain(ctx)
			if err != nil {
				return "", err
			}
			// a block device has no holes
			disk.StorageDomain, disk.Sparse = domain.ID, domain.Storage.Type != "iscsi" && domain.Storage.Type != "fcp"
			return disk.ID, p.Engine.AddDisk(ctx, disk)
		},
	})
	if err != nil {
		return err
	}
	disk, err := p.Engine.Disk(ctx, id)
	switch {
	case clients.IsNotFound(err):
		return &finalError{"The data disk is not there: the engine could not make it, or it was deleted. The events of the engine tell why"}
	case err != nil:
		return err
	case disk.Status != engine.DiskOK:
		return waitFor("The data disk is being created")
	}
	return nil
}

// dataDomain returns the storage domain of the image of the control plane, the one with the most space
// when there are several.
func (p *pass) dataDomain(ctx context.Context) (engine.StorageDomain, error) {
	var best engine.StorageDomain
	if p.cluster.TemplateID == nil {
		return best, errors.New("the control plane has no image yet")
	}
	ids, err := p.Engine.TemplateDomains(ctx, p.cluster.TemplateID.String())
	if err != nil {
		return best, err
	}
	domains, err := p.Engine.StorageDomains(ctx)
	if err != nil {
		return best, err
	}
	domains = slices.DeleteFunc(domains, func(d engine.StorageDomain) bool { return !slices.Contains(ids, d.ID) })
	if len(domains) == 0 {
		return best, &finalError{"The image of the control plane has no disk in a storage domain"}
	}
	best = domains[0]
	for _, d := range domains[1:] {
		if d.Available > best.Available {
			best = d
		}
	}
	return best, nil
}

func (p *pass) deleteDataDisk(ctx context.Context) (string, error) {
	disk, err := p.Engine.Disk(ctx, dataDiskID(p.cluster.ID))
	if err != nil {
		return "", notFoundIsFine(err)
	}
	// the engine would delete the disk of a VM that is down
	if len(disk.VMs) > 0 {
		return "", waitFor("the data disk is attached to the VM %s", disk.VMs[0])
	}
	if disk.Status != engine.DiskLocked {
		if err := p.Engine.DeleteDisk(ctx, disk.ID); notFoundIsFine(err) != nil && !engine.IsBusy(err) {
			return "", err
		}
	}
	return "the data disk", nil
}

// movable tells whether the control plane can go to another VM with its data.
func (p *pass) movable() bool {
	disk := p.resource(store.ResourceDataDisk)
	return p.cluster.ControlPlaneReplicas == 1 && disk != nil && disk.ExternalID != nil
}

// replace sees a control plane VM through that takes the place of another one, whatever the reason. It
// returns what it waits for, "" when the VM is in service.
func (p *pass) replace(ctx context.Context, instances map[uuid.UUID]autoscaling.Instance) (string, error) {
	for id, vm := range instances {
		if !in(vm, autoscaling.InstanceLifecycleStateTerminatingWait) {
			continue
		}
		// nothing to save: ovirt-autoscaling shuts the VM down and keeps the disk
		if _, err := p.Autoscaling.CompleteLifecycleAction(ctx, id, hookTerminating, autoscaling.InstanceLifecycleActionResultResultCONTINUE); notFoundIsFine(err) != nil {
			return "", err
		}
	}
	err := p.controlPlaneInit(ctx)
	if err == nil {
		return "", nil
	}
	p.busy = true
	var wait *waitError
	if errors.As(err, &wait) || isFinal(err) {
		return describe(err), nil
	}
	return "", err
}

// upgrade gives the control plane the image the cluster is to have. waits is what replace waits for.
func (p *pass) upgrade(ctx context.Context, api Kubernetes, waits string) error {
	p.busy = true
	done, reason, err := p.upgraded(ctx, api, waits)
	if err != nil {
		var wait *waitError
		if !errors.As(err, &wait) {
			return err
		}
		reason = describe(err)
	}
	if !done {
		return p.blocked(ctx, reason, nil)
	}
	version := text(p.cluster.PlatformVersion)
	_, err = p.Store.SetClusterStatus(ctx, p.cluster.ID, openapi.ClusterStatusUPDATING, openapi.ClusterStatusACTIVE, nil,
		store.Event{Type: openapi.EventTypeNormal, Reason: "ClusterUpgraded", Message: "The control plane runs Kubernetes " + version})
	p.log.WithField("version", version).Info("the control plane is upgraded")
	return err
}

func (p *pass) upgraded(ctx context.Context, api Kubernetes, waits string) (bool, string, error) {
	current, _, err := p.refresh(ctx, p.controlPlane())
	if err != nil {
		return false, "", err
	}
	instances, err := p.instances(ctx)
	if err != nil {
		return false, "", err
	}
	for id, vm := range instances {
		if leaving(vm) || vm.TerminationRequested != nil || vm.LaunchTemplateVersion == nil || current[*vm.LaunchTemplateVersion] {
			continue
		}
		p.log.WithField("vm", id).Info("the control plane VM is replaced by one from another image")
		err := p.Autoscaling.DeleteInstance(ctx, id, autoscaling.DeleteInstanceParams{DecrementDesiredCapacity: new(false)})
		return false, "The control plane VM is being deleted; one from the new image takes its place", notFoundIsFine(err)
	}
	if waits != "" {
		return false, waits, nil
	}
	if api == nil {
		return false, "The API of the new control plane does not answer yet", nil
	}
	ready, err := p.watchNodes(ctx, api)
	if err != nil {
		return false, "", err
	}
	if ready < int(p.cluster.ControlPlaneReplicas) {
		return false, "The new control plane node is not ready yet", nil
	}
	for _, manifest := range [][]byte{addons.System, addons.Network, addons.Access} {
		if err := api.Apply(ctx, manifest); err != nil {
			return false, "", &waitError{"The cluster does not take what comes with it", err}
		}
	}
	return true, "", nil
}

// controlPlaneIssue tells users about a control plane that is being replaced: at once when nobody has
// asked for it, else when it takes too long. The text stays the same meanwhile: each new one is an event.
func (p *pass) controlPlaneIssue(waits string) *openapi.HealthIssue {
	issue := &openapi.HealthIssue{Code: openapi.HealthIssueCodeControlPlaneUnhealthy, ResourceIds: []string{}}
	switch {
	case p.cluster.Status == openapi.ClusterStatusUPDATING:
		if !p.overdue() {
			return nil
		}
		issue.Message = fmt.Sprintf("The upgrade of the control plane is not done after %d minutes. status_reason tells what it waits for", int(upgradeTimeout.Minutes()))
	case waits != "":
		issue.Message = "The control plane VM is being replaced. The API does not answer until that is done; the data is kept"
	default:
		return nil
	}
	return issue
}

func (p *pass) overdue() bool {
	since := p.cluster.UpdatingSince
	if since == nil || since.Before(p.started) {
		since = &p.started
	}
	return p.now().Sub(*since) > upgradeTimeout
}
