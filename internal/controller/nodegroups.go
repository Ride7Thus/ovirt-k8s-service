package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	// joinTimeout is how long a VM has for becoming a node: less than launchingTimeout, so that the
	// event tells why it is replaced
	joinTimeout = 25 * time.Minute
	// shortTimeout is how long a group may have fewer nodes than desired
	shortTimeout = 30 * time.Minute
	// extendBefore is how long before its end the wait of a VM is extended
	extendBefore = time.Hour
	// refreshPause is after how long a refresh that has failed is tried again
	refreshPause = time.Hour
	// maxNaming leaves room for what ovirt-autoscaling adds: a host name has up to 63 characters
	maxNaming = 50
)

func (p *pass) workers(g *store.NodeGroup) machines {
	naming := p.cluster.Name + "-" + g.Name
	if len(naming) > maxNaming {
		naming = p.cluster.ShortID + "-" + g.Name
	}
	m := machines{
		group: g, name: p.name("ng-" + g.Name), naming: naming, step: "NodeGroup",
		template: g.TemplateID,
		cpu:      g.CPU, memory: g.MemoryGB, disk: g.DiskSizeGB,
		profile: p.cluster.VnicProfileID, ovirtCluster: p.cluster.OvirtClusterID,
		minimum: g.MinSize, desired: g.DesiredSize, maximum: g.MaxSize,
		policy:         autoscaling.InstanceMaintenancePolicy{MinHealthyPercentage: 90, MaxHealthyPercentage: 110},
		securityGroups: []string{store.ResourceNodesSecurityGroup},
	}
	if g.VnicProfileID != nil {
		m.profile = *g.VnicProfileID
	}
	if g.OvirtClusterID != nil {
		m.ovirtCluster = g.OvirtClusterID
	}
	return m
}

// nodeGroup is the pass over a node group. api is nil while the cluster does not answer: the VMs
// are looked after then too.
func (p *pass) nodeGroup(ctx context.Context, api Kubernetes, seen []kube.Node, g *store.NodeGroup, all []store.Node, known map[uuid.UUID]bool) error {
	var nodes []store.Node
	for _, n := range all {
		if n.NodeGroupID != nil && *n.NodeGroupID == g.ID {
			nodes = append(nodes, n)
		}
	}
	if g.Status == openapi.NodeGroupStatusDELETING {
		return p.deleteNodeGroup(ctx, api, seen, g, nodes, known)
	}
	m := p.workers(g)
	group, err := p.ensureMachines(ctx, m)
	var room *roomError
	if err != nil && !errors.As(err, &room) {
		return p.trouble(ctx, g, err)
	}
	instances, err := p.instancesOf(ctx, group)
	if err != nil {
		return p.trouble(ctx, g, err)
	}
	ready, err := p.lookAfter(ctx, api, seen, g, nodes, instances, known)
	if err != nil {
		return err
	}
	if api != nil {
		if err := p.settings(ctx, api, seen, g, instances); err != nil {
			return err
		}
	}
	updating, reason, err := p.replaceOutdated(ctx, m, group, instances)
	if err != nil {
		return p.trouble(ctx, g, err)
	}
	if room != nil && reason == "" {
		reason = room.reason
	}
	if reason == "" && ready < int(g.DesiredSize) {
		if reason, err = p.refused(ctx, group, g.TemplateID, "group"); err != nil {
			return err
		}
		if reason == "" {
			reason = p.unstarted(ctx, instances)
		}
	}
	return p.judge(ctx, g, ready, updating, reason)
}

// trouble stores why a group cannot be made or changed.
func (p *pass) trouble(ctx context.Context, g *store.NodeGroup, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	reason := describe(err)
	if text(g.StatusReason) == reason {
		return waited(err)
	}
	status := g.Status
	var event *store.Event
	if isFinal(err) {
		status = openapi.NodeGroupStatusDEGRADED
		if g.Status == openapi.NodeGroupStatusCREATING || g.Status == openapi.NodeGroupStatusFAILED {
			status = openapi.NodeGroupStatusFAILED
		}
		event = &store.Event{Type: openapi.EventTypeWarning, Reason: "NodeGroupRefused", Message: g.Name + ": " + reason}
	}
	return errors.Join(waited(err), p.Store.SetNodeGroupStatus(ctx, g, status, &reason, g.ShortSince, event))
}

