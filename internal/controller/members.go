package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/etcd"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	// brokenTimeout is how long a control plane VM may be unhealthy before another one takes its place. A
	// host that restarts, or a storage that hangs, is back before it.
	brokenTimeout = 5 * time.Minute
	// suspendReason is for who looks at the group
	suspendReason = "etcd: ovirt-k8s-service replaces these VMs, one at a time"
)

// masters is a control plane of several nodes at one moment. Each has a member of etcd, and etcd works
// as long as more than half of its members do: no VM goes before its member is out, and none when the
// others could not go on.
type masters struct {
	api       Kubernetes
	seen      []kube.Node
	nodes     []store.Node
	instances map[uuid.UUID]autoscaling.Instance
	members   []etcd.Member
	// working are the VMs in service whose node is ready
	working map[uuid.UUID]bool
	// running are these and the ones that are to go but still run: their etcd counts
	running map[uuid.UUID]bool
}

func (m *masters) row(vm uuid.UUID) *store.Node {
	if i := slices.IndexFunc(m.nodes, func(n store.Node) bool { return n.VMID == vm }); i >= 0 {
		return &m.nodes[i]
	}
	return nil
}

// name is the one of the node of a VM, which its member of etcd has too.
func (m *masters) name(vm uuid.UUID) string {
	if row := m.row(vm); row != nil {
		return row.Name
	}
	if node := nodeOf(m.seen, vm); node != nil {
		return node.Name
	}
	return vm.String()
}

// goes tells that a VM is being deleted. Its node may be forgotten already.
func (m *masters) goes(vm uuid.UUID) string {
	if m.row(vm) == nil && nodeOf(m.seen, vm) == nil {
		return "A control plane VM is being deleted"
	}
	return "The VM of " + m.name(vm) + " is being deleted"
}

func (m *masters) member(name string) *etcd.Member {
	if i := slices.IndexFunc(m.members, func(e etcd.Member) bool { return e.Name == name }); i >= 0 {
		return &m.members[i]
	}
	return nil
}

// without tells whether etcd works on when a VM is gone and its member is out.
func (m *masters) without(vm uuid.UUID) bool {
	voters, working := m.others(vm)
	return voters > 0 && working >= quorum(voters)
}

// others counts the members of etcd beside the one of a VM, and the ones of them that run.
func (m *masters) others(vm uuid.UUID) (voters, working int) {
	gone := m.name(vm)
	for _, e := range m.members {
		if e.Name == gone || e.Learner {
			continue
		}
		voters++
		for id := range m.running {
			if id != vm && m.name(id) == e.Name {
				working++
			}
		}
	}
	return voters, working
}

// brokenSince is what the time of a VM that does not work is kept under.
func brokenSince(vm uuid.UUID) uuid.UUID { return uuid.NewSHA1(vm, []byte("broken")) }

func quorum(members int) int { return members/2 + 1 }

// expel takes the member of a node out of etcd.
func (m *masters) expel(ctx context.Context, name string) error {
	e := m.member(name)
	if e == nil {
		return nil
	}
	if err := m.api.RemoveEtcdMember(ctx, *e); err != nil {
		return err
	}
	m.members = slices.DeleteFunc(m.members, func(other etcd.Member) bool { return other.ID == e.ID })
	return nil
}

