package controller

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

// The names of the nodes and of the API in the DNS of OVN are for the other VMs of the network. No cluster
// needs them: where there is no such DNS, everything else is the same.

// networkOf reads the network of a subnet.
func (p *pass) networkOf(ctx context.Context, subnet uuid.UUID) (ovn.Network, error) {
	s, err := p.OVN.Subnet(ctx, subnet.String())
	if err != nil {
		return ovn.Network{}, err
	}
	return p.OVN.Network(ctx, s.NetworkID)
}

// domain returns the domain of a network without the last period. One without a domain gets the one of the
// settings; "": its VMs have no names.
func (p *pass) domain(ctx context.Context, subnet uuid.UUID) (string, error) {
	network, err := p.networkOf(ctx, subnet)
	if err != nil || network.Domain == nil {
		return "", err
	}
	if *network.Domain == "" && p.Settings.Domain != "" {
		network, err = p.OVN.SetDomain(ctx, network, p.Settings.Domain+".")
		if err != nil || network.Domain == nil {
			return "", err
		}
		p.log.WithField("network", network.Name).WithField("domain", *network.Domain).Info("the VMs of the network have names")
	}
	return strings.TrimSuffix(*network.Domain, "."), nil
}

// nameAPI gives the load balancer its name. This is before the first node: the certificate of the API has it.
func (p *pass) nameAPI(ctx context.Context, subnet uuid.UUID, port string) error {
	if subnet != p.cluster.SubnetID {
		// the nodes are in another network
		if _, err := p.domain(ctx, p.cluster.SubnetID); err != nil && !clients.IsRefused(err) {
			return err
		}
	}
	domain, err := p.domain(ctx, subnet)
	if err == nil && domain != "" {
		err = p.OVN.NamePort(ctx, port, p.cluster.Name+"-api")
	}
	if clients.IsRefused(err) {
		p.log.WithError(err).Warn("the cluster gets no names in the DNS of OVN")
		domain, err = "", nil
	}
	if err != nil {
		return err
	}
	p.cluster.InternalEndpoint = nil
	if domain != "" {
		endpoint := fmt.Sprintf("https://%s-api.%s:%d", p.cluster.Name, domain, apiPort)
		p.cluster.InternalEndpoint = &endpoint
	}
	return p.Store.SetClusterFacts(ctx, p.cluster, "internal_endpoint")
}

// nameNodes gives the ports of the nodes the names of the nodes: the engine tells OVN only the name of the NIC.
func (p *pass) nameNodes(ctx context.Context) error {
	network, err := p.networkOf(ctx, p.cluster.SubnetID)
	if err != nil || network.Domain == nil || *network.Domain == "" {
		return err
	}
	p.domains = []string{strings.TrimSuffix(*network.Domain, ".")}
	ports, err := p.ports(ctx)
	if err != nil {
		return err
	}
	ports = slices.DeleteFunc(ports, func(port ovn.Port) bool { return port.Name == nil || *port.Name != "" })
	if len(ports) == 0 {
		return nil
	}
	nics, err := p.Engine.NICs(ctx, p.cluster.Name+"-")
	if err != nil {
		return err
	}
	nodes, err := p.Store.Nodes(ctx, p.cluster.ID)
	if err != nil {
		return err
	}
	for _, port := range ports {
		i := slices.IndexFunc(nodes, func(n store.Node) bool { return n.VMID.String() == nics[port.DeviceID] })
		if i < 0 {
			continue
		}
		err := p.OVN.NamePort(ctx, port.ID, nodes[i].Name)
		if clients.IsRefused(err) {
			if p.ages.of(uuid.NewSHA1(p.cluster.ID, []byte("names")), p.now()) == 0 {
				p.log.WithError(err).WithField("node", nodes[i].Name).Warn("the nodes get no names in the DNS of OVN")
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("the name of the node %s in the DNS of OVN: %w", nodes[i].Name, err)
		}
	}
	return nil
}

// answerNames lets the pods find the names of OVN, see kube.Cluster.SetNames.
func (p *pass) answerNames(ctx context.Context, api Kubernetes) error {
	domains := p.domains
	if p.cluster.InternalEndpoint != nil {
		endpoint, err := url.Parse(*p.cluster.InternalEndpoint)
		if err != nil {
			return err
		}
		// the load balancer may be in another network
		if _, domain, _ := strings.Cut(endpoint.Hostname(), "."); domain != "" && !slices.Contains(domains, domain) {
			domains = append(domains, domain)
		}
	}
	if len(domains) == 0 {
		// it may only be unknown now: what CoreDNS has does no harm
		return nil
	}
	changed, err := api.SetNames(ctx, domains)
	if changed {
		p.log.WithField("domains", domains).Info("CoreDNS knows the domains of OVN")
	}
	return err
}

// ports are those of the VMs with the security groups of the cluster.
func (p *pass) ports(ctx context.Context) ([]ovn.Port, error) {
	groups := map[string]bool{}
	for _, kind := range []string{store.ResourceNodesSecurityGroup, store.ResourceControlPlaneSecurityGroup} {
		if r := p.resource(kind); r != nil && r.ExternalID != nil {
			groups[*r.ExternalID] = true
		}
	}
	if len(groups) == 0 {
		return nil, nil
	}
	ports, err := p.OVN.Ports(ctx, ovn.Filter{"device_owner": ovn.VMInterface})
	return slices.DeleteFunc(ports, func(port ovn.Port) bool {
		return !slices.ContainsFunc(port.SecurityGroups, func(g string) bool { return groups[g] })
	}), err
}