// waited is nil for what is only not there yet, and for what a user has to change.
func waited(err error) error {
	var wait *waitError
	if errors.As(err, &wait) || isFinal(err) {
		return nil
	}
	return err
}

// judge stores the status of a group.
func (p *pass) judge(ctx context.Context, g *store.NodeGroup, ready int, updating bool, reason string) error {
	now := p.now().UTC()
	status, short := openapi.NodeGroupStatusACTIVE, (*time.Time)(nil)
	if ready < int(g.DesiredSize) {
		if short = g.ShortSince; short == nil {
			short = &now
		}
		since := *short
		if since.Before(p.started) {
			since = p.started
		}
		if now.Sub(since) > shortTimeout {
			status = openapi.NodeGroupStatusDEGRADED
			if reason == "" {
				reason = fmt.Sprintf("Only %d of %d nodes are ready", ready, g.DesiredSize)
				// ovirt-autoscaling makes another VM after one that did not start: what was wrong is still so
				if last := text(g.StatusReason); g.Status == status && last != "" && !strings.HasPrefix(last, "Only ") {
					reason = last
				}
			}
		} else {
			p.busy = true
			switch g.Status {
			case openapi.NodeGroupStatusCREATING, openapi.NodeGroupStatusFAILED:
				// what it was refused for is gone
				status = openapi.NodeGroupStatusCREATING
			case openapi.NodeGroupStatusDEGRADED:
				status = g.Status
				reason = cmp(reason, text(g.StatusReason))
			}
		}
	}
	switch {
	case updating:
		status, p.busy = openapi.NodeGroupStatusUPDATING, true
	case reason != "":
		status = openapi.NodeGroupStatusDEGRADED
	}
	if status == g.Status && reason == text(g.StatusReason) && (short == nil) == (g.ShortSince == nil) {
		return nil
	}
	var event *store.Event
	switch status {
	case g.Status:
	case openapi.NodeGroupStatusACTIVE:
		event = &store.Event{Type: openapi.EventTypeNormal, Reason: "NodeGroupActive", Message: "All nodes of " + g.Name + " are ready"}
	case openapi.NodeGroupStatusDEGRADED:
		event = &store.Event{Type: openapi.EventTypeWarning, Reason: "NodeGroupDegraded", Message: g.Name + ": " + reason}
	}
	var stored *string
	if reason != "" {
		stored = &reason
	}
	return p.Store.SetNodeGroupStatus(ctx, g, status, stored, short, event)
}

