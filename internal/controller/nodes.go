package controller

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/addons"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// silence is when a VM should have asked for its configuration.
const silence = 10 * time.Minute

// blip is how long the API of a cluster may not answer before it is a problem: a network loses packets.
const blip = 30 * time.Second

// instances are the VMs of the control plane, by their id.
func (p *pass) instances(ctx context.Context) (map[uuid.UUID]autoscaling.Instance, error) {
	id, err := p.external(store.ResourceAutoscalingGroup)
	if err != nil {
		return nil, err
	}
	group, err := uuid.Parse(id)
	if err != nil {
		return nil, err
	}
	return p.instancesOf(ctx, group)
}

func (p *pass) instancesOf(ctx context.Context, group uuid.UUID) (map[uuid.UUID]autoscaling.Instance, error) {
	list, err := p.Autoscaling.GroupInstances(ctx, group)
	if err != nil {
		return nil, err
	}
	instances := map[uuid.UUID]autoscaling.Instance{}
	for _, i := range list {
		instances[i.InstanceID] = i
	}
	return instances, nil
}

func (p *pass) controlPlaneNodes(ctx context.Context) ([]store.Node, error) {
	nodes, err := p.Store.Nodes(ctx, p.cluster.ID)
	return slices.DeleteFunc(nodes, func(n store.Node) bool { return n.Role != openapi.NodeRoleControlPlane }), err
}

func in(i autoscaling.Instance, state autoscaling.InstanceLifecycleState) bool {
	return i.LifecycleState != nil && *i.LifecycleState == state
}

func waiting(i autoscaling.Instance) bool {
	return in(i, autoscaling.InstanceLifecycleStatePendingWait)
}

// complete ends the wait of a new VM.
func (p *pass) complete(ctx context.Context, vm uuid.UUID, result autoscaling.InstanceLifecycleActionResultResult) error {
	_, err := p.Autoscaling.CompleteLifecycleAction(ctx, vm, hookLaunching, result)
	return notFoundIsFine(err)
}

// notStarted is how long a new VM may be down before that is told: the engine needs a moment for each.
const notStarted = time.Minute

// unstarted tells why a new VM does not start, "" when all do. ovirt-autoscaling tries it for some
// minutes and then makes another VM, which has the same fate on a cluster without room.
func (p *pass) unstarted(ctx context.Context, instances map[uuid.UUID]autoscaling.Instance) string {
	for id, vm := range instances {
		if !in(vm, autoscaling.InstanceLifecycleStatePending) {
			continue
		}
		p.busy = true
		since := uuid.NewSHA1(id, []byte("down"))
		machine, err := p.Engine.VM(ctx, id.String())
		if err != nil || machine.Status != "down" {
			p.ages.drop(since)
			continue
		}
		if p.ages.of(since, p.now()) < notStarted {
			continue
		}
		// only to tell it: the pass goes on without an answer
		if reason, err := p.Engine.WhyNotRunning(ctx, machine.Name); err == nil && reason != "" {
			return "The engine does not start " + machine.Name + ": " + reason
		}
	}
	return ""
}

// fell gives up a new VM that went down, with its host or by hand, and returns its name, "" when it did
// not. ovirt-autoscaling looks at the health of a VM once it is in service: it would wait for the whole
// timeout of the hook for one that nobody starts again.
func (p *pass) fell(ctx context.Context, vm autoscaling.Instance) (string, error) {
	machine, err := p.Engine.VM(ctx, vm.InstanceID.String())
	if err != nil || machine.Status != "down" {
		// without an answer it has the time of the hook
		return "", nil //nolint:nilerr // see above
	}
	id := vm.InstanceID.String()
	_, err = p.Autoscaling.CompleteLifecycleAction(ctx, vm.InstanceID, hookLaunching, autoscaling.InstanceLifecycleActionResultResultABANDON)
	if clients.IsNotFound(err) {
		// that was the pass before
		return machine.Name, nil
	}
	if err != nil {
		return "", err
	}
	p.log.WithField("vm", id).Warn("a new VM went down before it was a node")
	return machine.Name, p.Store.AddEvent(ctx, store.Event{
		ClusterID: p.cluster.ID, Type: openapi.EventTypeWarning, Reason: "NodeDown", ResourceID: &id,
		Message: machine.Name + " is replaced: its VM went down before it was a node",
	})
}

