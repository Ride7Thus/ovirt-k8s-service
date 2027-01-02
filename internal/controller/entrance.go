package controller

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/link"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
)

const (
	proxyHint = "The host of the VM must run ovirt-ovn-metadata-agent with [SERVICE_PROXY] target set to this service"
	notAsked  = "it has not asked for its configuration. " + proxyHint
)

// silent tells why the API of a cluster does not answer: none of its control plane VMs has to be down for that.
func silent(err error) string {
	if errors.Is(err, link.ErrNone) {
		return "No control plane VM of the cluster is connected to this service, which reaches the API only through them. " + proxyHint
	}
	return "The API of the cluster does not answer"
}

// entrance is where the VMs of a cluster reach this service: an address in their own network, which
// the host of the VM passes on. No router and no security group is on the way.
type entrance struct {
	ip   netip.Addr
	port int
}

// address is host:port for a program that is told the name by itself.
func (e entrance) address() string { return net.JoinHostPort(e.ip.String(), strconv.Itoa(e.port)) }

// url has the name in the certificate of the service.
func (e entrance) url() string { return "https://" + net.JoinHostPort(link.Name, strconv.Itoa(e.port)) }

// enter returns the entrance in the network of the cluster, which all its node groups are in, and opens
// it: whoever may change the network may also have closed it.
func (p *pass) enter(ctx context.Context) (entrance, error) {
	if p.entrance != nil {
		return *p.entrance, nil
	}
	subnet, err := p.OVN.Subnet(ctx, p.cluster.SubnetID.String())
	if err != nil {
		return entrance{}, err
	}
	network, err := p.OVN.Network(ctx, subnet.NetworkID)
	if err != nil {
		return entrance{}, err
	}
	switch {
	case network.ServiceProxy == nil:
		return entrance{}, waitFor("ovirt-provider-ovn is too old: it has no service proxy for the network %s", network.Name)
	case network.Physical != "":
		return entrance{}, waitFor("The network %s is a physical one: the hosts cannot lead its VMs to this service", network.Name)
	case !*network.ServiceProxy:
		if network, err = p.OVN.EnableServiceProxy(ctx, network); err != nil {
			return entrance{}, err
		}
		p.log.WithField("network", network.Name).Info("the service proxy of the network is on")
		if p.cluster.Status != openapi.ClusterStatusCREATING {
			if err := p.Store.AddEvent(ctx, store.Event{
				ClusterID: p.cluster.ID, Type: openapi.EventTypeWarning, Reason: "ServiceProxyEnabled",
				Message: "The service proxy of the network " + network.Name + " was off: the cluster could not reach the service. It is on again",
			}); err != nil {
				return entrance{}, err
			}
		}
	}
	ip, err := netip.ParseAddr(network.ServiceIP)
	if err != nil || network.ServicePort == 0 {
		return entrance{}, waitFor("The network %s has no address for the service proxy yet: it needs a subnet with IPv4", network.Name)
	}
	p.entrance = &entrance{ip, network.ServicePort}
	return *p.entrance, nil
}