// several looks after a control plane of several nodes: lets the ones go that leave, replaces one that
// does not work, and clears up after the ones that are gone. It returns what the cluster waits for, ""
// when all nodes work.
func (p *pass) several(ctx context.Context, api Kubernetes, seen []kube.Node, nodes []store.Node, instances map[uuid.UUID]autoscaling.Instance,
) ([]openapi.HealthIssue, string, error) {
	if err := p.suspend(ctx); err != nil {
		return nil, "", err
	}
	m := &masters{api: api, seen: seen, nodes: nodes, instances: instances, working: map[uuid.UUID]bool{}, running: map[uuid.UUID]bool{}}
	for id, vm := range instances {
		if node := nodeOf(seen, id); node != nil && node.Ready && in(vm, autoscaling.InstanceLifecycleStateInService) && !unhealthy(vm) && vm.TerminationRequested == nil {
			m.working[id], m.running[id] = true, true
		} else if node != nil && node.Ready && (vm.TerminationRequested != nil || in(vm, autoscaling.InstanceLifecycleStateTerminatingWait)) {
			down, err := p.down(ctx, id)
			if err != nil {
				return nil, "", err
			}
			m.running[id] = !down
		}
	}
	if api == nil {
		issues, err := p.lost(ctx, m)
		if p.cluster.RestoreID != nil {
			// until the others have joined etcd needs the first one only, and nobody else has the data
			return nil, "The API of the cluster does not answer. If the VM that started from the backup is lost, restore the cluster again", err
		}
		return issues, "The API of the cluster does not answer", err
	}
	var err error
	if m.members, err = api.EtcdMembers(ctx); err != nil {
		return nil, "", p.unreachable(err)
	}
	waits := ""
	for _, id := range slices.SortedFunc(maps.Keys(instances), func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) }) {
		reason, err := p.master(ctx, m, id, instances[id])
		if err != nil {
			return nil, "", err
		}
		waits = cmp(waits, reason)
	}
	if err := p.clear(ctx, m); err != nil {
		return nil, "", err
	}
	if len(m.working) < int(p.cluster.ControlPlaneReplicas) {
		p.busy = true
		waits = cmp(waits, fmt.Sprintf("%d of %d control plane nodes work", len(m.working), p.cluster.ControlPlaneReplicas))
	}
	return p.fewer(ctx, m, waits)
}

func unhealthy(vm autoscaling.Instance) bool {
	return vm.HealthStatus != nil && *vm.HealthStatus == autoscaling.InstanceHealthStatusUnhealthy
}

// suspend keeps ovirt-autoscaling from replacing the VMs by itself: a storage that hangs for two minutes
// would cost the cluster all of them, and etcd with them. The group has it from the start; somebody may
// have resumed it.
func (p *pass) suspend(ctx context.Context) error {
	id, err := p.external(store.ResourceAutoscalingGroup)
	if err != nil {
		return err
	}
	group, err := uuid.Parse(id)
	if err != nil {
		return err
	}
	g, err := p.Autoscaling.Group(ctx, group)
	if err != nil {
		return notFoundIsFine(err)
	}
	if g.SuspendedProcesses != nil && slices.ContainsFunc(*g.SuspendedProcesses, func(s autoscaling.SuspendedProcess) bool {
		return s.Process == autoscaling.SuspendedProcessProcessReplaceUnhealthy
	}) || g.MarkedForDeletion != nil && *g.MarkedForDeletion {
		return nil
	}
	p.log.Warn("the replacement of unhealthy control plane VMs is suspended again")
	return p.Autoscaling.SuspendReplacement(ctx, group, suspendReason)
}

// lost holds the VMs that leave while the API does not answer, and tells when etcd cannot work.
func (p *pass) lost(ctx context.Context, m *masters) ([]openapi.HealthIssue, error) {
	running := 0
	for id, vm := range m.instances {
		// afterwards each has its time again to come back: they do not all do so at the same moment
		p.ages.drop(brokenSince(id))
		switch {
		case in(vm, autoscaling.InstanceLifecycleStateTerminatingWait):
			if err := p.hold(ctx, id); err != nil {
				return nil, err
			}
		case in(vm, autoscaling.InstanceLifecycleStateInService) && !unhealthy(vm):
			running++
		}
	}
	all := int(p.cluster.ControlPlaneReplicas)
	if running >= quorum(all) {
		// what was wrong with one of them is not over because nobody can look
		return slices.DeleteFunc(slices.Clone(p.cluster.Issues), func(i openapi.HealthIssue) bool {
			return i.Code != openapi.HealthIssueCodeControlPlaneUnhealthy
		}), nil
	}
	return []openapi.HealthIssue{{
		Code: openapi.HealthIssueCodeEtcdQuorumLost, ResourceIds: []string{},
		Message: fmt.Sprintf("%d of %d control plane VMs work, and etcd needs %d. No VM is replaced now, each has data of the cluster: "+
			"make the VMs run again in oVirt. If they are lost, restore the cluster from a backup", running, all, quorum(all)),
	}}, nil
}