// controlPlaneInit waits for the node that starts the cluster. Its API cannot be reached before the
// VM is in service, so here the report of the node counts.
func (p *pass) controlPlaneInit(ctx context.Context) error {
	nodes, err := p.controlPlaneNodes(ctx)
	if err != nil {
		return err
	}
	instances, err := p.instances(ctx)
	if err != nil {
		return err
	}
	var first *store.Node
	for i := range nodes {
		if nodes[i].BootstrapState == openapi.NodeBootstrapStateRejected {
			// whoever it was may have the private keys of the cluster
			return &finalError{"The configuration of the node " + nodes[i].Name + " was asked for with two different keys. " +
				"One of the two is not the VM and may know the private keys of the cluster: delete it"}
		}
		if nodes[i].IsInit {
			first = &nodes[i]
		}
	}
	for _, vm := range instances {
		if !waiting(vm) {
			continue
		}
		if name, err := p.fell(ctx, vm); err != nil {
			return err
		} else if name != "" {
			return waitFor("The VM %s went down while it started; another one takes its place", name)
		}
	}
	vm, there := autoscaling.Instance{}, false
	if first != nil {
		vm, there = instances[first.VMID]
	}
	if !there {
		if reason := p.unstarted(ctx, instances); reason != "" {
			return waitFor("%s", reason)
		}
	}
	switch {
	case first == nil:
		return p.nobody(ctx, instances)
	case !there:
		return p.noVM(ctx, instances, "The VM of "+first.Name+" was deleted; another one takes its place")
	case leaving(vm):
		// only to tell it: without an answer it may as well take a little longer
		if held, err := p.Engine.HasSnapshots(ctx, first.VMID.String()); err == nil && held {
			return waitFor("The VM of %s cannot be deleted: its disk with the data of the cluster is in a snapshot. "+
				"Delete the snapshots of this VM in oVirt", first.Name)
		}
		return waitFor("The VM of %s is being deleted; another one takes its place", first.Name)
	case first.BootstrapState == openapi.NodeBootstrapStateFailed:
		if waiting(vm) {
			if err := p.complete(ctx, vm.InstanceID, autoscaling.InstanceLifecycleActionResultResultABANDON); err != nil {
				return err
			}
		}
		return waitFor("%s could not start: %s. Another VM takes its place", first.Name, text(first.BootstrapMessage))
	case first.BootstrappedAt == nil:
		return waitFor("%s starts the cluster: %s", first.Name, cmp(text(first.BootstrapMessage), "it has its configuration"))
	case vm.LifecycleState != nil && *vm.LifecycleState == autoscaling.InstanceLifecycleStateInService:
		return nil
	case !waiting(vm):
		return waitFor("%s is ready; ovirt-autoscaling has not seen its address yet", first.Name)
	}
	if err := p.complete(ctx, vm.InstanceID, autoscaling.InstanceLifecycleActionResultResultCONTINUE); err != nil {
		return err
	}
	return waitFor("%s is ready and goes behind the load balancer", first.Name)
}

func cmp(value, otherwise string) string {
	if value == "" {
		return otherwise
	}
	return value
}

// refusals is how many VMs in a row the engine must refuse before that is told: the next one may do.
const refusals = 3

// engineFault finds what the engine says in a message of ovirt-autoscaling.
var engineFault = regexp.MustCompile(`Fault detail is "\[?(.+?)\]?"`)

// refused tells why a group gets no VMs, "" when it does. ovirt-autoscaling tries again and again.
func (p *pass) refused(ctx context.Context, group, template uuid.UUID, whose string) (string, error) {
	last, err := p.Autoscaling.Activities(ctx, group, 10*refusals)
	if err != nil {
		return "", notFoundIsFine(err)
	}
	last = slices.DeleteFunc(last, func(a autoscaling.Activity) bool { return a.Activity != autoscaling.ActivityActivityLaunch })
	if len(last) < refusals {
		return "", nil
	}
	fault := ""
	for _, a := range last[:refusals] {
		found := engineFault.FindStringSubmatch(text(a.StatusMessage))
		if a.Status != autoscaling.ActivityStatusFailed || found == nil {
			return "", nil
		}
		fault = cmp(fault, found[1])
	}
	if _, err := p.Engine.Template(ctx, template.String()); clients.IsNotFound(err) {
		return "The template of the " + whose + " is not in the engine any more: upgrade the " + whose + " to the image in the catalog", nil
	}
	return "The engine makes no VM: " + fault, nil
}

