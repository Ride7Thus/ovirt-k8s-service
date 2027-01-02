package fake

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/contracts"
)

const (
	tenant    = "00000000-0000-0000-0000-000000000001"
	timestamp = "2026-01-01T00:00:00Z"
)

// OVN is ovirt-provider-ovn.
type OVN struct {
	server
	tokens map[string]bool

	networks, subnets, ports, routers, floatingIPs collection
	// strands: the ports of virtual machines that are gone stay
	strands bool
	// names: it serves the DNS of OVN, and refuses what is for it when refusesNames is set
	names, refusesNames                             bool
	loadBalancers, listeners, pools, healthMonitors collection
	securityGroups                                  collection
}

// collection keeps objects in the order of their creation, as they are answered.
type collection struct{ items []object }

func (c *collection) add(o object) object { c.items = append(c.items, o); return o }

func (c *collection) get(id any) object {
	for _, o := range c.items {
		if o["id"] == id {
			return o
		}
	}
	return nil
}

func (c *collection) remove(id any) {
	c.items = slices.DeleteFunc(c.items, func(o object) bool { return o["id"] == id })
}

// NewOVN starts a provider without networks.
func NewOVN(t testing.TB) *OVN {
	o := &OVN{tokens: map[string]bool{}}
	o.errorBody = func(operation string, status int, message string) any {
		fault := object{"message": message, "code": status, "title": http.StatusText(status)}
		body := object{"error": fault}
		if strings.Contains(operation, "LoadBalancer") || strings.Contains(operation, "Provider") {
			body["faultcode"], body["faultstring"], body["debuginfo"] = "Client", message, nil
		}
		return body
	}
	list := func(name string, c *collection) handler {
		return func(r *request) (int, any) { return http.StatusOK, object{name: c.filter(r)} }
	}
	show := func(name, param string, c *collection) handler {
		return func(r *request) (int, any) {
			if item := c.get(r.PathValue(param)); item != nil {
				return http.StatusOK, object{name: item}
			}
			return fail(http.StatusNotFound, "%s %s does not exist", name, r.PathValue(param))
		}
	}
	o.start(t, "provider-ovn",
		api{prefix: "/identity/v2.0", contract: contracts.Identity, signedIn: anybody,
			handlers: map[string]handler{"createToken": o.signIn}},
		api{prefix: "/neutron/v2.0", contract: contracts.Network, signedIn: o.signedIn, handlers: map[string]handler{
			"listNetworks":     list("networks", &o.networks),
			"showNetwork":      show("network", "network_id", &o.networks),
			"updateNetwork":    o.updateNetwork,
			"showSubnet":       show("subnet", "subnet_id", &o.subnets),
			"listPorts":        list("ports", &o.ports),
			"deletePort":       o.deletePort,
			"updatePort":       o.updatePort,
			"showRouter":       show("router", "router_id", &o.routers),
			"listFloatingIps":  list("floatingips", &o.floatingIPs),
			"createFloatingIp": o.createFloatingIP,
			"deleteFloatingIp": o.deleteFloatingIP,

			"listSecurityGroups":      list("security_groups", &o.securityGroups),
			"createSecurityGroup":     o.createSecurityGroup,
			"deleteSecurityGroup":     o.deleteSecurityGroup,
			"createSecurityGroupRule": o.createSecurityGroupRule,
		}},
		api{prefix: "/octavia/v2", contract: contracts.LoadBalancer, signedIn: o.signedIn, handlers: map[string]handler{
			"listProviders": func(*request) (int, any) {
				return http.StatusOK, object{"providers": []object{{"name": "ovn", "description": "OVN"}}}
			},
			"listLoadBalancers":  list("loadbalancers", &o.loadBalancers),
			"showLoadBalancer":   show("loadbalancer", "loadbalancer_id", &o.loadBalancers),
			"createLoadBalancer": o.createLoadBalancer,
			"deleteLoadBalancer": o.deleteLoadBalancer,
		}},
	)
	return o
}

// Keystone is the address for the client.
func (o *OVN) Keystone() string { return o.URL + "/identity/v2.0" }

// filter returns the objects with the attributes of the query.
func (c *collection) filter(r *request) []object {
	found := []object{}
	for _, item := range c.items {
		matches := true
		for name, values := range r.URL.Query() {
			if name == "tags" {
				for tag := range strings.SplitSeq(values[0], ",") {
					tags, _ := item["tags"].([]string)
					matches = matches && slices.Contains(tags, tag)
				}
				continue
			}
			value, has := item[name]
			matches = matches && has && fmt.Sprint(value) == values[0]
		}
		if matches {
			found = append(found, item)
		}
	}
	return found
}