func (p *pass) hold(ctx context.Context, vm uuid.UUID) error {
	action, err := p.leavingAction(ctx, vm)
	if err != nil || action == nil {
		return err
	}
	return p.extend(ctx, action)
}

// master does what one VM needs, and returns what it waits for.
func (p *pass) master(ctx context.Context, m *masters, id uuid.UUID, vm autoscaling.Instance) (string, error) {
	broken := brokenSince(id)
	if !unhealthy(vm) || !in(vm, autoscaling.InstanceLifecycleStateInService) {
		p.ages.drop(broken)
	}
	switch {
	case in(vm, autoscaling.InstanceLifecycleStateTerminatingWait):
		return p.dismiss(ctx, m, id)
	case leaving(vm) || vm.TerminationRequested != nil:
		p.busy = true
		return m.goes(id), nil
	case waiting(vm):
		return p.joins(ctx, m, id, vm)
	case !in(vm, autoscaling.InstanceLifecycleStateInService):
		p.busy = true
		return cmp(p.unstarted(ctx, map[uuid.UUID]autoscaling.Instance{id: vm}), "A control plane VM is being created"), nil
	case unhealthy(vm):
		return p.broken(ctx, m, id, broken)
	}
	return "", nil
}

// joins gives up a new VM that does not become a node. kubeadm may have made it a member of etcd.
func (p *pass) joins(ctx context.Context, m *masters, id uuid.UUID, vm autoscaling.Instance) (string, error) {
	p.busy = true
	row, node := m.row(id), nodeOf(m.seen, id)
	if node != nil && node.Ready {
		return m.name(id) + " is ready and goes behind the load balancer", nil
	}
	if name, err := p.fell(ctx, vm); name != "" || err != nil {
		return "The VM " + name + " went down while it started; another one takes its place", err
	}
	name, reason, late := m.name(id), "", false
	switch {
	case row == nil && p.ages.of(id, p.now()) > joinTimeout:
		late, reason = true, notAsked
	case row == nil:
		return "A control plane VM starts", nil
	case row.BootstrapState == openapi.NodeBootstrapStateWaiting:
		// one after another: its time begins with its turn
		p.ages.drop(id)
		return name + " waits for its turn to join", nil
	case row.BootstrapState == openapi.NodeBootstrapStateFailed || row.BootstrapState == openapi.NodeBootstrapStateRejected:
		reason = cmp(text(row.BootstrapMessage), "its configuration was asked for with two different keys")
	case p.ages.of(id, p.now()) > joinTimeout:
		late, reason = true, "it has not become ready: "+cmp(text(row.BootstrapMessage), "it has its configuration")
	default:
		return name + " joins: " + cmp(text(row.BootstrapMessage), "it has its configuration"), nil
	}
	if e := m.member(name); e != nil && !e.Learner && !m.without(id) {
		return name + " did not become a node, and etcd cannot do without it: " + reason, nil
	}
	if err := m.expel(ctx, name); err != nil {
		return "", p.unreachable(err)
	}
	if err := p.complete(ctx, id, autoscaling.InstanceLifecycleActionResultResultABANDON); err != nil {
		return "", err
	}
	// the others have told it themselves
	if late && p.ages.of(uuid.NewSHA1(id, []byte("given up")), p.now()) == 0 {
		vm := id.String()
		if err := p.Store.AddEvent(ctx, store.Event{
			ClusterID: p.cluster.ID, Type: openapi.EventTypeWarning, Reason: "NodeBootstrapTimeout", ResourceID: &vm,
			Message: "The control plane VM " + name + " is replaced: " + reason,
		}); err != nil {
			return "", err
		}
	}
	return name + " could not join: " + reason + ". Another VM takes its place", nil
}