// noVM waits for a VM of the control plane, and tells when the engine makes none.
func (p *pass) noVM(ctx context.Context, instances map[uuid.UUID]autoscaling.Instance, otherwise string) error {
	if len(instances) > 0 || p.cluster.TemplateID == nil {
		return waitFor("%s", otherwise)
	}
	id, err := p.external(store.ResourceAutoscalingGroup)
	if err != nil {
		return err
	}
	group, err := uuid.Parse(id)
	if err != nil {
		return err
	}
	reason, err := p.refused(ctx, group, *p.cluster.TemplateID, "control plane")
	if err != nil {
		return err
	}
	return waitFor("%s", cmp(reason, otherwise))
}

// nobody tells why no VM has asked for its configuration.
func (p *pass) nobody(ctx context.Context, instances map[uuid.UUID]autoscaling.Instance) error {
	for _, vm := range instances {
		if p.ages.of(vm.InstanceID, p.now()) <= silence {
			continue
		}
		id := vm.InstanceID.String()
		name := id
		if machine, err := p.Engine.VM(ctx, id); err == nil {
			name = machine.Name
		}
		reason := fmt.Sprintf("The VM %s runs for more than %d minutes and has not asked for its configuration. "+
			"%s", name, int(silence.Minutes()), proxyHint)
		if p.ages.of(uuid.NewSHA1(vm.InstanceID, []byte("silent")), p.now()) == 0 {
			if err := p.Store.AddEvent(ctx, store.Event{
				ClusterID: p.cluster.ID, Type: openapi.EventTypeWarning, Reason: "NodeSilent", ResourceID: &id, Message: reason,
			}); err != nil {
				return err
			}
		}
		return waitFor("%s", reason)
	}
	return p.noVM(ctx, instances, "The first VM is being created")
}

func (p *pass) connect(ctx context.Context) (Kubernetes, error) {
	if p.cluster.Endpoint == nil {
		return nil, fmt.Errorf("the cluster %s has no endpoint", p.cluster.ID)
	}
	authorities, err := pki.Load(ctx, p.Store, p.cluster.ID)
	if err != nil {
		return nil, err
	}
	return p.Connect(*p.cluster.Endpoint, authorities)
}

func (p *pass) unreachable(err error) error {
	return &waitError{silent(err), err}
}

func (p *pass) apiAvailable(ctx context.Context) error {
	api, err := p.connect(ctx)
	if err != nil {
		return err
	}
	if err := api.Ready(ctx); err != nil {
		return p.unreachable(err)
	}
	return p.Store.SetAPISeen(ctx, p.cluster.ID, p.now().UTC())
}

func (p *pass) clusterNetwork(ctx context.Context) error {
	api, err := p.connect(ctx)
	if err != nil {
		return err
	}
	for name, manifest := range map[string][]byte{
		"the images of kube-proxy and CoreDNS": addons.System, "the network of the pods": addons.Network, "the rights of the users": addons.Access,
	} {
		if err := api.Apply(ctx, manifest); err != nil {
			return &waitError{"The cluster does not take " + name, err}
		}
	}
	return nil
}

func (p *pass) controlPlaneJoin(ctx context.Context) error {
	if p.cluster.ControlPlaneReplicas == 1 {
		return errSkip
	}
	api, err := p.connect(ctx)
	if err != nil {
		return err
	}
	seen, err := api.Nodes(ctx)
	if err != nil {
		return p.unreachable(err)
	}
	_, waits, err := p.lookAtControlPlane(ctx, api, seen)
	if err == nil && waits != "" {
		err = waitFor("%s", waits)
	}
	return err
}

