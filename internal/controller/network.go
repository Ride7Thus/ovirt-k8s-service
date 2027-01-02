package controller

import (
	"context"
	"fmt"
	"slices"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/pki"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const apiPort = 6443

func (p *pass) certificates(ctx context.Context) error {
	authorities, err := pki.Ensure(ctx, p.Store, p.cluster.ID)
	if err != nil {
		return err
	}
	certificate := authorities.CACertificate()
	p.cluster.CACertificate = &certificate
	return p.Store.SetClusterFacts(ctx, p.cluster, "ca_certificate")
}

// securityGroups are only for a network with port security. There a port without groups of its own
// would be in the default one: nobody could reach the API, and all clusters could reach each other.
func (p *pass) securityGroups(ctx context.Context) error {
	secured, err := p.secured(ctx)
	if err != nil {
		return err
	}
	if !secured {
		return errSkip
	}
	nodes, err := p.securityGroup(ctx, store.ResourceNodesSecurityGroup, "nodes")
	if err != nil {
		return err
	}
	controlPlane, err := p.securityGroup(ctx, store.ResourceControlPlaneSecurityGroup, "control-plane")
	if err != nil {
		return err
	}
	// kubelet, etcd, VXLAN: everything between the nodes
	if err := p.rule(ctx, ovn.SecurityGroupRule{SecurityGroupID: nodes, Direction: ovn.Ingress, RemoteGroupID: nodes}); err != nil {
		return err
	}
	// from anywhere: the load balancer keeps the address of the client
	return p.rule(ctx, ovn.SecurityGroupRule{
		SecurityGroupID: controlPlane, Direction: ovn.Ingress, Protocol: "tcp", PortMin: apiPort, PortMax: apiPort,
	})
}

func (p *pass) secured(ctx context.Context) (bool, error) {
	subnet, err := p.OVN.Subnet(ctx, p.cluster.SubnetID.String())
	if err != nil {
		return false, err
	}
	network, err := p.OVN.Network(ctx, subnet.NetworkID)
	return network.PortSecurity, err
}

func (p *pass) securityGroup(ctx context.Context, kind, what string) (string, error) {
	name := p.name(what)
	return p.ensure(ctx, object{
		kind: kind, name: name, step: openapi.ClusterStepNameSecurityGroups,
		find: func(ctx context.Context) (string, error) {
			groups, err := p.OVN.SecurityGroups(ctx, ovn.Filter{"name": name})
			for _, g := range groups {
				if g.Description == p.marker() {
					return g.ID, nil
				}
			}
			return "", err
		},
		create: func(ctx context.Context) (string, error) {
			g, err := p.OVN.CreateSecurityGroup(ctx, ovn.SecurityGroupCreate{Name: name, Description: p.marker()})
			return g.ID, err
		},
	})
}

// rule adds a rule its group does not have.
func (p *pass) rule(ctx context.Context, want ovn.SecurityGroupRule) error {
	groups, err := p.OVN.SecurityGroups(ctx, ovn.Filter{"id": want.SecurityGroupID})
	if err != nil {
		return err
	}
	for _, g := range groups {
		if g.ID == want.SecurityGroupID && slices.ContainsFunc(g.Rules, func(r ovn.SecurityGroupRule) bool {
			return r.Direction == want.Direction && r.Protocol == want.Protocol && r.RemoteGroupID == want.RemoteGroupID &&
				r.PortMin == want.PortMin && r.PortMax == want.PortMax
		}) {
			return nil
		}
	}
	_, err = p.OVN.CreateSecurityGroupRule(ctx, want)
	return err
}

func (p *pass) loadBalancer(ctx context.Context) error {
	name, subnet := p.name("api"), p.cluster.SubnetID
	if p.cluster.VipSubnetID != nil {
		subnet = *p.cluster.VipSubnetID
	}
	id, err := p.ensure(ctx, object{
		kind: store.ResourceLoadBalancer, name: name, step: openapi.ClusterStepNameLoadBalancer,
		find: func(ctx context.Context) (string, error) {
			balancers, err := p.OVN.LoadBalancers(ctx, ovn.Filter{"tags": p.marker()})
			if err != nil || len(balancers) == 0 {
				return "", err
			}
			return balancers[0].ID, nil
		},
		create: func(ctx context.Context) (string, error) {
			b, err := p.OVN.CreateLoadBalancer(ctx, ovn.LoadBalancerCreate{
				Name: name, Tags: []string{p.marker()}, VIPSubnetID: subnet.String(),
				Listeners: []ovn.ListenerCreate{{
					Name: name, Protocol: ovn.ProtocolTCP, ProtocolPort: apiPort,
					DefaultPool: &ovn.PoolCreate{
						Name: name, Protocol: ovn.ProtocolTCP, Algorithm: ovn.SourceIPPort,
						HealthMonitor: &ovn.HealthMonitorCreate{
							Type: ovn.ProtocolTCP, Delay: 5, Timeout: 3, MaxRetries: 2, MaxRetriesDown: 3,
						},
					},
				}},
			})
			return b.ID, err
		},
	})
	if err != nil {
		return err
	}
	balancer, err := p.OVN.LoadBalancer(ctx, id)
	if err != nil {
		return err
	}
	if len(balancer.Pools) != 1 || balancer.VIPAddress == "" {
		return waitFor("The load balancer %s has no address or pool yet", name)
	}
	p.cluster.VIPAddress = &balancer.VIPAddress
	if err := p.Store.SetClusterFacts(ctx, p.cluster, "vip_address"); err != nil {
		return err
	}
	return p.nameAPI(ctx, subnet, balancer.VIPPortID)
}

func (p *pass) floatingIP(ctx context.Context) error {
	balancer, err := p.external(store.ResourceLoadBalancer)
	if err != nil {
		return err
	}
	external := p.cluster.ExternalNetworkID.String()
	mine := func(ctx context.Context) (*ovn.FloatingIP, error) {
		addresses, err := p.OVN.FloatingIPs(ctx, ovn.Filter{"floating_network_id": external})
		for i := range addresses {
			if addresses[i].Description == p.marker() {
				return &addresses[i], nil
			}
		}
		return nil, err
	}
	_, err = p.ensure(ctx, object{
		kind: store.ResourceFloatingIP, name: p.name("api"), step: openapi.ClusterStepNameFloatingIP,
		find: func(ctx context.Context) (string, error) {
			address, err := mine(ctx)
			if address == nil {
				return "", err
			}
			return address.ID, nil
		},
		create: func(ctx context.Context) (string, error) {
			b, err := p.OVN.LoadBalancer(ctx, balancer)
			if err != nil {
				return "", err
			}
			f, err := p.OVN.CreateFloatingIP(ctx, ovn.FloatingIPCreate{
				FloatingNetworkID: external, PortID: b.VIPPortID, Description: p.marker(),
			})
			return f.ID, err
		},
	})
	if err != nil {
		return err
	}
	address, err := mine(ctx)
	if err != nil {
		return err
	}
	if address == nil {
		return &finalError{"The floating IP of the API was deleted"}
	}
	endpoint := fmt.Sprintf("https://%s:%d", address.Address, apiPort)
	p.cluster.Endpoint = &endpoint
	return p.Store.SetClusterFacts(ctx, p.cluster, "endpoint")
}
