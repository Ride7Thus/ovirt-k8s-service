package neighbours

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/api/openapi"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/ovn"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/store"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/validation"
)

func invalid(field, format string, args ...any) error {
	return validation.Errors{openapi.FieldError{Field: field, Message: fmt.Sprintf(format, args...)}}
}

// missing makes a "not found" the error of a field.
func missing(err error, field string) error {
	if clients.IsNotFound(err) {
		return invalid(field, "does not exist")
	}
	return err
}

// CheckTemplate tells whether VMs can be made from a template: validation.Errors when not.
func (n *Neighbours) CheckTemplate(ctx context.Context, id uuid.UUID) error {
	template, err := n.Engine.Template(ctx, id.String())
	if err != nil {
		return missing(err, "template_id")
	}
	if template.Status != "ok" {
		return invalid("template_id", "the template is not ready: its status is %s", template.Status)
	}
	return nil
}

// CheckDisk looks whether a VM made from a template can have a disk of that size: validation.Errors
// for the field when not. A disk only grows.
func (n *Neighbours) CheckDisk(ctx context.Context, field string, template uuid.UUID, gigabytes int32) error {
	const gibibyte = 1 << 30
	disks, err := n.Engine.TemplateDisks(ctx, template.String())
	if err != nil {
		return err
	}
	if least := (disks.Largest + gibibyte - 1) / gibibyte; int64(gigabytes) < least {
		return invalid(field, "must be at least %d: the disk of the image is that large", least)
	}
	return nil
}

// MachineFields are the fields of a request with the size of VMs and their number.
type MachineFields struct{ CPU, Memory, Number string }

// CheckRoom looks whether a group can have that many VMs of a size: validation.Errors when not.
// ovirt-autoscaling would only make fewer, and tell nobody why.
func (n *Neighbours) CheckRoom(ctx context.Context, fields MachineFields, cpu, gigabytes, number int32) error {
	const source = "the cluster configuration profile of ovirt-autoscaling allows no more"
	profile, err := n.Autoscaling.ClusterProfile(ctx, n.cfg.Autoscaling.Profile)
	if err != nil {
		return err
	}
	switch room := profile.Room(cpu, gigabytes); {
	case room >= number:
		return nil
	case int(cpu) > profile.CPUMax:
		return invalid(fields.CPU, "must be at most %d: %s", profile.CPUMax, source)
	case int(gigabytes) > profile.RAMMax:
		return invalid(fields.Memory, "must be at most %d: %s", profile.RAMMax, source)
	default:
		return invalid(fields.Number, "must be at most %d: %s, %d vCPUs and %d GiB for a group", room, source, profile.CPUMax, profile.RAMMax)
	}
}