// broken replaces a VM that does not work for some time, one at a time and only when the others do.
func (p *pass) broken(ctx context.Context, m *masters, id, since uuid.UUID) (string, error) {
	p.busy = true
	name := m.name(id)
	if p.ages.of(since, p.now()) < brokenTimeout {
		return "The VM of " + name + " does not work", nil
	}
	if !m.without(id) {
		return "The VM of " + name + " does not work, and etcd cannot do without it", nil
	}
	for other := range m.instances {
		if other != id && m.moves(other) {
			return "The VM of " + name + " does not work; it is replaced after " + m.name(other), nil
		}
	}
	vm := id.String()
	if err := p.Store.AddEvent(ctx, store.Event{
		ClusterID: p.cluster.ID, Type: openapi.EventTypeWarning, Reason: "ControlPlaneReplaced", ResourceID: &vm,
		Message: fmt.Sprintf("The control plane VM %s is replaced: it has not worked for %d minutes", name, int(brokenTimeout.Minutes())),
	}); err != nil {
		return "", err
	}
	p.log.WithField("vm", id).Warn("a broken control plane VM is replaced")
	gone := m.instances[id]
	gone.TerminationRequested = new(autoscaling.InstanceTerminationRequested("drain"))
	m.instances[id] = gone // the next one of this pass has to wait
	err := p.Autoscaling.DeleteInstance(ctx, id, autoscaling.DeleteInstanceParams{DecrementDesiredCapacity: new(false)})
	return "The VM of " + name + " is being replaced", notFoundIsFine(err)
}

// moves tells whether the members of etcd are about to change for a VM. One that is held back for the
// quorum, or that has not started for want of a host, changes nothing: to wait for it would be for ever.
func (m *masters) moves(id uuid.UUID) bool {
	vm := m.instances[id]
	switch {
	case in(vm, autoscaling.InstanceLifecycleStateTerminatingWait):
		return m.without(id)
	case leaving(vm) || vm.TerminationRequested != nil:
		return true
	case in(vm, autoscaling.InstanceLifecycleStateInService):
		return false
	}
	row := m.row(id)
	return row != nil && row.BootstrapState != openapi.NodeBootstrapStateWaiting
}

// dismiss lets a VM go: its pods move first, because its kubelet talks to the API on it, which ends with
// its etcd. Then its member leaves etcd, and its node Kubernetes.
func (p *pass) dismiss(ctx context.Context, m *masters, id uuid.UUID) (string, error) {
	p.busy = true
	action, err := p.leavingAction(ctx, id)
	if err != nil {
		return "", err
	}
	name, node := m.name(id), nodeOf(m.seen, id)
	if action == nil {
		return m.goes(id), nil
	}
	if e := m.member(name); e != nil && !e.Learner && !m.without(id) {
		return "The VM of " + name + " is to be deleted, and etcd cannot do without it: it is held back for up to 48 hours", p.extend(ctx, action)
	}
	// with a single member left the data would be on one disk: another one may join first, if it can
	few := uuid.NewSHA1(id, []byte("few"))
	if voters, _ := m.others(id); m.running[id] && voters < quorum(int(p.cluster.ControlPlaneReplicas)) && p.ages.of(few, p.now()) < joinTimeout {
		return "The VM of " + name + " is deleted after another one has joined", p.extend(ctx, action)
	}
	down, err := p.down(ctx, id)
	if err != nil {
		return "", err
	}
	if !down && node != nil && m.member(name) != nil {
		// not since the action started: it may have been held back for long
		taken := p.ages.of(uuid.NewSHA1(id, []byte("drain")), p.now())
		left, err := m.api.Drain(ctx, *node)
		if taken <= controlPlaneDrain {
			if err != nil {
				return "", p.unreachable(err)
			}
			if len(left) > 0 {
				return name + " is being emptied: it still has " + strings.Join(left, ", "), p.extend(ctx, action)
			}
		}
	}
	if err := m.expel(ctx, name); err != nil {
		return "", p.unreachable(err)
	}
	if node != nil {
		removed, err := true, error(nil)
		if down {
			removed, err = m.api.RemoveDeadNode(ctx, node.Name)
		} else {
			err = m.api.DeleteNode(ctx, node.Name)
		}
		if err != nil {
			return "", p.unreachable(err)
		}
		if !removed {
			return "The volumes of " + name + " are being detached", p.extend(ctx, action)
		}
	}
	if _, err := p.Autoscaling.CompleteLifecycleAction(ctx, id, hookTerminating, autoscaling.InstanceLifecycleActionResultResultCONTINUE); notFoundIsFine(err) != nil {
		return "", err
	}
	return "The VM of " + name + " is being deleted", p.Store.RemoveNode(ctx, id)
}