func anybody(string, *http.Request) (int, string) { return 0, "" }

func (o *OVN) signedIn(_ string, r *http.Request) (int, string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.tokens[r.Header.Get("X-Auth-Token")] {
		return 0, ""
	}
	return http.StatusUnauthorized, "Error during SSO authentication invalid_grant : The provided authorization grant for the auth code has expired."
}

func (o *OVN) signIn(r *request) (int, any) {
	account := decode[struct {
		Auth struct {
			PasswordCredentials struct{ Username, Password string }
		}
	}](r).Auth.PasswordCredentials
	if account.Username != Username || account.Password != password {
		return fail(http.StatusUnauthorized, "The username or password is not right")
	}
	token := uuid.NewString()
	o.tokens[token] = true
	service := func(kind, name, path string) object {
		address := o.URL + path
		return object{"type": kind, "name": name, "endpoints_links": []any{}, "endpoints": []object{{
			"adminURL": address, "internalURL": address, "publicURL": address, "region": "RegionOne", "id": name,
		}}}
	}
	return http.StatusOK, object{"access": object{
		"token": object{"id": token, "expires": nil},
		"user": object{
			"username": "admin", "name": "admin", "id": "", "roles_links": []any{}, "roles": []object{{"name": "admin"}},
		},
		"serviceCatalog": []object{
			service("network", "neutron", "/neutron/"),
			service("identity", "keystone", "/identity/"),
			service("load-balancer", "octavia", "/octavia/"),
		},
	}}
}

// ExpireTokens ends all tokens.
func (o *OVN) ExpireTokens() {
	o.mu.Lock()
	defer o.mu.Unlock()
	clear(o.tokens)
}

// AddNetwork adds a network with one subnet and returns their ids.
func (o *OVN) AddNetwork(name, cidr string) (network, subnet string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	prefix := netip.MustParsePrefix(cidr)
	network, subnet = uuid.NewString(), uuid.NewString()
	o.networks.add(object{
		"id": network, "name": name, "tenant_id": tenant, "status": "ACTIVE", "admin_state_up": true,
		"router:external": false, "port_security_enabled": false, "mtu": 1442, "description": "",
		"ovn_metadata_enabled": true, "ovn_service_proxy_enabled": false, "ovn_service_proxy_ip": nil, "ovn_service_proxy_port": nil,
	})
	o.subnets.add(object{
		"id": subnet, "name": name, "description": "", "cidr": prefix.String(), "network_id": network, "ip_version": 4,
		"tenant_id": tenant, "enable_dhcp": true, "allocation_pools": []any{}, "dns_nameservers": []any{},
		"gateway_ip": prefix.Addr().Next().String(), "tags": []any{}, "service_types": []any{}, "host_routes": []any{},
	})
	return network, subnet
}

// Change sets attributes of a network: "port_security_enabled", "provider:physical_network" and
// others.
func (o *OVN) Change(network string, attributes map[string]any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	maps.Copy(o.networks.get(network), attributes)
}

// WithoutServiceProxy makes it a provider that does not know the service proxy of networks.
func (o *OVN) WithoutServiceProxy() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.older.Store(true)
	for _, network := range o.networks.items {
		maps.DeleteFunc(network, func(name string, _ any) bool { return strings.HasPrefix(name, "ovn_service_proxy") })
	}
}

// ServeNames makes it a provider that serves the DNS of OVN; with refuses it takes neither domains nor names.
func (o *OVN) ServeNames(refuses bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.names, o.refusesNames = true, refuses
	for _, network := range o.networks.items {
		network["dns_domain"] = ""
	}
	for _, port := range o.ports.items {
		port["dns_name"], port["dns_assignment"] = "", []any{}
	}
}

// Names are the ports with a name: the owner of each.
func (o *OVN) Names() map[string]string {
	o.mu.Lock()
	defer o.mu.Unlock()
	names := map[string]string{}
	for _, p := range o.ports.items {
		if name, _ := p["dns_name"].(string); name != "" {
			names[name] = p["device_owner"].(string)
		}
	}
	return names
}