// removeChosen deletes the VMs the cluster-autoscaler has chosen, before the size of the group is
// compared: with a smaller size and those VMs still there the group would choose others.
func (p *pass) removeChosen(ctx context.Context, now *autoscaling.Group, m machines) error {
	for _, vm := range m.group.Leaving {
		instance, err := p.Autoscaling.Instance(ctx, vm)
		if clients.IsNotFound(err) {
			if err := p.Store.ForgetLeaving(ctx, m.group, vm); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		p.busy = true
		if instance.TerminationRequested != nil || leaving(instance) {
			continue
		}
		smaller := now.DesiredCapacity > int(m.desired)
		if smaller && now.MinSize > int(m.minimum) {
			if *now, err = p.Autoscaling.UpdateGroup(ctx, now.ID, autoscaling.GroupUpdate{MinSize: new(int(m.minimum))}); err != nil {
				return err
			}
		}
		if err := p.Autoscaling.DeleteInstance(ctx, vm, autoscaling.DeleteInstanceParams{DecrementDesiredCapacity: &smaller}); err != nil {
			return err
		}
		if smaller {
			now.DesiredCapacity--
		}
	}
	return nil
}

// settings gives the nodes the labels and taints of the group, and takes away the former ones. New
// nodes come with them, or with the ones of before.
func (p *pass) settings(ctx context.Context, api Kubernetes, seen []kube.Node, g *store.NodeGroup, instances map[uuid.UUID]autoscaling.Instance) error {
	want := kube.NodeSettings{Labels: g.Labels, Taints: g.Taints, RetiredLabels: g.RetiredLabels, RetiredTaints: g.RetiredTaints}
	var errs []error
	for id := range instances {
		if node := nodeOf(seen, id); node != nil {
			errs = append(errs, api.SetNode(ctx, *node, want))
		}
	}
	return errors.Join(errs...)
}

// replaceOutdated replaces the VMs of another size or image, by an instance refresh. It returns whether one
// is running, and why one has failed.
func (p *pass) replaceOutdated(ctx context.Context, m machines, group uuid.UUID, instances map[uuid.UUID]autoscaling.Instance) (bool, string, error) {
	current, latest, err := p.refresh(ctx, m)
	if err != nil {
		return false, "", err
	}
	outdated, emptied := false, false
	for _, vm := range instances {
		if vm.LaunchTemplateVersion != nil && !current[*vm.LaunchTemplateVersion] {
			outdated, emptied = outdated || !leaving(vm), emptied || leaving(vm)
		}
	}
	if !outdated && (emptied || m.group.Status != openapi.NodeGroupStatusUPDATING) {
		// the last of them may still be there
		return emptied, "", nil
	}
	refreshes, err := p.Autoscaling.InstanceRefreshes(ctx, group)
	if err != nil {
		return false, "", err
	}
	if !outdated {
		// back to the size or image of before: the replacement goes on nevertheless
		return len(refreshes) > 0 && replacing(refreshes[0]), "", nil
	}
	if len(refreshes) > 0 {
		last := refreshes[0]
		switch {
		case replacing(last):
			return true, "", nil
		case last.Status == autoscaling.InstanceRefreshStatusSuccessful:
			// another change came meanwhile
		default:
			if p.ages.of(last.ID, p.now()) < refreshPause && !latest.CreatedAt.After(last.CreatedAt.Time) {
				reason := "The nodes with the former size or image are not replaced: the instance refresh is " + string(last.Status)
				if last.StatusReason != nil {
					reason += ": " + *last.StatusReason
				}
				return false, reason, nil
			}
		}
	}
	if _, err := p.Autoscaling.StartInstanceRefresh(ctx, group); err != nil && !clients.IsConflict(err) {
		return false, "", err
	}
	p.log.WithField("node group", m.group.Name).Info("the nodes are being replaced by ones with the new size or image")
	return true, "", nil
}

// replacing tells whether an instance refresh has not ended.
func replacing(r autoscaling.InstanceRefresh) bool {
	switch r.Status {
	case autoscaling.InstanceRefreshStatusPending, autoscaling.InstanceRefreshStatusInProgress,
		autoscaling.InstanceRefreshStatusCancelling, autoscaling.InstanceRefreshStatusRollbackInProgress:
		return true
	default:
		return false
	}
}

// lookAfter lets the VMs that have become nodes into service, replaces the ones that do not, and
// lets the ones that leave go. It returns how many nodes are ready.
func (p *pass) lookAfter(ctx context.Context, api Kubernetes, seen []kube.Node, g *store.NodeGroup, nodes []store.Node,
	instances map[uuid.UUID]autoscaling.Instance, known map[uuid.UUID]bool,
) (int, error) {
	ready := 0
	var errs []error
	if api != nil {
		var err error
		if ready, err = p.observe(ctx, api, seen, nodes, instances); err != nil {
			return 0, err
		}
	}
	for id, vm := range instances {
		known[id] = true
		var row *store.Node
		for i := range nodes {
			if nodes[i].VMID == id {
				row = &nodes[i]
			}
		}
		if !in(vm, autoscaling.InstanceLifecycleStateInService) {
			p.busy = true
		}
		switch {
		case waiting(vm):
			errs = append(errs, p.late(ctx, api != nil, g, vm, row, nodeOf(seen, id)))
		case in(vm, autoscaling.InstanceLifecycleStateTerminatingWait):
			errs = append(errs, p.release(ctx, api, nodeOf(seen, id), row, id))
		case vm.TerminationRequested != nil || vm.HealthStatus != nil && *vm.HealthStatus == autoscaling.InstanceHealthStatusUnhealthy:
			errs = append(errs, p.dead(ctx, api, nodeOf(seen, id), id))
		}
	}
	return ready, errors.Join(errs...)
}

// dead frees the pods and volumes of a VM that does not run at once: autoscaling replaces it, but lets
// it leave only when the new one works.
func (p *pass) dead(ctx context.Context, api Kubernetes, node *kube.Node, vm uuid.UUID) error {
	if api == nil || node == nil || node.Ready {
		return nil
	}
	if down, err := p.down(ctx, vm); err != nil || !down {
		return err
	}
	if err := p.volumes().Free(ctx, p.cluster.ID, vm); err != nil {
		return err
	}
	removed, err := api.RemoveDeadNode(ctx, node.Name)
	p.busy = p.busy || !removed
	return err
}

// late gives up a VM that does not become a node; the group makes another one.
func (p *pass) late(ctx context.Context, reachable bool, g *store.NodeGroup, vm autoscaling.Instance, row *store.Node, node *kube.Node) error {
	if node != nil && node.Ready {
		return nil
	}
	if name, err := p.fell(ctx, vm); name != "" || err != nil {
		return err
	}
	age := p.ages.of(vm.InstanceID, p.now())
	switch {
	case g.Status == openapi.NodeGroupStatusDELETING:
	case row != nil && (row.BootstrapState == openapi.NodeBootstrapStateFailed || row.BootstrapState == openapi.NodeBootstrapStateRejected):
		// there is an event that tells why
	case reachable && age > joinTimeout:
		id, name, reason := vm.InstanceID.String(), vm.InstanceID.String(), "it has not asked for its configuration; the network of the nodes must let it reach "+p.Settings.API.PublicURL
		if row != nil {
			name, reason = row.Name, "it has not become ready: "+cmp(text(row.BootstrapMessage), "it has its configuration")
		}
		if err := p.Store.AddEvent(ctx, store.Event{
			ClusterID: p.cluster.ID, Type: openapi.EventTypeWarning, Reason: "NodeBootstrapTimeout", ResourceID: &id,
			Message: fmt.Sprintf("%s is replaced: after %d minutes %s", name, int(joinTimeout.Minutes()), reason),
		}); err != nil {
			return err
		}
	default:
		return nil
	}
	return p.complete(ctx, vm.InstanceID, autoscaling.InstanceLifecycleActionResultResultABANDON)
}

// leavingAction returns what a VM that leaves waits for, or nil.
func (p *pass) leavingAction(ctx context.Context, vm uuid.UUID) (*autoscaling.LifecycleAction, error) {
	actions, err := p.Autoscaling.LifecycleActions(ctx, vm)
	for i := range actions {
		if actions[i].LifecycleHookName == hookTerminating && actions[i].Result == nil {
			return &actions[i], nil
		}
	}
	return nil, notFoundIsFine(err)
}

func (p *pass) extend(ctx context.Context, action *autoscaling.LifecycleAction) error {
	if action.ExpiresAt.Sub(p.now()) > extendBefore || !action.ExpiresAt.Before(action.GlobalTimeoutAt) {
		return nil
	}
	_, err := p.Autoscaling.ExtendLifecycleAction(ctx, action.InstanceID, hookTerminating)
	return notFoundIsFine(err)
}

// release empties a node whose VM leaves, takes it out of Kubernetes and lets the VM go. That takes
// many passes; the wait of the VM is extended meanwhile. The node stays until Kubernetes has detached
// its volumes: it would take one that is still mounted for lost, and wait before it uses it elsewhere.
func (p *pass) release(ctx context.Context, api Kubernetes, node *kube.Node, row *store.Node, vm uuid.UUID) error {
	action, err := p.leavingAction(ctx, vm)
	if err != nil || action == nil {
		return err
	}
	down, err := p.down(ctx, vm)
	if err != nil {
		return err
	}
	var trouble error
	if down {
		// without a kubelet nobody confirms that the pods are gone, and nobody writes to the volumes
		if err := p.volumes().Free(ctx, p.cluster.ID, vm); err != nil {
			return err
		}
	} else {
		var left []string
		empty := api != nil
		if api != nil && node != nil {
			left, trouble = api.Drain(ctx, *node)
			empty = trouble == nil && len(left) == 0
		}
		if empty {
			attached, err := p.volumes().On(ctx, p.cluster.ID, vm)
			if err != nil {
				return err
			}
			for _, v := range attached {
				left = append(left, "the volume "+v.Name)
			}
			empty = len(left) == 0
		}
		since := action.StartedAt
		if since.Before(p.started) {
			since = p.started
		}
		if !empty && p.now().Sub(since) <= p.Settings.Nodes.DrainTimeout {
			return errors.Join(trouble, p.extend(ctx, action))
		}
		if !empty {
			if err := p.gaveUp(ctx, row, vm, api != nil, left); err != nil {
				return err
			}
		}
	}
	if api != nil && node != nil {
		removed, err := true, error(nil)
		if down {
			removed, err = api.RemoveDeadNode(ctx, node.Name)
		} else {
			err = api.DeleteNode(ctx, node.Name)
		}
		if err != nil {
			return err
		}
		if !removed {
			p.busy = true
			return p.extend(ctx, action)
		}
	}
	if _, err := p.Autoscaling.CompleteLifecycleAction(ctx, vm, hookTerminating, autoscaling.InstanceLifecycleActionResultResultCONTINUE); notFoundIsFine(err) != nil {
		return err
	}
	return p.Store.RemoveNode(ctx, vm)
}

// gaveUp tells that a node goes although it is not empty.
func (p *pass) gaveUp(ctx context.Context, row *store.Node, vm uuid.UUID, reachable bool, left []string) error {
	id, name := vm.String(), vm.String()
	if row != nil {
		name = row.Name
	}
	reason := "the API of the cluster does not answer"
	if reachable {
		const most = 10
		if len(left) > most {
			left = append(left[:most:most], fmt.Sprintf("and %d more", len(left)-most))
		}
		reason = "it still has " + strings.Join(left, ", ")
	}
	return p.Store.AddEvent(ctx, store.Event{
		ClusterID: p.cluster.ID, Type: openapi.EventTypeWarning, Reason: "NodeDrainTimeout", ResourceID: &id,
		Message: fmt.Sprintf("%s is deleted without being empty: after %s %s", name, p.Settings.Nodes.DrainTimeout, reason),
	})
}

// down tells whether a VM does not run, or is not there any more.
func (p *pass) down(ctx context.Context, vm uuid.UUID) (bool, error) {
	machine, err := p.Engine.VM(ctx, vm.String())
	if clients.IsNotFound(err) {
		return true, nil
	}
	return machine.Status == "down", err
}

// sweep forgets the workers whose VM is gone without a hook: deleted by hand, or with its group, and
// a control plane VM that went before it started the cluster. In Kubernetes the control plane node of
// before is left too, once another one has its place.
func (p *pass) sweep(ctx context.Context, api Kubernetes, seen []kube.Node, nodes []store.Node, known map[uuid.UUID]bool) error {
	gone := map[uuid.UUID]string{}
	for _, n := range nodes {
		if n.Role == openapi.NodeRoleControlPlane && (n.IsInit || p.cluster.ControlPlaneReplicas != 1) {
			known[n.VMID] = true
		} else if !known[n.VMID] {
			gone[n.VMID] = ""
		}
	}
	for _, n := range seen {
		if n.VM != uuid.Nil && !known[n.VM] {
			gone[n.VM] = n.Name
		}
	}
	var errs []error
	for vm, name := range gone {
		if name == "" && api == nil {
			// its node could not be looked for
			continue
		}
		// one that was only detached still works
		if _, err := p.Engine.VM(ctx, vm.String()); !clients.IsNotFound(err) {
			errs = append(errs, err)
			continue
		}
		if name != "" {
			removed, err := api.RemoveDeadNode(ctx, name)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !removed {
				p.busy = true
				continue
			}
			p.log.WithField("node", name).Info("removed a node whose VM is gone")
		}
		errs = append(errs, p.Store.RemoveNode(ctx, vm))
	}
	return errors.Join(errs...)
}

// deleteNodeGroup takes the nodes of a group out one by one and then deletes the group; at once when
// a user wants it so.
func (p *pass) deleteNodeGroup(ctx context.Context, api Kubernetes, seen []kube.Node, g *store.NodeGroup, nodes []store.Node, known map[uuid.UUID]bool) error {
	left, err := p.dissolve(ctx, api, seen, g, nodes, known)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err != nil {
		left = describe(err)
	}
	if left == "" {
		p.log.WithField("node group", g.Name).Info("the node group is deleted")
		return p.Store.RemoveNodeGroup(ctx, g)
	}
	p.busy = true
	if reason := "Waiting for: " + left; reason != text(g.StatusReason) {
		err = errors.Join(err, p.Store.SetNodeGroupStatus(ctx, g, g.Status, &reason, nil, nil))
	}
	return err
}

// dissolve returns what is left of a group, "" for nothing.
func (p *pass) dissolve(ctx context.Context, api Kubernetes, seen []kube.Node, g *store.NodeGroup, nodes []store.Node, known map[uuid.UUID]bool) (string, error) {
	groups, err := p.Autoscaling.Groups(ctx)
	if err != nil {
		return "", err
	}
	for _, a := range groups {
		if !p.knownOf(g, store.ResourceAutoscalingGroup, a.ID.String()) && (a.Tags == nil || (*a.Tags)[tagNodeGroup] != g.ID.String()) {
			continue
		}
		instances, err := p.instancesOf(ctx, a.ID)
		if err != nil {
			return "", err
		}
		for id := range instances {
			known[id] = true
		}
		left := fmt.Sprintf("the VMs of the group: %d", len(instances))
		if a.MarkedForDeletion != nil && *a.MarkedForDeletion {
			return left, nil
		}
		if !g.DeleteNow {
			if a.MinSize != 0 || a.DesiredCapacity != 0 {
				_, err := p.Autoscaling.UpdateGroup(ctx, a.ID, autoscaling.GroupUpdate{MinSize: new(0), DesiredCapacity: new(0)})
				return left, err
			}
			if len(instances) > 0 {
				_, err := p.lookAfter(ctx, api, seen, g, nodes, instances, known)
				return left, err
			}
		}
		return left, notFoundIsFine(p.Autoscaling.DeleteGroup(ctx, a.ID))
	}

	templates, err := p.Autoscaling.LaunchTemplates(ctx)
	if err != nil {
		return "", err
	}
	name := p.workers(g).name
	for _, t := range templates {
		if p.knownOf(g, store.ResourceLaunchTemplate, t.ID.String()) || t.Name == name && text(t.Description) == p.marker() {
			return "the launch template", notFoundIsFine(p.Autoscaling.DeleteLaunchTemplate(ctx, t.ID))
		}
	}
	var own []store.Resource
	for _, r := range p.resources {
		if r.NodeGroupID != nil && *r.NodeGroupID == g.ID {
			own = append(own, r)
		}
	}
	return p.unsettled(own), nil
}

func (p *pass) knownOf(g *store.NodeGroup, kind, id string) bool {
	r := p.resourceOf(&g.ID, kind)
	return r != nil && r.ExternalID != nil && *r.ExternalID == id
}