// CheckCluster looks whether the API of a cluster would be reachable in the networks it names:
// validation.Errors when not. What is wrong here would only show after minutes, as a timeout.
func (n *Neighbours) CheckCluster(ctx context.Context, c *store.Cluster) error {
	const (
		subnetField, vipField = "network.subnet_id", "network.vip_subnet_id"
		externalField         = "network.external_network_id"
	)
	subnet, err := n.OVN.Subnet(ctx, c.SubnetID.String())
	if err != nil {
		return missing(err, subnetField)
	}
	network, err := n.OVN.Network(ctx, subnet.NetworkID)
	if err != nil {
		return err
	}
	if network.Physical != "" {
		return invalid(subnetField, "is in a physical network: the hosts cannot lead its VMs to this service")
	}
	if network.ServiceProxy == nil {
		return invalid(subnetField, "ovirt-provider-ovn is too old: it has no service proxy for networks")
	}
	profile, err := n.Engine.VnicProfile(ctx, c.VnicProfileID.String())
	if err != nil {
		return missing(err, "network.vnic_profile_id")
	}
	// the name is all the two services have in common
	if profile.NetworkName != network.Name {
		return invalid("network.vnic_profile_id", "is of the network %s, and the subnet is of the network %s", profile.NetworkName, network.Name)
	}

	external, err := n.OVN.Network(ctx, c.ExternalNetworkID.String())
	if err != nil {
		return missing(err, externalField)
	}
	if external.Physical == "" {
		return invalid(externalField, "has no physical network: nobody could reach a floating IP of it")
	}
	routers, err := n.routers(ctx, subnet)
	if err != nil {
		return err
	}
	if len(routers) == 0 {
		return invalid(subnetField, "has no router")
	}
	router := ""
	for _, r := range routers {
		if r.ExternalGateway != nil && r.ExternalGateway.NetworkID == external.ID {
			router = r.ID
		}
	}
	if router == "" {
		return invalid(externalField, "the router of the subnet of the nodes has no gateway in this network")
	}

	subnets := map[string]ovn.Subnet{"the subnet of the nodes": subnet}
	if c.VipSubnetID != nil && *c.VipSubnetID != c.SubnetID {
		vip, err := n.OVN.Subnet(ctx, c.VipSubnetID.String())
		if err != nil {
			return missing(err, vipField)
		}
		others, err := n.routers(ctx, vip)
		if err != nil {
			return err
		}
		same := false
		for _, r := range others {
			same = same || r.ID == router
		}
		if !same {
			return invalid(vipField, "is not behind the router of the subnet of the nodes")
		}
		subnets["the subnet of the load balancer"] = vip
	}
	return overlaps(c, subnets)
}

// CheckNodeGroup looks whether the nodes of a group with a vNIC profile of its own would be in the
// network of the cluster: validation.Errors when not.
func (n *Neighbours) CheckNodeGroup(ctx context.Context, c *store.Cluster, g *store.NodeGroup) error {
	if g.VnicProfileID == nil || *g.VnicProfileID == c.VnicProfileID {
		return nil
	}
	own, err := n.Engine.VnicProfile(ctx, g.VnicProfileID.String())
	if err != nil {
		return missing(err, "vnic_profile_id")
	}
	cluster, err := n.Engine.VnicProfile(ctx, c.VnicProfileID.String())
	if err != nil {
		return err
	}
	// as in CheckCluster: every data center has an id of its own for the same network
	if own.NetworkName != cluster.NetworkName {
		return invalid("vnic_profile_id", "is of the network %s, and the cluster is in the network %s", own.NetworkName, cluster.NetworkName)
	}
	return nil
}

func overlaps(c *store.Cluster, subnets map[string]ovn.Subnet) error {
	var errs validation.Errors
	for _, own := range []struct{ field, cidr string }{{"network.pod_cidr", c.PodCIDR}, {"network.service_cidr", c.ServiceCIDR}} {
		prefix, err := netip.ParsePrefix(own.cidr)
		if err != nil {
			return err
		}
		for name, subnet := range subnets {
			other, err := netip.ParsePrefix(subnet.CIDR)
			if err != nil {
				return fmt.Errorf("the CIDR of the subnet %s: %w", subnet.ID, err)
			}
			if prefix.Overlaps(other) {
				errs = append(errs, openapi.FieldError{Field: own.field, Message: "must not overlap " + name + ", " + subnet.CIDR})
			}
		}
	}
	if len(errs) > 0 {
		return errs
	}
	return nil
}

// routers returns the routers with an interface in a subnet.
func (n *Neighbours) routers(ctx context.Context, subnet ovn.Subnet) ([]ovn.Router, error) {
	ports, err := n.OVN.Ports(ctx, ovn.Filter{"network_id": subnet.NetworkID, "device_owner": ovn.RouterInterface})
	if err != nil {
		return nil, err
	}
	var routers []ovn.Router
	for _, p := range ports {
		for _, ip := range p.FixedIPs {
			if ip.SubnetID != subnet.ID {
				continue
			}
			router, err := n.OVN.Router(ctx, p.DeviceID)
			if err != nil {
				return nil, err
			}
			routers = append(routers, router)
		}
	}
	return routers, nil
}