func (o *OVN) updatePort(r *request) (int, any) {
	port := o.ports.get(r.PathValue("port_id"))
	if port == nil {
		return fail(http.StatusNotFound, "Port %s does not exist", r.PathValue("port_id"))
	}
	name := decode[struct {
		Port struct {
			Name *string `json:"dns_name"`
		} `json:"port"`
	}](r).Port.Name
	if name != nil && o.names {
		if o.refusesNames {
			return fail(http.StatusBadRequest, "Invalid input for dns_name")
		}
		port["dns_name"] = *name
	}
	return http.StatusOK, object{"port": port}
}

// updateNetwork changes the domain and the service proxy; its address is the last one of the subnet.
func (o *OVN) updateNetwork(r *request) (int, any) {
	network := o.networks.get(r.PathValue("network_id"))
	if network == nil {
		return fail(http.StatusNotFound, "Network %s does not exist", r.PathValue("network_id"))
	}
	body := decode[struct {
		Network struct {
			ServiceProxy *bool   `json:"ovn_service_proxy_enabled"`
			Domain       *string `json:"dns_domain"`
		} `json:"network"`
	}](r)
	if domain := body.Network.Domain; domain != nil && o.names {
		if o.refusesNames {
			return fail(http.StatusBadRequest, "Invalid input for dns_domain")
		}
		network["dns_domain"] = *domain
	}
	if on := body.Network.ServiceProxy; on != nil {
		network["ovn_service_proxy_enabled"], network["ovn_service_proxy_ip"], network["ovn_service_proxy_port"] = *on, nil, nil
		if subnet := o.subnetOf(network["id"]); *on && subnet != nil {
			prefix := netip.MustParsePrefix(subnet["cidr"].(string))
			ip := prefix.Addr().As4()
			ip[3] = 250
			network["ovn_service_proxy_ip"], network["ovn_service_proxy_port"] = netip.AddrFrom4(ip).String(), 9443
		}
	}
	return http.StatusOK, object{"network": network}
}

// AddRouter adds a router with interfaces in subnets and returns its id. external is the network
// of its gateway, "" for none.
func (o *OVN) AddRouter(name, external string, subnets ...string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	id := uuid.NewString()
	router := object{
		"id": id, "name": name, "description": "", "admin_state_up": true, "status": "ACTIVE", "tenant_id": tenant,
		"external_gateway_info": nil, "routes": []any{},
	}
	if external != "" {
		subnet := o.subnetOf(external)
		router["external_gateway_info"] = object{
			"network_id": external, "enable_snat": true,
			"external_fixed_ips": []object{{"subnet_id": subnet["id"], "ip_address": o.freeAddress(subnet)}},
		}
	}
	o.routers.add(router)
	for _, subnet := range subnets {
		s := o.subnets.get(subnet)
		o.addPort("", s, s["gateway_ip"].(string), id, "network:router_interface")
	}
	return id
}

func (o *OVN) subnetOf(network any) object {
	for _, s := range o.subnets.items {
		if s["network_id"] == network {
			return s
		}
	}
	return nil
}

func (o *OVN) addPort(name string, subnet object, address, device, owner string) object {
	port := o.ports.add(object{
		"id": uuid.NewString(), "name": name, "description": "", "network_id": subnet["network_id"], "tenant_id": tenant,
		"security_groups": []any{}, "port_security_enabled": false, "admin_state_up": true, "status": "ACTIVE",
		"device_id": device, "device_owner": owner,
		"fixed_ips": []object{{"subnet_id": subnet["id"], "ip_address": address}},
	})
	if o.names {
		port["dns_name"], port["dns_assignment"] = "", []any{}
	}
	return port
}

// freeAddress returns the first address of a subnet nothing has.
func (o *OVN) freeAddress(subnet object) string {
	used := map[string]bool{subnet["gateway_ip"].(string): true}
	for _, p := range o.ports.items {
		for _, ip := range p["fixed_ips"].([]object) {
			used[ip["ip_address"].(string)] = true
		}
	}
	for _, f := range o.floatingIPs.items {
		used[f["floating_ip_address"].(string)] = true
	}
	for _, r := range o.routers.items {
		if gateway, ok := r["external_gateway_info"].(object); ok {
			used[gateway["external_fixed_ips"].([]object)[0]["ip_address"].(string)] = true
		}
	}
	address := netip.MustParsePrefix(subnet["cidr"].(string)).Addr().Next()
	for used[address.String()] {
		address = address.Next()
	}
	return address.String()
}

type balancerRequest struct {
	Name        string
	Tags        []string
	VIPSubnetID string `json:"vip_subnet_id"`
	VIPAddress  string `json:"vip_address"`
	Listeners   []struct {
		Name         string
		Protocol     string
		ProtocolPort int             `json:"protocol_port"`
		DefaultPool  json.RawMessage `json:"default_pool"`
	}
}

