package ovn

// Ref names another object.
type Ref struct {
	ID string `json:"id"`
}

// LoadBalancer is an Octavia load balancer.
type LoadBalancer struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Tags            []string `json:"tags"`
	OperatingStatus string   `json:"operating_status"`
	VIPAddress      string   `json:"vip_address"`
	VIPSubnetID     string   `json:"vip_subnet_id"`
	VIPPortID       string   `json:"vip_port_id"`
	Listeners       []Ref    `json:"listeners"`
	Pools           []Ref    `json:"pools"`
}

// LoadBalancerCreate is a load balancer with everything below it.
type LoadBalancerCreate struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Tags        []string         `json:"tags,omitempty"`
	VIPSubnetID string           `json:"vip_subnet_id"`
	VIPAddress  string           `json:"vip_address,omitempty"`
	Listeners   []ListenerCreate `json:"listeners,omitempty"`
}

// ListenerCreate is a port of a new load balancer.
type ListenerCreate struct {
	Name         string      `json:"name"`
	Protocol     string      `json:"protocol"`
	ProtocolPort int         `json:"protocol_port"`
	DefaultPool  *PoolCreate `json:"default_pool,omitempty"`
}

// PoolCreate is the pool of a new listener.
type PoolCreate struct {
	Name          string               `json:"name"`
	Protocol      string               `json:"protocol"`
	Algorithm     string               `json:"lb_algorithm"`
	HealthMonitor *HealthMonitorCreate `json:"healthmonitor,omitempty"`
}

// HealthMonitorCreate is the health check of a new pool, times in seconds.
type HealthMonitorCreate struct {
	Type           string `json:"type"`
	Delay          int    `json:"delay"`
	Timeout        int    `json:"timeout"`
	MaxRetries     int    `json:"max_retries"`
	MaxRetriesDown int    `json:"max_retries_down,omitempty"`
}

const (
	// ProtocolTCP is for listeners, pools and health monitors.
	ProtocolTCP = "TCP"
	// SourceIPPort is the only algorithm the provider has.
	SourceIPPort = "SOURCE_IP_PORT"
	// RouterInterface is the device_owner of the port a router has in a subnet.
	RouterInterface = "network:router_interface"
	// VMInterface is the one of the port of a VM: the engine makes it.
	VMInterface = "oVirt"
)

// Network is a logical switch.
type Network struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// PortSecurity: the ports have security groups, the default one when they are given none.
	// Without it everything is let through, and security groups are refused.
	PortSecurity bool `json:"port_security_enabled"`
	// Physical is "" for a network of its own. The floating IPs of such a network do not answer.
	Physical string `json:"provider:physical_network"`
	// ServiceProxy: the hosts pass connections to ServiceIP and ServicePort on to this service. nil: the
	// provider is too old for it
	ServiceProxy *bool `json:"ovn_service_proxy_enabled"`
	// ServiceIP is "" without an IPv4 subnet, and while ServiceProxy is off
	ServiceIP   string `json:"ovn_service_proxy_ip"`
	ServicePort int    `json:"ovn_service_proxy_port"`
	// Domain has the names of the ports in the DNS of OVN, with a period at the end; "": it has none. nil: the
	// provider does not serve them
	Domain *string `json:"dns_domain"`
}

// Subnet is a subnet of a network.
type Subnet struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	NetworkID string `json:"network_id"`
	CIDR      string `json:"cidr"`
	GatewayIP string `json:"gateway_ip"`
}

// Port is a port of a network.
type Port struct {
	ID          string `json:"id"`
	NetworkID   string `json:"network_id"`
	DeviceID    string `json:"device_id"`
	DeviceOwner string `json:"device_owner"`
	// Name is the one in the DNS of OVN; nil as Network.Domain
	Name *string `json:"dns_name"`
	// Status is DOWN while no running VM has it
	Status         string   `json:"status"`
	SecurityGroups []string `json:"security_groups"`
	FixedIPs       []struct {
		SubnetID  string `json:"subnet_id"`
		IPAddress string `json:"ip_address"`
	} `json:"fixed_ips"`
}

// Router is a router; without an external gateway there is no way out.
type Router struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ExternalGateway *struct {
		NetworkID  string `json:"network_id"`
		EnableSNAT bool   `json:"enable_snat"`
	} `json:"external_gateway_info"`
}

// FloatingIP is an address of an external network that leads to a port.
type FloatingIP struct {
	ID                string `json:"id"`
	Description       string `json:"description"`
	FloatingNetworkID string `json:"floating_network_id"`
	Address           string `json:"floating_ip_address"`
	// PortID is "" while the address leads nowhere.
	PortID string `json:"port_id"`
}

// FloatingIPCreate is a new floating IP. There are no tags: the description, up to 64 characters,
// tells whose it is.
type FloatingIPCreate struct {
	FloatingNetworkID string `json:"floating_network_id"`
	PortID            string `json:"port_id,omitempty"`
	Description       string `json:"description,omitempty"`
}

// SecurityGroup is a set of rules for the ports in it. A new one lets everything out and nothing
// in.
type SecurityGroup struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	Description string              `json:"description"`
	Rules       []SecurityGroupRule `json:"security_group_rules"`
}

// SecurityGroupCreate is a new security group. The names are not unique, and there are no tags.
type SecurityGroupCreate struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// SecurityGroupRule lets traffic through. A field that is not set does not narrow it.
type SecurityGroupRule struct {
	ID              string `json:"id,omitempty"`
	SecurityGroupID string `json:"security_group_id"`
	// Direction is Ingress or "egress"
	Direction string `json:"direction"`
	// EtherType is "IPv4" or "IPv6"; "" of a new rule: IPv4
	EtherType string `json:"ethertype,omitempty"`
	// Protocol is "tcp", "udp" or "icmp"
	Protocol string `json:"protocol,omitempty"`
	PortMin  int    `json:"port_range_min,omitempty"`
	PortMax  int    `json:"port_range_max,omitempty"`
	// RemoteGroupID: the traffic of the ports in this group
	RemoteGroupID string `json:"remote_group_id,omitempty"`
}

// Ingress is the direction to the port.
const Ingress = "ingress"
