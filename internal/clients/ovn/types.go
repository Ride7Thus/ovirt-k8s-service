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
)

// Network is a logical switch.
type Network struct {
	ID   string `json:"id"`
	Name string `json:"name"`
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
	FixedIPs    []struct {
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