func (p *pass) ready(ctx context.Context) error {
	if err := p.allReady(ctx); err != nil {
		return err
	}
	api, err := p.connect(ctx)
	if err != nil {
		return err
	}
	resolves, err := api.DNSReady(ctx)
	if err != nil {
		return p.unreachable(err)
	}
	if !resolves {
		return waitFor("CoreDNS is starting")
	}
	return nil
}

func (p *pass) allReady(ctx context.Context) error {
	api, err := p.connect(ctx)
	if err != nil {
		return err
	}
	ready, err := p.watchNodes(ctx, api)
	if err != nil {
		return err
	}
	if ready < int(p.cluster.ControlPlaneReplicas) {
		return waitFor("%d of %d control plane nodes are ready", ready, p.cluster.ControlPlaneReplicas)
	}
	return nil
}

// watchNodes stores how the control plane nodes are and returns how many are ready.
func (p *pass) watchNodes(ctx context.Context, api Kubernetes) (int, error) {
	seen, err := api.Nodes(ctx)
	if err != nil {
		return 0, p.unreachable(err)
	}
	nodes, err := p.controlPlaneNodes(ctx)
	if err != nil {
		return 0, err
	}
	instances, err := p.instances(ctx)
	if err != nil {
		return 0, err
	}
	return p.observe(ctx, api, seen, nodes, instances)
}

// nodeOf returns the node of a VM, or nil.
func nodeOf(seen []kube.Node, vm uuid.UUID) *kube.Node {
	if i := slices.IndexFunc(seen, func(n kube.Node) bool { return n.VM == vm }); i >= 0 {
		return &seen[i]
	}
	return nil
}

// observe stores how nodes are and returns how many are ready. A new one that is ready goes into
// service.
func (p *pass) observe(ctx context.Context, api Kubernetes, seen []kube.Node, nodes []store.Node, instances map[uuid.UUID]autoscaling.Instance) (int, error) {
	ready := 0
	for i := range nodes {
		node := &nodes[i]
		is := kube.Node{}
		if known := nodeOf(seen, node.VMID); known != nil {
			is = *known
		}
		facts := store.NodeFacts{Ready: &is.Ready}
		if is.KubeletVersion != "" {
			facts.KubeletVersion = &is.KubeletVersion
		}
		if is.InternalIP != "" {
			facts.InternalIP = &is.InternalIP
		}
		vm, there := instances[node.VMID]
		if there && vm.LifecycleState != nil {
			facts.LifecycleState = new(string(*vm.LifecycleState))
		}
		if is.Ready && node.BootstrapState != openapi.NodeBootstrapStateReady {
			// before it is stored: afterwards nobody would do it
			if err := api.RevokeToken(ctx, node.VMID); err != nil {
				return 0, p.unreachable(err)
			}
		}
		if is.Ready && there && waiting(vm) {
			p.busy = true
			if err := p.complete(ctx, node.VMID, autoscaling.InstanceLifecycleActionResultResultCONTINUE); err != nil {
				return 0, err
			}
		}
		if err := p.Store.SetNodeFacts(ctx, node, facts); err != nil {
			return 0, err
		}
		if is.Ready && there && !leaving(vm) {
			ready++
		}
	}
	return ready, nil
}

// entry tells when the users cannot reach the cluster: the service itself does not use the floating IP, so
// nothing else would show that it is gone.
func (p *pass) entry(ctx context.Context) ([]openapi.HealthIssue, error) {
	if r := p.resource(store.ResourceFloatingIP); r == nil || r.ExternalID == nil || p.cluster.Endpoint == nil {
		return nil, nil
	}
	endpoint, err := url.Parse(*p.cluster.Endpoint)
	if err != nil {
		return nil, err
	}
	addresses, err := p.OVN.FloatingIPs(ctx, ovn.Filter{"floating_network_id": p.cluster.ExternalNetworkID.String()})
	if err != nil {
		// what was wrong is not over because nobody can look
		return slices.DeleteFunc(slices.Clone(p.cluster.Issues), func(i openapi.HealthIssue) bool {
			return i.Code != openapi.HealthIssueCodeFloatingIPMissing
		}), err
	}
	// the certificate of the API is for this address only
	i := slices.IndexFunc(addresses, func(f ovn.FloatingIP) bool {
		return f.Address == endpoint.Hostname() && (f.Description == p.marker() || p.known(store.ResourceFloatingIP, f.ID))
	})
	balancer, problem := p.name("api"), ""
	switch {
	case i < 0:
		problem = fmt.Sprintf("is gone. Create it again with the same address, for the port of the load balancer %s and with the description %q",
			balancer, p.marker())
	case addresses[i].PortID == "":
		problem = "leads nowhere. Associate it with the port of the load balancer " + balancer
	default:
		return nil, nil
	}
	return []openapi.HealthIssue{{
		Code: openapi.HealthIssueCodeFloatingIPMissing, ResourceIds: []string{},
		Message: fmt.Sprintf("The cluster works, but its users cannot reach it: the floating IP %s %s", endpoint.Hostname(), problem),
	}}, nil
}

