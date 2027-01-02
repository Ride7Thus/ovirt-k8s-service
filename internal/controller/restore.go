package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// startsOver tells whether a control plane of several nodes still has to start from a backup. All VMs of
// before have to be gone first: they would answer at the same address, with other data. Then one starts, as
// in a new cluster, and once its API has answered the others join it.
func (p *pass) startsOver() bool {
	return p.cluster.ControlPlaneReplicas > 1 && p.cluster.RestoreID != nil && p.cluster.APISeenAt == nil
}

// supersede has all VMs of before deleted. It returns what the cluster waits for.
func (p *pass) supersede(ctx context.Context, api Kubernetes, waits string) (string, error) {
	// the VMs that take their places get the image of the backup
	current, _, err := p.refresh(ctx, p.controlPlane())
	if err != nil {
		return "", err
	}
	instances, err := p.instances(ctx)
	if err != nil {
		return "", err
	}
	nodes, err := p.controlPlaneNodes(ctx)
	if err != nil {
		return "", err
	}
	var going []uuid.UUID
	for id, vm := range instances {
		if leaving(vm) || vm.TerminationRequested != nil {
			continue
		}
		i := slices.IndexFunc(nodes, func(n store.Node) bool { return n.VMID == id })
		// no new VM is in service before it is known
		before := i >= 0 && nodes[i].Superseded || i < 0 && in(vm, autoscaling.InstanceLifecycleStateInService)
		if before || vm.LaunchTemplateVersion != nil && !current[*vm.LaunchTemplateVersion] {
			going = append(going, id)
		}
	}
	if len(going) == 0 {
		return cmp(waits, "The control plane starts from the backup"), nil
	}
	if reason, err := p.backedUp(ctx, api != nil); reason != "" || err != nil {
		return reason, err
	}
	slices.SortFunc(going, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	waits = ""
	for _, id := range going {
		// all of them: what leaves one must not go to the next one
		reason, err := p.emptied(ctx, api, id, going)
		if err != nil {
			return "", err
		}
		waits = cmp(waits, reason)
	}
	if waits != "" {
		return waits, nil
	}
	for _, id := range going {
		p.log.WithField("vm", id).Info("a control plane VM makes room for the backup")
		err := p.Autoscaling.DeleteInstance(ctx, id, autoscaling.DeleteInstanceParams{DecrementDesiredCapacity: new(false)})
		if notFoundIsFine(err) != nil {
			return "", err
		}
	}
	return "The control plane VMs are being deleted; others start from the backup", nil
}

// startOver sees the first node through that starts from a backup. It returns what the cluster waits for.
func (p *pass) startOver(ctx context.Context, api Kubernetes, seen []kube.Node, nodes []store.Node, instances map[uuid.UUID]autoscaling.Instance) (string, error) {
	p.busy = true
	if err := p.suspend(ctx); err != nil {
		return "", err
	}
	if err := p.letGo(ctx, instances); err != nil {
		return "", err
	}
	left, err := p.before(ctx, nodes, instances)
	if left != "" || err != nil {
		return left, err
	}
	for _, id := range slices.Collect(maps.Keys(instances)) {
		if vm := instances[id]; !in(vm, autoscaling.InstanceLifecycleStateInService) || !unhealthy(vm) {
			p.ages.drop(brokenSince(id))
			continue
		}
		// nobody else has the role while it is there, and the backup has all it has
		if p.ages.of(brokenSince(id), p.now()) >= brokenTimeout {
			return "The VM that started from the backup does not work; another one takes its place",
				notFoundIsFine(p.Autoscaling.DeleteInstance(ctx, id, autoscaling.DeleteInstanceParams{DecrementDesiredCapacity: new(false)}))
		}
	}
	if err := p.controlPlaneInit(ctx); err != nil {
		var wait *waitError
		if errors.As(err, &wait) || isFinal(err) {
			return describe(err), nil
		}
		return "", err
	}
	if api == nil {
		return "The API of the new control plane does not answer yet", nil
	}
	// what the backup knows of the nodes of before: whoever joins would look for etcd there
	for _, n := range seen {
		if _, there := instances[n.VM]; n.ControlPlane && !there {
			if err := api.ForgetPods(ctx, n.Name); err != nil {
				return "", p.unreachable(err)
			}
		}
	}
	now := p.now().UTC()
	if err := p.Store.SetAPISeen(ctx, p.cluster.ID, now); err != nil {
		return "", err
	}
	p.cluster.APISeenAt = &now
	p.log.Info("the API answers with the data of the backup")
	return fmt.Sprintf("1 of %d control plane nodes works", p.cluster.ControlPlaneReplicas), nil
}

// letGo lets all VMs go that leave: there is nothing to save.
func (p *pass) letGo(ctx context.Context, instances map[uuid.UUID]autoscaling.Instance) error {
	for id, vm := range instances {
		if !in(vm, autoscaling.InstanceLifecycleStateTerminatingWait) {
			continue
		}
		if _, err := p.Autoscaling.CompleteLifecycleAction(ctx, id, hookTerminating, autoscaling.InstanceLifecycleActionResultResultCONTINUE); notFoundIsFine(err) != nil {
			return err
		}
	}
	return nil
}

// before forgets the nodes of before the restore whose VMs are gone, and returns what is left of them. It
// is "" only in a pass that found none: what has answered in this one may have been the last of them.
func (p *pass) before(ctx context.Context, nodes []store.Node, instances map[uuid.UUID]autoscaling.Instance) (string, error) {
	left := ""
	for i := range nodes {
		n := &nodes[i]
		if !n.Superseded {
			continue
		}
		left = cmp(left, "The VM of "+n.Name+", with the data of before, is not deleted yet")
		if _, there := instances[n.VMID]; there {
			continue
		}
		// one that was only detached still works
		_, err := p.Engine.VM(ctx, n.VMID.String())
		if clients.IsNotFound(err) {
			err = p.Store.RemoveNode(ctx, n.VMID)
		}
		if err != nil {
			return left, err
		}
	}
	return left, nil
}