func (o *OVN) createLoadBalancer(r *request) (int, any) {
	body := decode[struct{ Loadbalancer balancerRequest }](r).Loadbalancer
	subnet := o.subnets.get(body.VIPSubnetID)
	if subnet == nil {
		return fail(http.StatusNotFound, "Subnet %s does not exist", body.VIPSubnetID)
	}
	free := o.freeAddress(subnet)
	address := body.VIPAddress
	if address == "" {
		address = free
	}
	for _, p := range o.ports.items {
		if p["fixed_ips"].([]object)[0]["ip_address"] == address && p["network_id"] == subnet["network_id"] {
			return fail(http.StatusConflict, "The ip %s is already in use", address)
		}
	}
	id := uuid.NewString()
	port := o.addPort("octavia-lb-"+id, subnet, address, "lb-"+id, "Octavia")
	balancer := common(id, body.Name, body.Tags)
	for name, value := range (object{
		"provider": "ovn", "flavor_id": nil, "availability_zone": nil, "vip_address": address,
		"vip_network_id": subnet["network_id"], "vip_subnet_id": subnet["id"], "vip_port_id": port["id"],
		"vip_qos_policy_id": nil, "vip_vnic_type": "normal", "vip_sg_ids": []any{}, "additional_vips": []any{},
	}) {
		balancer[name] = value
	}
	refs := func(ids ...any) []object {
		list := []object{}
		for _, id := range ids {
			list = append(list, object{"id": id})
		}
		return list
	}
	var listeners, pools []any
	for _, l := range body.Listeners {
		listener := object{
			"id": uuid.NewString(), "name": l.Name, "protocol": l.Protocol, "protocol_port": l.ProtocolPort,
			"loadbalancers": refs(id), "default_pool_id": nil,
		}
		o.listeners.add(listener)
		listeners = append(listeners, listener["id"])
		if len(l.DefaultPool) == 0 {
			continue
		}
		var pool object
		_ = json.Unmarshal(l.DefaultPool, &pool)
		pool["id"], pool["loadbalancers"] = uuid.NewString(), refs(id)
		if monitor, ok := pool["healthmonitor"].(object); ok {
			monitor["id"], monitor["pools"] = uuid.NewString(), refs(pool["id"])
			o.healthMonitors.add(monitor)
		}
		o.pools.add(pool)
		listener["default_pool_id"] = pool["id"]
		pools = append(pools, pool["id"])
	}
	balancer["listeners"], balancer["pools"] = refs(listeners...), refs(pools...)
	o.loadBalancers.add(balancer)
	return http.StatusCreated, object{"loadbalancer": balancer}
}

// common are the attributes all objects of Octavia have.
func common(id, name string, tags []string) object {
	if tags == nil {
		tags = []string{}
	}
	return object{
		"id": id, "name": name, "description": "", "admin_state_up": true, "project_id": tenant, "tenant_id": tenant,
		"provisioning_status": "ACTIVE", "operating_status": "ONLINE", "tags": tags,
		"created_at": timestamp, "updated_at": nil,
	}
}

func (o *OVN) deleteLoadBalancer(r *request) (int, any) {
	id := r.PathValue("loadbalancer_id")
	balancer := o.loadBalancers.get(id)
	if balancer == nil {
		return fail(http.StatusNotFound, "Load balancer %s does not exist", id)
	}
	if r.URL.Query().Get("cascade") != "true" && len(balancer["listeners"].([]object)) > 0 {
		return fail(http.StatusBadRequest, "Load balancer %s still has listeners or pools", id)
	}
	for _, l := range balancer["listeners"].([]object) {
		o.listeners.remove(l["id"])
	}
	for _, p := range balancer["pools"].([]object) {
		if monitor, ok := o.pools.get(p["id"])["healthmonitor"].(object); ok {
			o.healthMonitors.remove(monitor["id"])
		}
		o.pools.remove(p["id"])
	}
	// a floating IP outlives the port it led to
	for _, f := range o.floatingIPs.items {
		if f["port_id"] == balancer["vip_port_id"] {
			o.lead(f, nil)
		}
	}
	o.ports.remove(balancer["vip_port_id"])
	o.loadBalancers.remove(id)
	return http.StatusNoContent, nil
}