func leaving(i autoscaling.Instance) bool {
	return i.LifecycleState != nil && strings.HasPrefix(string(*i.LifecycleState), "Terminating")
}

// look is the pass over a cluster that works. What fails for one part of it is no matter for the
// others.
func (p *pass) look(ctx context.Context) (time.Duration, error) {
	api, err := p.connect(ctx)
	if err != nil {
		return 0, err
	}
	var issues []openapi.HealthIssue
	failed := api.Ready(ctx)
	var seen []kube.Node
	if failed == nil {
		seen, failed = api.Nodes(ctx)
	}
	if ctx.Err() != nil {
		return 0, context.Cause(ctx)
	}
	if failed != nil {
		api = nil
		p.log.WithError(failed).Debug("the API of the cluster does not answer")
	}
	quiet := uuid.NewSHA1(p.cluster.ID, []byte("api"))
	reported := slices.ContainsFunc(p.cluster.Issues, func(i openapi.HealthIssue) bool { return i.Code == openapi.HealthIssueCodeAPIUnreachable })
	switch {
	case failed == nil:
		p.ages.drop(quiet)
	case p.ages.of(quiet, p.now()) < blip && !reported:
		// asked again soon
		p.busy = true
	case p.cluster.Status != openapi.ClusterStatusUPDATING || p.overdue():
		issues = append(issues, openapi.HealthIssue{
			Code: openapi.HealthIssueCodeAPIUnreachable, Message: silent(failed),
			ResourceIds: []string{},
		})
	}

	backup, err := p.pendingBackup(ctx)
	if err != nil {
		return 0, err
	}
	if backup != nil && backup.StatusReason != nil && failed == nil {
		issues = append(issues, openapi.HealthIssue{
			Code: openapi.HealthIssueCodeBackupFailed, Message: "The cluster is not backed up: " + *backup.StatusReason, ResourceIds: []string{},
		})
	}
	entry, lookup := p.entry(ctx)
	issues = append(issues, entry...)
	_, strays := p.strayPorts(ctx)
	leaves, waits, err := p.lookAtControlPlane(ctx, api, seen)
	errs := []error{lookup, strays, err, p.nameNodes(ctx)}
	if err != nil {
		// an upgrade does not go on without knowing how the control plane is
		waits = cmp(waits, describe(err))
	}
	issues = append(issues, leaves...)
	if !slices.EqualFunc(issues, p.cluster.Issues, func(a, b openapi.HealthIssue) bool { return a.Code == b.Code && a.Message == b.Message }) {
		if err := p.Store.SetClusterIssues(ctx, p.cluster, issues); err != nil {
			return 0, err
		}
		p.log.WithError(failed).WithField("issues", len(issues)).Info("the health of the cluster has changed")
	}

	groups, err := p.Store.NodeGroups(ctx, p.cluster.ID)
	if err != nil {
		return 0, err
	}
	nodes, err := p.Store.Nodes(ctx, p.cluster.ID)
	if err != nil {
		return 0, err
	}
	// a VM any group still has is not gone
	known := map[uuid.UUID]bool{}
	for i := range groups {
		if err := p.nodeGroup(ctx, api, seen, &groups[i], nodes, known); err != nil {
			errs = append(errs, fmt.Errorf("the node group %s: %w", groups[i].Name, err))
		}
		if ctx.Err() != nil {
			return 0, context.Cause(ctx)
		}
	}
	errs = append(errs, p.sweep(ctx, api, seen, nodes, known), p.gateways(ctx, api, seen))
	if api != nil && p.cluster.Status == openapi.ClusterStatusACTIVE {
		moved, err := api.MoveDNS(ctx, seen)
		if moved {
			p.log.Info("CoreDNS moves from the control plane to the workers")
		}
		errs = append(errs, err, p.driver(ctx, api), p.answerNames(ctx, api))
	}
	more, err := p.volumes().Sweep(ctx, p.cluster.ID)
	p.busy = p.busy || more
	errs = append(errs, err)
	if p.cluster.Status == openapi.ClusterStatusUPDATING {
		p.setDriver("")
		err = p.upgrade(ctx, api, waits)
	} else {
		_, _, err = p.refresh(ctx, p.controlPlane())
	}
	errs = append(errs, err)
	if p.busy {
		return p.soon, errors.Join(errs...)
	}
	return later, errors.Join(errs...)
}

