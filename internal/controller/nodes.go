package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/addons"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/autoscaling"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// silence is when a VM should have asked for its configuration.
const silence = 10 * time.Minute

// machines are the VMs of the control plane, by their id.
func (p *pass) machines(ctx context.Context) (map[uuid.UUID]autoscaling.Instance, error) {
	id, err := p.external(store.ResourceAutoscalingGroup)
	if err != nil {
		return nil, err
	}
	group, err := uuid.Parse(id)
	if err != nil {
		return nil, err
	}
	list, err := p.Autoscaling.GroupInstances(ctx, group)
	if err != nil {
		return nil, err
	}
	machines := map[uuid.UUID]autoscaling.Instance{}
	for _, i := range list {
		machines[i.InstanceID] = i
	}
	return machines, nil
}

func (p *pass) controlPlaneNodes(ctx context.Context) ([]store.Node, error) {
	nodes, err := p.Store.Nodes(ctx, p.cluster.ID)
	return slices.DeleteFunc(nodes, func(n store.Node) bool { return n.Role != openapi.NodeRoleControlPlane }), err
}

func waiting(i autoscaling.Instance) bool {
	return i.LifecycleState != nil && *i.LifecycleState == autoscaling.InstanceLifecycleStatePendingWait
}

// complete ends the wait of a new VM.
func (p *pass) complete(ctx context.Context, vm uuid.UUID, result autoscaling.InstanceLifecycleActionResultResult) error {
	_, err := p.Autoscaling.CompleteLifecycleAction(ctx, vm, hookLaunching, result)
	return notFoundIsFine(err)
}

// controlPlaneInit waits for the node that starts the cluster. Its API cannot be reached before the
// VM is in service, so here the report of the node counts.
func (p *pass) controlPlaneInit(ctx context.Context) error {
	nodes, err := p.controlPlaneNodes(ctx)
	if err != nil {
		return err
	}
	machines, err := p.machines(ctx)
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
	if first == nil {
		return p.nobody(machines)
	}
	vm, there := machines[first.VMID]
	switch {
	case !there:
		return waitFor("The VM of %s was deleted; another one takes its place", first.Name)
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

// nobody tells why no VM has asked for its configuration.
func (p *pass) nobody(machines map[uuid.UUID]autoscaling.Instance) error {
	for _, vm := range machines {
		if p.now().Sub(vm.CreatedAt) > silence {
			return waitFor("The VM %s runs for more than %d minutes and has not asked for its configuration. "+
				"The network of the nodes must let them reach %s", vm.InstanceID, int(silence.Minutes()), p.Settings.API.PublicURL)
		}
	}
	return waitFor("The first VM is being created")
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
	return &waitError{"The API of the cluster does not answer at " + *p.cluster.Endpoint, err}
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
	for name, manifest := range map[string][]byte{"the network of the pods": addons.Network, "the rights of the users": addons.Access} {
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
	return p.allReady(ctx)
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

// watchNodes stores how the control plane nodes are and returns how many are ready. A new one that
// is ready goes into service.
func (p *pass) watchNodes(ctx context.Context, api Kubernetes) (int, error) {
	seen, err := api.Nodes(ctx)
	if err != nil {
		return 0, p.unreachable(err)
	}
	nodes, err := p.controlPlaneNodes(ctx)
	if err != nil {
		return 0, err
	}
	machines, err := p.machines(ctx)
	if err != nil {
		return 0, err
	}
	ready := 0
	for i := range nodes {
		node := &nodes[i]
		is := kube.Node{}
		if at := slices.IndexFunc(seen, func(n kube.Node) bool { return n.VM == node.VMID }); at >= 0 {
			is = seen[at]
		}
		facts := store.NodeFacts{Ready: &is.Ready}
		if is.KubeletVersion != "" {
			facts.KubeletVersion = &is.KubeletVersion
		}
		if is.InternalIP != "" {
			facts.InternalIP = &is.InternalIP
		}
		vm, there := machines[node.VMID]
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
			if err := p.complete(ctx, node.VMID, autoscaling.InstanceLifecycleActionResultResultCONTINUE); err != nil {
				return 0, err
			}
		}
		if err := p.Store.SetNodeFacts(ctx, node, facts); err != nil {
			return 0, err
		}
		if is.Ready && there {
			ready++
		}
	}
	return ready, nil
}

// look is the pass over a cluster that works.
func (p *pass) look(ctx context.Context) error {
	api, err := p.connect(ctx)
	if err != nil {
		return err
	}
	issues := slices.DeleteFunc(slices.Clone(p.cluster.Issues), func(i openapi.HealthIssue) bool {
		return i.Code == openapi.HealthIssueCodeAPIUnreachable
	})
	failed := api.Ready(ctx)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if failed != nil {
		issues = append(issues, openapi.HealthIssue{
			Code: openapi.HealthIssueCodeAPIUnreachable, Message: "The API of the cluster does not answer at " + *p.cluster.Endpoint,
			ResourceIds: []string{},
		})
	}
	if len(issues) != len(p.cluster.Issues) {
		p.cluster.Issues = issues
		if err := p.Store.SetClusterFacts(ctx, p.cluster, "issues"); err != nil {
			return err
		}
		p.log.WithError(failed).Info("the health of the cluster has changed")
	}
	if failed == nil {
		if _, err := p.watchNodes(ctx, api); err != nil {
			return err
		}
	}
	return p.refresh(ctx)
}

// keep leaves the VMs of a cluster whose creation has failed as they are, for whoever looks for the
// reason. Without it ovirt-autoscaling would replace them again and again.
func (p *pass) keep(ctx context.Context) error {
	if r := p.resource(store.ResourceAutoscalingGroup); r == nil || r.ExternalID == nil {
		return nil
	}
	machines, err := p.machines(ctx)
	if err != nil {
		return notFoundIsFine(err)
	}
	for id, vm := range machines {
		if waiting(vm) {
			if err := p.complete(ctx, id, autoscaling.InstanceLifecycleActionResultResultCONTINUE); err != nil {
				return err
			}
		}
	}
	return nil
}
