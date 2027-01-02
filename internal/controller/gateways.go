package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/alb"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/gateway"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/kube"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	// tagGatewayCluster is another tag than that of the load balancer of the API, which is looked for by its tag
	tagGatewayCluster = "ovks:gateway-cluster-id"
	tagGateway        = "ovks:gateway="
	tagSecret         = "ovks:secret=" // #nosec G101 -- the name of a secret, not one
	// the node ports of Kubernetes
	firstNodePort, lastNodePort = 30000, 32767
)

// balancing is the work on the application load balancers of a cluster.
type balancing struct {
	*pass
	// nodes are the addresses of the members by their names
	nodes map[string]string
	// certificates are the ones in the service, by the names of their secrets
	certificates map[string]alb.Certificate
	floating     []ovn.FloatingIP
}

// balancingOperator tells ovirt-loadbalancing-provider that an object is of this service: nobody else may change it there.
func (p *pass) balancingOperator() alb.Operator {
	return alb.Operator{Name: "Kubernetes", URL: "/ovirt-k8s-service-ui/#/clusters/" + p.cluster.ID.String(), Place: "kubernetes"}
}

func (p *pass) gatewayMarker() string { return tagGatewayCluster + "=" + p.cluster.ID.String() }

// gateways gives every Gateway of our class a load balancer, and takes away the ones whose Gateway is gone.
func (p *pass) gateways(ctx context.Context, api Kubernetes, seen []kube.Node) error {
	if p.ALB == nil || api == nil {
		return nil
	}
	if err := p.gatewayClass(ctx, api); err != nil {
		return err
	}
	objects, err := api.Gateways(ctx)
	if err != nil {
		return err
	}
	shown, err := p.Store.LoadBalancers(ctx, p.cluster.ID)
	if err != nil {
		return err
	}
	there, err := p.ALB.LoadBalancers(ctx, p.gatewayMarker())
	if err != nil {
		return err
	}
	wanted := gateway.Translate(objects)
	if len(wanted)+len(there)+len(shown) == 0 {
		return nil
	}
	w, err := p.balancing(ctx)
	if err != nil {
		return err
	}
	if err := w.claim(ctx, there); err != nil {
		return err
	}
	if w.nodes, err = p.members(ctx, seen); err != nil {
		return err
	}

	items, errs := []openapi.LoadBalancer{}, []error{}
	var surplus []alb.LoadBalancer
	mine := map[string]alb.LoadBalancer{}
	for _, b := range there {
		uid := tagged(b.Tags, tagGateway)
		// two: the answer to the first request was lost
		_, twice := mine[uid]
		if twice || !slices.ContainsFunc(wanted, func(g gateway.Balancer) bool { return string(g.UID) == uid }) {
			surplus = append(surplus, b)
			continue
		}
		mine[uid] = b
	}
	for i := range wanted {
		b := &wanted[i]
		item, outcome, err := w.balance(ctx, b, mine[string(b.UID)])
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("the load balancer of the Gateway %s: %w", b.Name, err))
		}
		p.busy = p.busy || !outcome.Ready && b.Closed == ""
		items = append(items, item)
		for j := range objects.Gateways {
			if g := &objects.Gateways[j]; g.UID == b.UID && b.SetStatus(g, outcome) {
				errs = append(errs, api.SetGatewayStatus(ctx, g))
			}
		}
	}
	for i := range objects.Routes {
		if r := &objects.Routes[i]; gateway.SetRouteStatus(r, wanted) {
			errs = append(errs, api.SetRouteStatus(ctx, r))
		}
	}
	for _, b := range surplus {
		errs = append(errs, w.remove(ctx, b))
	}
	if err := errors.Join(errs...); err != nil {
		// a certificate may still be used by what could not be changed
		return errors.Join(err, p.show(ctx, shown, items))
	}
	for name, c := range w.certificates {
		if !slices.ContainsFunc(wanted, func(b gateway.Balancer) bool {
			return slices.ContainsFunc(slices.Collect(maps.Keys(b.Certificates)), func(n gateway.Name) bool { return n.String() == name })
		}) {
			if err := p.ALB.DeleteCertificate(ctx, c.ID); notFoundIsFine(err) != nil {
				return err
			}
		}
	}
	return p.show(ctx, shown, items)
}