func (o *OVN) createFloatingIP(r *request) (int, any) {
	body := decode[struct {
		FloatingIP struct {
			FloatingNetworkID string  `json:"floating_network_id"`
			PortID            *string `json:"port_id"`
			Description       string
		}
	}](r).FloatingIP
	subnet := o.subnetOf(body.FloatingNetworkID)
	if subnet == nil {
		return fail(http.StatusNotFound, "Network %s does not exist", body.FloatingNetworkID)
	}
	f := object{
		"id": uuid.NewString(), "floating_network_id": body.FloatingNetworkID, "tenant_id": tenant,
		"project_id": tenant, "floating_ip_address": o.freeAddress(subnet), "port_forwardings": []any{},
		"description": body.Description, "created_at": timestamp, "updated_at": timestamp,
	}
	o.lead(f, nil)
	if body.PortID != nil {
		port := o.ports.get(*body.PortID)
		if port == nil {
			return fail(http.StatusNotFound, "Port %s does not exist", *body.PortID)
		}
		for _, other := range o.floatingIPs.items {
			if other["port_id"] == port["id"] {
				return fail(http.StatusConflict, "Port %s has a floating IP already", *body.PortID)
			}
		}
		o.lead(f, port)
		if f["router_id"] == nil {
			return fail(http.StatusBadRequest, "No router leads from the network of the port to the external one")
		}
	}
	o.floatingIPs.add(f)
	return http.StatusCreated, object{"floatingip": f}
}

// lead points a floating IP to a port, or nowhere.
func (o *OVN) lead(f, port object) {
	f["port_id"], f["router_id"], f["subnet_id"], f["fixed_ip_address"] = nil, nil, nil, nil
	f["status"], f["port_details"] = "DOWN", object{}
	if port == nil {
		return
	}
	fixed := port["fixed_ips"].([]object)[0]
	f["port_id"], f["subnet_id"], f["fixed_ip_address"] = port["id"], fixed["subnet_id"], fixed["ip_address"]
	f["status"] = "ACTIVE"
	for _, p := range o.ports.items {
		if p["network_id"] != port["network_id"] || p["device_owner"] != "network:router_interface" {
			continue
		}
		gateway, _ := o.routers.get(p["device_id"])["external_gateway_info"].(object)
		if gateway["network_id"] == f["floating_network_id"] {
			f["router_id"] = p["device_id"]
		}
	}
}

func (o *OVN) deleteFloatingIP(r *request) (int, any) {
	id := r.PathValue("floatingip_id")
	if o.floatingIPs.get(id) == nil {
		return fail(http.StatusNotFound, "Floating IP %s does not exist", id)
	}
	o.floatingIPs.remove(id)
	return http.StatusNoContent, nil
}

func (o *OVN) createSecurityGroup(r *request) (int, any) {
	body := decode[struct {
		SecurityGroup struct{ Name, Description string } `json:"security_group"`
	}](r).SecurityGroup
	if strings.EqualFold(body.Name, "default") {
		return fail(http.StatusConflict, "The name %q is reserved for the default security group", body.Name)
	}
	// the names are not unique
	g := object{
		"id": uuid.NewString(), "name": body.Name, "description": body.Description, "tenant_id": tenant,
		"project_id": tenant, "revision_number": 1, "created_at": timestamp, "updated_at": timestamp, "tags": []any{},
		"security_group_rules": []object{},
	}
	for _, version := range []string{"IPv4", "IPv6"} {
		addRule(g, object{"direction": "egress", "ethertype": version})
	}
	o.securityGroups.add(g)
	return http.StatusCreated, object{"security_group": g}
}

func addRule(group, given object) object {
	rule := object{
		"id": uuid.NewString(), "security_group_id": group["id"], "description": nil, "ethertype": "IPv4",
		"remote_ip_prefix": nil, "port_range_min": nil, "port_range_max": nil, "protocol": nil, "remote_group_id": nil,
	}
	maps.Copy(rule, given)
	group["security_group_rules"] = append(group["security_group_rules"].([]object), rule)
	return rule
}

func (o *OVN) createSecurityGroupRule(r *request) (int, any) {
	given := decode[struct {
		Rule object `json:"security_group_rule"`
	}](r).Rule
	for _, name := range []string{"security_group_id", "remote_group_id"} {
		if id := given[name]; id != nil && o.securityGroups.get(id) == nil {
			return fail(http.StatusNotFound, "Security Group %v does not exist", id)
		}
	}
	return http.StatusCreated, object{"security_group_rule": addRule(o.securityGroups.get(given["security_group_id"]), given)}
}