// lookAtControlPlane sees the control plane through when ovirt-autoscaling replaces its VM, because it is
// down for one, and returns what that waits for. Without a data disk the VM has all data of the
// cluster: then it is kept, and a hook can only delay its end.
func (p *pass) lookAtControlPlane(ctx context.Context, api Kubernetes, seen []kube.Node) ([]openapi.HealthIssue, string, error) {
	instances, err := p.instances(ctx)
	if err != nil {
		return nil, "", err
	}
	nodes, err := p.controlPlaneNodes(ctx)
	if err != nil {
		return nil, "", err
	}
	if api != nil {
		if _, err := p.observe(ctx, api, seen, nodes, instances); err != nil {
			return nil, "", err
		}
	}
	if p.startsOver() {
		waits, err := p.startOver(ctx, api, seen, nodes, instances)
		if err != nil {
			return nil, waits, err
		}
		issue, err := p.controlPlaneIssue(ctx, waits)
		if issue != nil {
			return []openapi.HealthIssue{*issue}, waits, err
		}
		return nil, waits, err
	}
	if p.cluster.ControlPlaneReplicas > 1 {
		return p.several(ctx, api, seen, nodes, instances)
	}
	if p.movable() {
		waits, err := p.replace(ctx, instances)
		if err != nil {
			return nil, waits, err
		}
		issue, err := p.controlPlaneIssue(ctx, waits)
		if issue != nil {
			return []openapi.HealthIssue{*issue}, waits, err
		}
		return nil, waits, err
	}
	var issues []openapi.HealthIssue
	for id, vm := range instances {
		if !in(vm, autoscaling.InstanceLifecycleStateTerminatingWait) {
			continue
		}
		name := id.String()
		if i := slices.IndexFunc(nodes, func(n store.Node) bool { return n.VMID == id }); i >= 0 {
			name = nodes[i].Name
		}
		issues = append(issues, openapi.HealthIssue{
			Code: openapi.HealthIssueCodeControlPlaneUnhealthy, ResourceIds: []string{id.String()},
			Message: "ovirt-autoscaling is about to delete " + name + ", which has all data of the cluster. " +
				"The deletion is held back for up to 48 hours: save the data",
		})
		action, err := p.leavingAction(ctx, id)
		if err == nil && action != nil {
			err = p.extend(ctx, action)
		}
		if err != nil {
			return issues, "", err
		}
	}
	return issues, "", nil
}

// keep leaves the VMs of a cluster whose creation has failed as they are, for whoever looks for the
// reason. Without it ovirt-autoscaling would replace them again and again.
func (p *pass) keep(ctx context.Context) error {
	if r := p.resource(store.ResourceAutoscalingGroup); r == nil || r.ExternalID == nil {
		return nil
	}
	instances, err := p.instances(ctx)
	if err != nil {
		return notFoundIsFine(err)
	}
	for id, vm := range instances {
		if waiting(vm) {
			if err := p.complete(ctx, id, autoscaling.InstanceLifecycleActionResultResultCONTINUE); err != nil {
				return err
			}
		}
	}
	return nil
}