func (p *pass) show(ctx context.Context, before, now []openapi.LoadBalancer) error {
	if len(before)+len(now) == 0 || reflect.DeepEqual(before, now) {
		return nil
	}
	return p.Store.SetLoadBalancers(ctx, p.cluster.ID, now)
}

// gatewayClass installs the Gateway API, once for every start of this service.
func (p *pass) gatewayClass(ctx context.Context, api Kubernetes) error {
	p.mu.Lock()
	done := p.classes[p.cluster.ID]
	p.mu.Unlock()
	if done {
		return nil
	}
	if err := api.InstallGateways(ctx); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.classes[p.cluster.ID] = true
	return nil
}

func (p *pass) balancing(ctx context.Context) (*balancing, error) {
	w := &balancing{pass: p, certificates: map[string]alb.Certificate{}}
	certificates, err := p.ALB.Certificates(ctx, p.gatewayMarker())
	if err != nil {
		return nil, err
	}
	for _, c := range certificates {
		name := tagged(c.Tags, tagSecret)
		if _, twice := w.certificates[name]; twice {
			// the next pass tries again, when nobody uses it any more
			name += " " + c.ID
		}
		w.certificates[name] = c
	}
	w.floating, err = p.OVN.FloatingIPs(ctx, ovn.Filter{"floating_network_id": p.cluster.ExternalNetworkID.String()})
	return w, err
}

func tagged(tags []string, prefix string) string {
	for _, tag := range tags {
		if value, ok := strings.CutPrefix(tag, prefix); ok {
			return value
		}
	}
	return ""
}