func (o *OVN) deleteSecurityGroup(r *request) (int, any) {
	id := r.PathValue("security_group_id")
	if o.securityGroups.get(id) == nil {
		return fail(http.StatusNotFound, "Security Group %s does not exist", id)
	}
	for _, p := range o.ports.items {
		if slices.Contains(p["security_groups"].([]any), any(id)) {
			return fail(http.StatusBadRequest, "Security Group %s in use", id)
		}
	}
	o.securityGroups.remove(id)
	return http.StatusNoContent, nil
}

// refuses tells why the ports of a network cannot get security groups, "" when they can.
func (o *OVN) refuses(network string, groups []uuid.UUID) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := o.networkNamed(network)
	if n == nil {
		return "ovirt-provider-ovn has no network " + network
	}
	if n["port_security_enabled"] != true {
		return "network " + network + " has no port security"
	}
	for _, id := range groups {
		if o.securityGroups.get(id.String()) == nil {
			return "Security group " + id.String() + " does not exist"
		}
	}
	return ""
}

func (o *OVN) networkNamed(name string) object {
	for _, n := range o.networks.items {
		if n["name"] == name {
			return n
		}
	}
	return nil
}

// plug adds the port of a virtual machine, unplug removes its ports.
func (o *OVN) plug(vm, network string, groups []uuid.UUID) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := o.networkNamed(network)
	if n == nil {
		return
	}
	subnet := o.subnetOf(n["id"])
	port := o.addPort("nic1", subnet, o.freeAddress(subnet), nicOf(vm), "oVirt")
	port["port_security_enabled"] = n["port_security_enabled"]
	ids := []any{}
	for _, id := range groups {
		ids = append(ids, id.String())
	}
	port["security_groups"] = ids
}

func (o *OVN) unplug(vm string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ports.items = slices.DeleteFunc(o.ports.items, func(p object) bool {
		if p["device_id"] == nicOf(vm) {
			p["status"] = "DOWN"
			return !o.strands
		}
		return false
	})
}

// LoseFloatingIPs deletes all floating IPs behind the back of the service and returns a function that brings them
// back, with other ids and with or without their port.
func (o *OVN) LoseFloatingIPs() func(associated bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	lost := o.floatingIPs.items
	o.floatingIPs.items = nil
	return func(associated bool) {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.floatingIPs.items = nil
		for _, f := range lost {
			f = maps.Clone(f)
			f["id"] = uuid.NewString()
			if !associated {
				f["port_id"], f["fixed_ip_address"] = nil, nil
			}
			o.floatingIPs.items = append(o.floatingIPs.items, f)
		}
	}
}

// Stop takes the port of a virtual machine down, as when the VM is stopped.
func (o *OVN) Stop(vm string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, p := range o.ports.items {
		if p["device_id"] == nicOf(vm) {
			p["status"] = "DOWN"
		}
	}
}

// StrandPorts makes the ports of virtual machines stay when these are gone, as after their storage was
// destroyed.
func (o *OVN) StrandPorts(strands bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.strands = strands
}

// Stranded counts the ports of virtual machines that are down.
func (o *OVN) Stranded() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, p := range o.ports.items {
		if p["device_owner"] == "oVirt" && p["status"] == "DOWN" {
			n++
		}
	}
	return n
}

func (o *OVN) deletePort(r *request) (int, any) {
	id := r.PathValue("port_id")
	if o.ports.get(id) == nil {
		return fail(http.StatusNotFound, "Port %s does not exist", id)
	}
	o.ports.remove(id)
	return http.StatusNoContent, nil
}

// Objects names what clients have created and not deleted.
func (o *OVN) Objects() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var names []string
	for kind, c := range map[string]*collection{
		"load balancer": &o.loadBalancers, "listener": &o.listeners, "pool": &o.pools,
		"health monitor": &o.healthMonitors, "security group": &o.securityGroups,
	} {
		for _, item := range c.items {
			names = append(names, fmt.Sprintf("%s %v", kind, item["name"]))
		}
	}
	for _, f := range o.floatingIPs.items {
		names = append(names, fmt.Sprintf("floating IP %v", f["floating_ip_address"]))
	}
	slices.Sort(names)
	return names
}

func (o *OVN) hasPool(id string) (balancer *string, found bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	pool := o.pools.get(id)
	if pool == nil {
		return nil, false
	}
	switch refs := pool["loadbalancers"].(type) {
	case []object:
		first := refs[0]["id"].(string)
		return &first, true
	default:
		return nil, true
	}
}