// clear takes out what is left of the VMs that are gone without a hook: deleted by hand, or while they
// joined. A member of etcd that nobody runs counts for the quorum, and keeps new ones out.
func (p *pass) clear(ctx context.Context, m *masters) error {
	settled := true
	for i := range m.nodes {
		n := &m.nodes[i]
		if _, there := m.instances[n.VMID]; there {
			settled = settled && (n.BootstrapState == openapi.NodeBootstrapStateReady || n.BootstrapState == openapi.NodeBootstrapStateWaiting)
			continue
		}
		if _, err := p.Engine.VM(ctx, n.VMID.String()); !clients.IsNotFound(err) {
			// one that was only detached still works
			settled = false
			if err != nil {
				return err
			}
			continue
		}
		p.busy = true
		if err := m.expel(ctx, n.Name); err != nil {
			return p.unreachable(err)
		}
		if node := nodeOf(m.seen, n.VMID); node != nil {
			removed, err := m.api.RemoveDeadNode(ctx, node.Name)
			if err != nil {
				return p.unreachable(err)
			}
			if !removed {
				continue
			}
		}
		p.log.WithField("node", n.Name).Info("removed a control plane node whose VM is gone")
		if err := p.Store.RemoveNode(ctx, n.VMID); err != nil {
			return err
		}
	}
	for id := range m.instances {
		// the database may be an older one that was restored: then it does not know all nodes
		settled = settled && (m.row(id) != nil || nodeOf(m.seen, id) == nil)
	}
	if !settled {
		return nil
	}
	for _, e := range slices.Clone(m.members) {
		known := slices.ContainsFunc(m.nodes, func(n store.Node) bool { return n.Name == e.Name }) ||
			slices.ContainsFunc(m.seen, func(n kube.Node) bool { return n.Name == e.Name })
		if known {
			continue
		}
		// kubeadm adds the member before it starts: this one never did, or its node is gone
		p.log.WithField("member", e.Name).Warn("removed a member of etcd that has no node")
		if err := m.api.RemoveEtcdMember(ctx, e); err != nil {
			return p.unreachable(err)
		}
	}
	return nil
}

// fewer tells users when not all control plane nodes work, not at once: a restart is soon over.
func (p *pass) fewer(ctx context.Context, m *masters, waits string) ([]openapi.HealthIssue, string, error) {
	quiet := uuid.NewSHA1(p.cluster.ID, []byte("control plane"))
	if p.cluster.Status == openapi.ClusterStatusUPDATING {
		issue, err := p.controlPlaneIssue(ctx, waits)
		if issue != nil {
			return []openapi.HealthIssue{*issue}, waits, err
		}
		return nil, waits, err
	}
	if len(m.working) >= int(p.cluster.ControlPlaneReplicas) {
		p.ages.drop(quiet)
		return nil, waits, nil
	}
	reported := slices.ContainsFunc(p.cluster.Issues, func(i openapi.HealthIssue) bool { return i.Code == openapi.HealthIssueCodeControlPlaneUnhealthy })
	if p.ages.of(quiet, p.now()) < blip && !reported {
		return nil, waits, nil
	}
	message := fmt.Sprintf("%d of %d control plane nodes work", len(m.working), p.cluster.ControlPlaneReplicas)
	if len(m.working) >= quorum(int(p.cluster.ControlPlaneReplicas)) {
		message += fmt.Sprintf(". The cluster goes on with them; a VM that has not worked for %d minutes is replaced", int(brokenTimeout.Minutes()))
	}
	return []openapi.HealthIssue{{
		Code: openapi.HealthIssueCodeControlPlaneUnhealthy, ResourceIds: []string{}, Message: message,
	}}, waits, nil
}