// claim takes over what nobody manages, once after this instance became the active one: the administrator of
// ovirt-loadbalancing-provider has released it, for an account that was made again.
func (w *balancing) claim(ctx context.Context, there []alb.LoadBalancer) error {
	w.mu.Lock()
	done := w.claimed[w.cluster.ID]
	w.mu.Unlock()
	if done {
		return nil
	}
	want := w.balancingOperator()
	for _, b := range there {
		if b.Operator == nil || *b.Operator != want {
			if err := w.ALB.ManageLoadBalancer(ctx, b.ID, want); notFoundIsFine(err) != nil {
				return err
			}
			w.log.WithField("load_balancer", b.Name).Info("the load balancer is managed by this service")
		}
	}
	for _, c := range w.certificates {
		if c.Operator == nil || *c.Operator != want {
			if err := w.ALB.ManageCertificate(ctx, c.ID, want); notFoundIsFine(err) != nil {
				return err
			}
			w.log.WithField("certificate", c.Name).Info("the certificate is managed by this service")
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.claimed[w.cluster.ID] = true
	return nil
}

// members are the nodes requests go to: the workers that stay. Without any it is the control plane.
func (p *pass) members(ctx context.Context, seen []kube.Node) (map[string]string, error) {
	rows, err := p.Store.Nodes(ctx, p.cluster.ID)
	if err != nil {
		return nil, err
	}
	workers, others := map[string]string{}, map[string]string{}
	for _, n := range seen {
		switch {
		case n.InternalIP == "":
		case n.ControlPlane:
			others[n.Name] = n.InternalIP
		case !slices.ContainsFunc(rows, func(r store.Node) bool {
			return r.VMID == n.VM && strings.HasPrefix(text(r.LifecycleState), "Terminating")
		}):
			workers[n.Name] = n.InternalIP
		}
	}
	if len(workers) == 0 {
		return others, nil
	}
	return workers, nil
}

// balance makes the load balancer of a Gateway what it should be. An error is for the log; the outcome has it for the users.
func (w *balancing) balance(ctx context.Context, b *gateway.Balancer, there alb.LoadBalancer) (openapi.LoadBalancer, gateway.Outcome, error) {
	var outcome gateway.Outcome
	var status alb.Status
	pools := map[string]string{}
	err := func() (err error) {
		if there.ID == "" {
			if there, err = w.create(ctx, b); err != nil {
				return err
			}
		}
		if outcome.Address, err = w.address(ctx, b, there); err != nil {
			return err
		}
		if err := w.admit(ctx, there); err != nil {
			return err
		}
		if err := w.sync(ctx, b, there.ID, pools); err != nil {
			return err
		}
		status, err = w.ALB.Status(ctx, there.ID)
		return err
	}()
	outcome.Ready, outcome.Message = status.Ready, status.Message
	if err == nil && b.Closed != "" {
		outcome.Ready, outcome.Message = false, b.Closed
	}
	item := describeBalancer(b, pools, status)
	if there.ID != "" {
		item.ID = &there.ID
	}
	if outcome.Address != "" {
		item.Address = &outcome.Address
	}
	switch {
	case err != nil:
		outcome.Ready, outcome.Message = false, describe(err)
		item.Status = openapi.LoadBalancerStatusFAILED
	case b.Closed != "":
		item.Status = openapi.LoadBalancerStatusFAILED
	case outcome.Ready:
		item.Status = openapi.LoadBalancerStatusACTIVE
	default:
		item.Status = openapi.LoadBalancerStatusPENDING
	}
	if outcome.Message != "" {
		item.StatusReason = &outcome.Message
	}
	return item, outcome, err
}

func (w *balancing) create(ctx context.Context, b *gateway.Balancer) (alb.LoadBalancer, error) {
	subnet := w.cluster.SubnetID
	if w.cluster.VipSubnetID != nil {
		subnet = *w.cluster.VipSubnetID
	}
	w.log.WithField("gateway", b.Name).Info("a Gateway gets a load balancer")
	return w.ALB.CreateLoadBalancer(ctx, alb.LoadBalancerCreate{
		Name: w.name(b.Name.Namespace + "-" + b.Name.Name), Description: fmt.Sprintf("The Gateway %s of the cluster %s", b.Name, w.cluster.Name),
		VIPSubnetID: subnet.String(), Tags: []string{w.gatewayMarker(), tagGateway + string(b.UID)}, Operator: w.balancingOperator(),
	})
}

// address gives the load balancer a floating IP, or takes it away, and returns where its users reach it.
func (w *balancing) address(ctx context.Context, b *gateway.Balancer, there alb.LoadBalancer) (string, error) {
	marker := tagGateway + string(b.UID)
	i := slices.IndexFunc(w.floating, func(f ovn.FloatingIP) bool { return f.Description == marker })
	switch {
	case b.Internal && i >= 0:
		return there.VIPAddress, notFoundIsFine(w.OVN.DeleteFloatingIP(ctx, w.floating[i].ID))
	case b.Internal:
		return there.VIPAddress, nil
	case i >= 0 && w.floating[i].PortID == there.VIPPortID:
		return w.floating[i].Address, nil
	case i >= 0:
		return "", waitFor("The floating IP %s does not lead to the load balancer. Associate it with the port %s", w.floating[i].Address, there.VIPPortID)
	}
	f, err := w.OVN.CreateFloatingIP(ctx, ovn.FloatingIPCreate{
		FloatingNetworkID: w.cluster.ExternalNetworkID.String(), PortID: there.VIPPortID, Description: marker,
	})
	return f.Address, err
}

// admit lets the nodes of the load balancer in to the node ports, in a network with port security.
func (w *balancing) admit(ctx context.Context, there alb.LoadBalancer) error {
	if there.MemberGroupID == "" || w.resource(store.ResourceNodesSecurityGroup) == nil {
		return nil
	}
	nodes, err := w.external(store.ResourceNodesSecurityGroup)
	if err != nil {
		return err
	}
	return w.rule(ctx, ovn.SecurityGroupRule{
		SecurityGroupID: nodes, Direction: ovn.Ingress, Protocol: "tcp", PortMin: firstNodePort, PortMax: lastNodePort, RemoteGroupID: there.MemberGroupID,
	})
}

// sync changes what is below a load balancer, in an order that serves every request meanwhile: what others need comes
// first and goes last. It fills in the ids of the pools.
func (w *balancing) sync(ctx context.Context, b *gateway.Balancer, id string, pools map[string]string) error {
	refs := map[gateway.Name]string{}
	for name, c := range b.Certificates {
		ref, err := w.certificate(ctx, name.String(), c)
		if clients.IsRefused(err) {
			// only the listeners with it suffer; a renewal that is refused leaves the one before
			w.log.WithError(err).WithField("secret", name.String()).Warn("the certificate of a Gateway is refused")
			b.Refuse(name, describe(err), ref != "")
		} else if err != nil {
			return err
		}
		refs[name] = ref
	}
	unused, err := w.pools(ctx, b, id, pools)
	if err != nil {
		return err
	}
	closed, err := w.listeners(ctx, b, id, refs)
	if err != nil {
		return err
	}
	if err := w.routes(ctx, b, id, pools); err != nil {
		return err
	}
	for _, l := range closed {
		if err := w.ALB.DeleteListener(ctx, l); notFoundIsFine(err) != nil {
			return err
		}
	}
	for _, p := range unused {
		if err := w.ALB.DeletePool(ctx, p); notFoundIsFine(err) != nil {
			return err
		}
	}
	return nil
}

// certificate uploads what a secret has, if that is new, and returns the id.
func (w *balancing) certificate(ctx context.Context, name string, c gateway.Certificate) (string, error) {
	there, known := w.certificates[name]
	if known && there.Fingerprint == c.Fingerprint {
		return there.ID, nil
	}
	if known {
		err := w.ALB.ReplaceCertificate(ctx, there.ID, c.Content)
		there.Fingerprint = c.Fingerprint
		if err == nil {
			w.certificates[name] = there
		}
		return there.ID, err
	}
	made, err := w.ALB.CreateCertificate(ctx, certificateName(w.name(strings.ReplaceAll(name, "/", "-"))), []string{w.gatewayMarker(), tagSecret + name},
		w.balancingOperator(), c.Content)
	if err == nil {
		w.certificates[name] = made
	}
	return made.ID, err
}

// certificateName is what the service takes: the tag has the whole name.
func certificateName(name string) string { return name[:min(len(name), 255)] }

func (w *balancing) pools(ctx context.Context, b *gateway.Balancer, id string, ids map[string]string) (unused []string, err error) {
	there, err := w.ALB.Pools(ctx, id)
	if err != nil {
		return nil, err
	}
	have := map[string]string{}
	for _, p := range there {
		have[p.Name] = p.ID
	}
	used := map[string]bool{}
	for name, pool := range b.Pools {
		// another health check is another pool
		known := name
		if pool.HealthPort != 0 {
			known += " (nodes with a pod)"
		}
		if have[known] == "" {
			made, err := w.ALB.CreatePool(ctx, alb.PoolCreate{LoadBalancerID: id, Name: known, Monitor: pool.Monitor()})
			if err != nil {
				return nil, err
			}
			have[known] = made.ID
		}
		ids[name], used[have[known]] = have[known], true
		members, err := w.ALB.Members(ctx, ids[name])
		if err != nil {
			return nil, err
		}
		slices.SortFunc(members, func(a, b alb.Member) int { return strings.Compare(a.Name, b.Name) })
		if want := pool.Members(w.nodes); !slices.Equal(members, want) {
			if err := w.ALB.SetMembers(ctx, ids[name], want); err != nil {
				return nil, err
			}
		}
	}
	for _, p := range there {
		if !used[p.ID] {
			unused = append(unused, p.ID)
		}
	}
	return unused, nil
}

func (w *balancing) listeners(ctx context.Context, b *gateway.Balancer, id string, refs map[gateway.Name]string) (closed []string, err error) {
	there, err := w.ALB.Listeners(ctx, id)
	if err != nil {
		return nil, err
	}
	have := map[int32]alb.Listener{}
	for _, l := range there {
		have[l.Port] = l
		if !slices.ContainsFunc(b.Ports, func(p gateway.Port) bool { return p.Number == l.Port }) {
			closed = append(closed, l.ID)
		}
	}
	for _, port := range b.Ports {
		var certificates []string
		for _, name := range port.Certificates {
			certificates = append(certificates, refs[name])
		}
		l, open := have[port.Number]
		if b.Closed != "" && l.Protocol != port.Protocol {
			// nobody knows who may connect to a new one
			continue
		}
		if open && l.Protocol != port.Protocol {
			if err := w.ALB.DeleteListener(ctx, l.ID); notFoundIsFine(err) != nil {
				return nil, err
			}
			open = false
		}
		allowed := b.Allowed
		if b.Closed != "" {
			allowed = l.Allowed
		}
		switch {
		case !open:
			err = w.ALB.CreateListener(ctx, alb.Listener{
				LoadBalancerID: id, Name: fmt.Sprintf("port-%d", port.Number), Protocol: port.Protocol, Port: port.Number, Allowed: allowed,
				Certificates: certificates,
			})
		case !slices.Equal(l.Certificates, certificates) || !slices.Equal(l.Allowed, allowed):
			err = w.ALB.UpdateListener(ctx, l.ID, certificates, allowed)
		}
		if err != nil {
			return nil, err
		}
	}
	return closed, nil
}

func (w *balancing) routes(ctx context.Context, b *gateway.Balancer, id string, pools map[string]string) error {
	want := make([]alb.Route, len(b.Routes))
	for i, r := range b.Routes {
		r.Pools = slices.Clone(r.Pools)
		for j := range r.Pools {
			r.Pools[j].PoolID = pools[r.Pools[j].PoolID]
		}
		want[i] = r
	}
	have, version, err := w.ALB.Routes(ctx, id)
	if err != nil {
		return err
	}
	after, err := json.Marshal(want)
	if err != nil {
		return err
	}
	before, err := json.Marshal(append([]alb.Route{}, have...))
	if err != nil || bytes.Equal(before, after) {
		return err
	}
	return w.ALB.SetRoutes(ctx, id, version, want)
}

// remove deletes a load balancer, its floating IP first: afterwards nobody could tell whose it is, but for its description.
func (w *balancing) remove(ctx context.Context, b alb.LoadBalancer) error {
	for _, f := range w.floating {
		if f.PortID == b.VIPPortID && strings.HasPrefix(f.Description, tagGateway) {
			if err := w.OVN.DeleteFloatingIP(ctx, f.ID); notFoundIsFine(err) != nil {
				return err
			}
		}
	}
	w.log.WithField("load_balancer", b.Name).Info("the load balancer of a Gateway is deleted")
	return notFoundIsFine(w.ALB.DeleteLoadBalancer(ctx, b.ID))
}

// deleteApplicationLoadBalancers deletes all of a cluster.
func (p *pass) deleteApplicationLoadBalancers(ctx context.Context) (string, error) {
	if p.ALB == nil {
		shown, err := p.Store.LoadBalancers(ctx, p.cluster.ID)
		if err == nil && slices.ContainsFunc(shown, func(b openapi.LoadBalancer) bool { return b.ID != nil }) {
			err = waitFor("[ALB] url is not set, and the cluster has application load balancers")
		}
		return "", err
	}
	there, err := p.ALB.LoadBalancers(ctx, p.gatewayMarker())
	if err != nil {
		return "", err
	}
	w, err := p.balancing(ctx)
	if err != nil {
		return "", err
	}
	left := ""
	for _, b := range there {
		left = "the load balancer " + b.Name
		if err := w.remove(ctx, b); err != nil {
			return "", err
		}
	}
	if left != "" {
		return left, nil
	}
	for _, c := range w.certificates {
		left = "the certificate " + c.Name
		if err := p.ALB.DeleteCertificate(ctx, c.ID); notFoundIsFine(err) != nil {
			return "", err
		}
	}
	return left, nil
}

func node(m alb.MemberStatus) openapi.LoadBalancerNode {
	text := m.Message
	switch {
	case text != "":
	case m.State == alb.Draining:
		text = "gets no new requests"
	case m.State == alb.Unknown:
		text = "not checked yet"
	}
	return openapi.LoadBalancerNode{Name: m.Name, Healthy: m.State == alb.Healthy, Message: optional(text)}
}

// describeBalancer is a load balancer for the users.
func describeBalancer(b *gateway.Balancer, pools map[string]string, status alb.Status) openapi.LoadBalancer {
	item := openapi.LoadBalancer{
		Namespace: b.Name.Namespace, Name: b.Name.Name, Internal: b.Internal, Listeners: []openapi.LoadBalancerListener{},
		Routes: []openapi.LoadBalancerRoute{}, Rules: []openapi.LoadBalancerRule{}, Services: []openapi.LoadBalancerService{},
	}
	if b.Closed == "" {
		item.AllowedCidrs = new(append([]string{}, b.Allowed...))
	}
	for _, l := range b.Listeners {
		shown := openapi.LoadBalancerListener{
			Name: l.Name, Protocol: string(l.Protocol), Port: l.Port, Hostname: optional(l.Hostname), Routes: l.Routes,
			Problem: problem(l.Refused, l.Unresolved), Certificates: []openapi.LoadBalancerCertificate{},
		}
		for _, name := range l.Certificates {
			c := b.Certificates[name]
			shown.Certificates = append(shown.Certificates, openapi.LoadBalancerCertificate{
				Name: name.Name, Hostnames: append([]string{}, c.Hostnames...), NotAfter: c.NotAfter,
			})
		}
		item.Listeners = append(item.Listeners, shown)
	}
	for _, a := range b.Attached {
		item.Routes = append(item.Routes, openapi.LoadBalancerRoute{
			Namespace: a.Name.Namespace, Name: a.Name.Name, Hostnames: append([]string{}, a.Hostnames...), Problem: problem(a.Refused, a.Unresolved),
		})
	}
	for _, r := range b.Routes {
		item.Rules = append(item.Rules, rule(r))
	}
	nodes := map[string][]openapi.LoadBalancerNode{}
	for _, p := range status.Pools {
		for _, m := range p.Members {
			nodes[p.PoolID] = append(nodes[p.PoolID], node(m))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(b.Pools)) {
		item.Services = append(item.Services, openapi.LoadBalancerService{Name: name, Nodes: append([]openapi.LoadBalancerNode{}, nodes[pools[name]]...)})
	}
	return item
}

func rule(r alb.Route) openapi.LoadBalancerRule {
	shown := openapi.LoadBalancerRule{
		Route: strings.Join(strings.SplitN(r.Name, "/", 3)[:2], "/"), Ports: r.Ports, Path: r.Match.Path.Value,
		PathExact: r.Match.Path.Type == alb.PathExact, Method: optional(r.Match.Method), Services: []openapi.LoadBalancerTarget{},
	}
	if len(r.Match.Hostnames) > 0 {
		shown.Hostname = &r.Match.Hostnames[0]
	}
	for _, p := range r.Pools {
		shown.Services = append(shown.Services, openapi.LoadBalancerTarget{Service: p.PoolID, Weight: p.Weight})
	}
	if r.Redirect != nil {
		shown.Redirect = new(target(r.Redirect))
	}
	if r.Respond != nil {
		shown.Respond = new(int32(r.Respond.Status)) // #nosec G115 -- an HTTP status
	}
	return shown
}

// target is where a redirect leads to; what stays as in the request is in braces.
func target(r *alb.Redirect) string {
	or := func(value, other string) string {
		if value == "" {
			return other
		}
		return value
	}
	address := or(r.Scheme, "{scheme}") + "://" + or(r.Hostname, "{host}")
	if r.Port != 0 {
		address += fmt.Sprintf(":%d", r.Port)
	}
	if r.PathPrefix != "" {
		return address + strings.TrimRight(r.PathPrefix, "/") + "/{rest}"
	}
	return address + or(r.Path, "{path}")
}

func problem(all ...*gateway.Problem) *string {
	for _, p := range all {
		if p != nil {
			return &p.Message
		}
	}
	return nil
}

func optional(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}
