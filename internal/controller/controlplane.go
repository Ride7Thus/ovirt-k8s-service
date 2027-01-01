package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/addons"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	// dataDiskSize has room for the largest database etcd should have, 8 GiB
	dataDiskSize = 10 << 30
	// upgradeTimeout is after how long an upgrade is told as a problem; it goes on
	upgradeTimeout = 30 * time.Minute
	// controlPlaneDrain is how long a control plane node is emptied before its VM is replaced
	controlPlaneDrain = 5 * time.Minute
)

// dataName is "data" for the first data disk of a cluster; each restore makes another one.
func dataName(generation int32) string {
	if generation == 0 {
		return "data"
	}
	return fmt.Sprintf("data-%d", generation)
}

// dataDiskID is known before the disk is there: no second one can be made.
func dataDiskID(cluster uuid.UUID, generation int32) string {
	return uuid.NewSHA1(cluster, []byte(dataName(generation))).String()
}

// dataDisk makes the disk with the data of etcd, where the disks of the VMs are.
func (p *pass) dataDisk(ctx context.Context) error {
	generation := p.cluster.DataGeneration
	wanted, name := dataDiskID(p.cluster.ID, generation), p.name(dataName(generation))
	id, err := p.ensure(ctx, object{
		kind: store.ResourceDataDisk, name: name, step: openapi.ClusterStepNameControlPlaneGroup,
		find: func(ctx context.Context) (string, error) {
			disk, err := p.Engine.Disk(ctx, wanted)
			return disk.ID, notFoundIsFine(err)
		},
		create: func(ctx context.Context) (string, error) {
			disk := engine.NewDisk{
				ID: wanted, Name: name, Size: dataDiskSize, Format: "raw",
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
	disks, err := p.Engine.TemplateDisks(ctx, p.cluster.TemplateID.String())
	if err != nil {
		return best, err
	}
	domains, err := p.Engine.StorageDomains(ctx)
	if err != nil {
		return best, err
	}
	domains = slices.DeleteFunc(domains, func(d engine.StorageDomain) bool { return !slices.Contains(disks.Domains, d.ID) })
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

func (p *pass) deleteDataDisks(ctx context.Context) (string, error) {
	return p.deleteDataBefore(ctx, p.cluster.DataGeneration+1)
}

// deleteDataBefore deletes the data disks up to a generation, and returns what is left.
func (p *pass) deleteDataBefore(ctx context.Context, generation int32) (string, error) {
	left := ""
	for g := p.cluster.DataOldest; g < generation; g++ {
		is, err := p.deleteDataDisk(ctx, dataDiskID(p.cluster.ID, g))
		if err != nil {
			return "", err
		}
		left = cmp(is, left)
	}
	return left, nil
}

func (p *pass) deleteDataDisk(ctx context.Context, id string) (string, error) {
	disk, err := p.Engine.Disk(ctx, id)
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
	if p.cluster.RestoreID != nil {
		return true
	}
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
	if isFinal(err) {
		// until somebody helps
		return p.blocked(ctx, describe(err), err)
	}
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
	event := store.Event{Type: openapi.EventTypeNormal, Reason: "ClusterUpgraded", Message: "The control plane runs Kubernetes " + version}
	if p.cluster.RestoreID != nil {
		event.Reason, event.Message = "ClusterRestored", "The cluster has the data of the backup and runs Kubernetes "+version
		p.cluster.RestoreID, p.cluster.DataOldest = nil, p.cluster.DataGeneration
		if err := p.Store.SetClusterFacts(ctx, p.cluster, "restore_id", "data_oldest"); err != nil {
			return err
		}
	}
	_, err = p.Store.SetClusterStatus(ctx, p.cluster.ID, openapi.ClusterStatusUPDATING, openapi.ClusterStatusACTIVE, nil, event)
	p.log.WithField("version", version).Info("the control plane is upgraded")
	return err
}

func (p *pass) upgraded(ctx context.Context, api Kubernetes, waits string) (bool, string, error) {
	if p.cluster.RestoreID != nil {
		if err := p.backupImage(ctx); err != nil {
			return false, "", err
		}
	}
	several := p.cluster.ControlPlaneReplicas > 1
	if several {
		if api == nil {
			return false, waits, nil
		}
		// before any VM may start with the new image: kubeadm takes the version from there
		if err := api.SetVersion(ctx, text(p.cluster.PlatformVersion)); err != nil {
			return false, "", p.unreachable(err)
		}
	}
	current, _, err := p.refresh(ctx, p.controlPlane())
	if err != nil {
		return false, "", err
	}
	if several && waits != "" {
		// one at a time
		return false, waits, nil
	}
	instances, err := p.instances(ctx)
	if err != nil {
		return false, "", err
	}
	old := map[uuid.UUID]bool{}
	if p.cluster.RestoreID != nil {
		// before the VM goes: the next one needs it
		if err := p.dataDisk(ctx); err != nil {
			return false, "", err
		}
		nodes, err := p.controlPlaneNodes(ctx)
		if err != nil {
			return false, "", err
		}
		for _, n := range nodes {
			old[n.VMID] = n.Superseded
		}
	}
	for id, vm := range instances {
		if leaving(vm) || vm.TerminationRequested != nil || !old[id] && (vm.LaunchTemplateVersion == nil || current[*vm.LaunchTemplateVersion]) {
			continue
		}
		if reason, err := p.backedUp(ctx, api != nil); reason != "" || err != nil {
			return false, reason, err
		}
		if reason, err := p.emptied(ctx, api, id); reason != "" || err != nil {
			return false, reason, err
		}
		p.log.WithField("vm", id).Info("the control plane VM is replaced")
		err := p.Autoscaling.DeleteInstance(ctx, id, autoscaling.DeleteInstanceParams{DecrementDesiredCapacity: new(false)})
		if several {
			return false, "A control plane VM is being replaced", notFoundIsFine(err)
		}
		return false, "The control plane VM is being deleted; another one takes its place", notFoundIsFine(err)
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
	if p.cluster.RestoreID != nil {
		reason, err := p.restored(ctx, api)
		return reason == "" && err == nil, reason, err
	}
	return true, "", nil
}

// emptied moves the pods that can run elsewhere, CoreDNS for one, off a control plane node before its VM
// goes: nobody could move them without the API. It returns what that waits for, "" when the VM can go.
func (p *pass) emptied(ctx context.Context, api Kubernetes, vm uuid.UUID) (string, error) {
	if api == nil {
		return "", nil
	}
	seen, err := api.Nodes(ctx)
	if err != nil {
		return "", p.unreachable(err)
	}
	node := nodeOf(seen, vm)
	if node == nil || !slices.ContainsFunc(seen, func(n kube.Node) bool { return n.Ready && n.VM != vm }) {
		return "", nil
	}
	left, err := api.Drain(ctx, *node)
	if err == nil && len(left) == 0 {
		return "", nil
	}
	if p.ages.of(uuid.NewSHA1(vm, []byte("drain")), p.now()) > controlPlaneDrain {
		p.log.WithError(err).WithField("left", left).Warn("the control plane VM is replaced although its node is not empty")
		return "", nil
	}
	if err != nil {
		return "", p.unreachable(err)
	}
	return "The control plane node is being emptied: it still has " + strings.Join(left, ", "), nil
}

// backupImage takes the image the catalog has now when the one of the backup is not in the engine any
// more: it may be lost with the storage the cluster was on.
func (p *pass) backupImage(ctx context.Context) error {
	_, err := p.Engine.Template(ctx, p.cluster.TemplateID.String())
	if !clients.IsNotFound(err) {
		return err
	}
	c := p.cluster
	entry, err := p.Store.Version(ctx, c.KubernetesVersion)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	var image *store.KubernetesVersionImage
	if err == nil {
		image = entry.Image(c.OS)
	}
	if !c.Offers(image) {
		return &finalError{fmt.Sprintf("The template of the backup, with Kubernetes %s and %s, is not in the engine any more. "+
			"Put an image with Kubernetes %s and %[2]s into the catalog", text(c.PlatformVersion), c.OS, c.KubernetesVersion)}
	}
	p.log.WithField("template", image.TemplateID).Info("the template of the backup is gone: the cluster gets the one in the catalog")
	c.PlatformVersion, c.TemplateID = &image.Patch, &image.TemplateID
	return p.Store.SetClusterFacts(ctx, c, "platform_version", "template_id")
}

// restored puts right what does not fit to the data of a backup, and returns what it waits for.
func (p *pass) restored(ctx context.Context, api Kubernetes) (string, error) {
	seen, err := api.Nodes(ctx)
	if err != nil {
		return "", p.unreachable(err)
	}
	nodes, err := p.Store.Nodes(ctx, p.cluster.ID)
	if err != nil {
		return "", err
	}
	for i := range nodes {
		n := &nodes[i]
		if n.Role != openapi.NodeRoleWorker || n.BootstrappedAt == nil || nodeOf(seen, n.VMID) != nil {
			continue
		}
		// it has joined after the backup: the cluster does not know it, and its kubelet does not join again
		vm, err := p.Autoscaling.Instance(ctx, n.VMID)
		if clients.IsNotFound(err) || err == nil && (leaving(vm) || vm.TerminationRequested != nil) {
			continue
		}
		if err == nil {
			p.log.WithField("vm", n.VMID).Info("a worker that is not in the backup is replaced")
			err = p.Autoscaling.DeleteInstance(ctx, n.VMID, autoscaling.DeleteInstanceParams{DecrementDesiredCapacity: new(false)})
		}
		if notFoundIsFine(err) != nil {
			return "", err
		}
	}
	// the data of before, now that it is not needed any more
	left, err := p.deleteDataBefore(ctx, p.cluster.DataGeneration)
	if left != "" {
		return "The old data disk is being deleted", err
	}
	return "", err
}

// backedUp returns what an upgrade waits for while the cluster is being backed up, "" when it can go on:
// also without the backup when the API does not answer, because the upgrade may be the way out of that.
func (p *pass) backedUp(ctx context.Context, answers bool) (string, error) {
	pending, err := p.pendingBackup(ctx)
	switch {
	case err != nil || pending == nil:
		return "", err
	case !answers:
		p.log.Warn("the API does not answer: the cluster is not backed up before its control plane is replaced")
		return "", p.Store.RemoveBackup(ctx, pending, "")
	case pending.StatusReason != nil:
		return "The cluster cannot be backed up: " + *pending.StatusReason + ". Delete this backup to go on without it", nil
	}
	return "The cluster is being backed up", nil
}

func (p *pass) pendingBackup(ctx context.Context) (*store.Backup, error) {
	rows, err := p.Store.Backups(ctx, p.cluster.ID)
	if i := slices.IndexFunc(rows, func(b store.Backup) bool { return b.Status == openapi.BackupStatusCREATING }); i >= 0 {
		return &rows[i], err
	}
	return nil, err
}

// controlPlaneIssue tells users about a control plane that is being replaced: at once when nobody has
// asked for it, else when it takes too long. The text stays the same meanwhile: each new one is an event.
func (p *pass) controlPlaneIssue(ctx context.Context, waits string) (*openapi.HealthIssue, error) {
	issue := &openapi.HealthIssue{Code: openapi.HealthIssueCodeControlPlaneUnhealthy, ResourceIds: []string{}}
	switch {
	case p.cluster.Status == openapi.ClusterStatusUPDATING:
		if !p.overdue() {
			return nil, nil
		}
		what := "The upgrade of the control plane"
		if p.cluster.RestoreID != nil {
			what = "The restore of the cluster"
		}
		issue.Message = fmt.Sprintf("%s is not done after %d minutes. status_reason tells what it waits for", what, int(upgradeTimeout.Minutes()))
	case waits != "":
		issue.Message = "The control plane VM is being replaced. The API does not answer until that is done; the data is kept"
		_, err := p.Engine.Disk(ctx, dataDiskID(p.cluster.ID, p.cluster.DataGeneration))
		if clients.IsNotFound(err) {
			issue.Message = "The data disk of the control plane is not in the engine any more: restore the cluster from a backup"
		} else if err != nil {
			return nil, err
		}
	default:
		return nil, nil
	}
	return issue, nil
}

func (p *pass) overdue() bool {
	since := p.cluster.UpdatingSince
	if since == nil || since.Before(p.started) {
		since = &p.started
	}
	return p.now().Sub(*since) > upgradeTimeout
}
