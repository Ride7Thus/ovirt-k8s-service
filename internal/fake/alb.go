package fake

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Ride7Thus/ovirt-k8s-service/contracts"
)

// ALB is a stand-in for ovirt-loadbalancing-provider. It follows the draft of its contract.
type ALB struct {
	server
	// ovn has the ports of the addresses and the security groups
	ovn *OVN

	loadBalancers, listeners, pools, certificates collection
	// members, routes and versions are by the id of their pool or load balancer
	members  map[string][]object
	routes   map[string]json.RawMessage
	versions map[string]int
	// sick are the members that do not answer, late the load balancers whose nodes are not ready
	sick map[string]bool
	late bool
}

// NewALB starts one without load balancers.
func NewALB(t testing.TB, ovn *OVN) *ALB {
	a := &ALB{
		ovn: ovn, members: map[string][]object{}, routes: map[string]json.RawMessage{}, versions: map[string]int{}, sick: map[string]bool{},
	}
	a.errorBody = func(operation string, _ int, message string) any {
		for _, v1 := range []string{"Routes", "Status", "Certificate"} {
			if strings.Contains(operation, v1) {
				return object{"detail": message}
			}
		}
		return object{"faultstring": message, "error": object{"message": message}}
	}
	of := func(name, owner, parameter string, c *collection) handler {
		return func(r *request) (int, any) {
			found := slices.DeleteFunc(slices.Clone(c.items), func(o object) bool { return o[owner] != r.URL.Query().Get(parameter) })
			return http.StatusOK, object{name: append([]object{}, found...)}
		}
	}
	a.start(t, "loadbalancing",
		api{contract: contracts.ApplicationLoadBalancer, signedIn: bearer, handlers: map[string]handler{
			"listLoadBalancers":  func(r *request) (int, any) { return http.StatusOK, object{"loadbalancers": a.loadBalancers.filter(r)} },
			"createLoadBalancer": a.createLoadBalancer,
			"updateLoadBalancer": func(r *request) (int, any) {
				b := a.loadBalancers.get(r.PathValue("id"))
				if b == nil {
					return a.missing("Load balancer", r.PathValue("id"))
				}
				b["operator"] = operator(decode[struct{ Loadbalancer struct{ Operator object } }](r).Loadbalancer.Operator)
				return http.StatusOK, object{"loadbalancer": b}
			},
			"deleteLoadBalancer": a.deleteLoadBalancer,
			"listListeners":      of("listeners", "loadbalancer_id", "loadbalancer_id", &a.listeners),
			"createListener":     a.createListener,
			"updateListener":     a.updateListener,
			"deleteListener":     a.deleteListener,
			"listPools":          of("pools", "loadbalancer_id", "loadbalancer_id", &a.pools),
			"createPool":         a.createPool,
			"deletePool":         a.deletePool,
			"listMembers":        a.listMembers,
			"replaceMembers":     a.replaceMembers,
		}}, api{contract: contracts.Balancing, signedIn: bearer, handlers: map[string]handler{
			"getRoutes":          a.getRoutes,
			"putRoutes":          a.putRoutes,
			"getStatus":          a.getStatus,
			"listCertificates":   func(r *request) (int, any) { return http.StatusOK, a.certificates.filter(r) },
			"createCertificate":  a.createCertificate,
			"replaceCertificate": a.replaceCertificate,
			"updateCertificate": func(r *request) (int, any) {
				c := a.certificates.get(r.PathValue("id"))
				if c == nil {
					return a.missing("Certificate", r.PathValue("id"))
				}
				c["operator"] = operator(decode[struct{ Operator object }](r).Operator)
				return http.StatusOK, c
			},
			"deleteCertificate": a.deleteCertificate,
		}})
	return a
}

func bearer(_ string, r *http.Request) (int, string) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		return http.StatusUnauthorized, "no token"
	}
	return 0, ""
}

// operator is who manages an object, as the answers have it; nil for nobody.
func operator(given object) any {
	if given == nil {
		return nil
	}
	o := object{"url": nil, "webadmin_place": nil, "user_id": tenant, "user_name": "ovirt-k8s-service@internal-authz"}
	maps.Copy(o, given)
	return o
}

// Release makes nobody manage the load balancers and certificates, as the administrator of the service can.
func (a *ALB) Release() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, o := range slices.Concat(a.loadBalancers.items, a.certificates.items) {
		o["operator"] = nil
	}
}

// Operators returns the pages of the services that manage the load balancers and certificates, "" for nobody.
func (a *ALB) Operators() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	pages := []string{}
	for _, o := range slices.Concat(a.loadBalancers.items, a.certificates.items) {
		page := ""
		if by, managed := o["operator"].(object); managed {
			page = fmt.Sprintf("%s %s", by["name"], by["url"])
		}
		pages = append(pages, page)
	}
	return pages
}

// Sicken makes a member answer no health check, or answer again.
func (a *ALB) Sicken(member string, sick bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sick[member] = sick
}

// Delay makes the nodes of the load balancers late with the last change, or not any more.
func (a *ALB) Delay(late bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.late = late
}

// Objects tells what there is, one in a line: the routes with the names of their pools.
func (a *ALB) Objects() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	all := []string{}
	for _, b := range a.loadBalancers.items {
		all = append(all, fmt.Sprintf("load balancer %s", b["name"]))
	}
	for _, l := range a.listeners.items {
		count := len(l["sni_container_refs"].([]string))
		if l["default_tls_container_ref"] != nil {
			count++
		}
		all = append(all, fmt.Sprintf("listener %s:%v certificates %d for %v", l["protocol"], l["protocol_port"], count, l["allowed_cidrs"]))
	}
	for _, p := range a.pools.items {
		names := []string{}
		for _, m := range a.members[p["id"].(string)] {
			names = append(names, fmt.Sprintf("%s:%v", m["address"], m["protocol_port"]))
		}
		all = append(all, fmt.Sprintf("pool %s %s", p["name"], strings.Join(names, " ")))
	}
	for _, b := range a.loadBalancers.items {
		text := string(a.routes[b["id"].(string)])
		for _, p := range a.pools.items {
			text = strings.ReplaceAll(text, p["id"].(string), p["name"].(string))
		}
		all = append(all, "routes "+text)
	}
	for _, c := range a.certificates.items {
		all = append(all, fmt.Sprintf("certificate %s", c["name"]))
	}
	return all
}

func (a *ALB) missing(kind, id string) (int, any) {
	return fail(http.StatusNotFound, "%s %s does not exist", kind, id)
}

func (a *ALB) createLoadBalancer(r *request) (int, any) {
	body := decode[struct {
		LoadBalancer struct {
			Name, Provider string
			Tags           []string
			VIPSubnetID    string `json:"vip_subnet_id"`
			Operator       object
		}
	}](r).LoadBalancer
	a.ovn.mu.Lock()
	defer a.ovn.mu.Unlock()
	subnet := a.ovn.subnets.get(body.VIPSubnetID)
	if subnet == nil {
		return a.missing("Subnet", body.VIPSubnetID)
	}
	id := uuid.NewString()
	address := a.ovn.freeAddress(subnet)
	port := a.ovn.addPort("olb-"+id, subnet, address, "olb-"+id, "olb")
	b := common(id, body.Name, body.Tags)
	maps.Copy(b, object{"provider": body.Provider, "vip_address": address, "vip_port_id": port["id"], "member_security_group_id": nil, "operator": operator(body.Operator)})
	if a.ovn.networks.get(subnet["network_id"])["port_security_enabled"] == true {
		group := a.ovn.securityGroups.add(object{
			"id": uuid.NewString(), "name": "olb-" + id, "description": "olb", "tenant_id": tenant, "project_id": tenant, "revision_number": 1,
			"created_at": timestamp, "updated_at": timestamp, "tags": []any{}, "security_group_rules": []object{},
		})
		b["member_security_group_id"] = group["id"]
	}
	a.loadBalancers.add(b)
	a.routes[id], a.versions[id] = json.RawMessage("[]"), 1
	return http.StatusCreated, object{"loadbalancer": b}
}

func (a *ALB) deleteLoadBalancer(r *request) (int, any) {
	id := r.PathValue("id")
	b := a.loadBalancers.get(id)
	if b == nil {
		return a.missing("Load balancer", id)
	}
	a.ovn.mu.Lock()
	defer a.ovn.mu.Unlock()
	for _, f := range a.ovn.floatingIPs.items {
		if f["port_id"] == b["vip_port_id"] {
			a.ovn.lead(f, nil)
		}
	}
	a.ovn.ports.remove(b["vip_port_id"])
	a.ovn.securityGroups.remove(b["member_security_group_id"])
	below := func(o object) bool { return o["loadbalancer_id"] == id }
	a.listeners.items = slices.DeleteFunc(a.listeners.items, below)
	a.pools.items = slices.DeleteFunc(a.pools.items, below)
	a.loadBalancers.remove(id)
	return http.StatusNoContent, nil
}

// certificatesOf checks the references of a listener.
func (a *ALB) certificatesOf(l object) (int, any) {
	refs := slices.Clone(l["sni_container_refs"].([]string))
	if first, set := l["default_tls_container_ref"].(string); set {
		refs = append(refs, first)
	}
	if len(refs) == 0 && l["protocol"] == "TERMINATED_HTTPS" {
		return fail(http.StatusBadRequest, "A listener with TLS needs a certificate")
	}
	for _, id := range refs {
		if a.certificates.get(id) == nil {
			return fail(http.StatusBadRequest, "Certificate %s does not exist", id)
		}
	}
	return 0, nil
}

type listenerRequest struct {
	LoadbalancerID string `json:"loadbalancer_id"`
	Name, Protocol string
	ProtocolPort   int      `json:"protocol_port"`
	Allowed        []string `json:"allowed_cidrs"`
	Default        *string  `json:"default_tls_container_ref"`
	Others         []string `json:"sni_container_refs"`
}

func (l listenerRequest) changeable() object {
	o := object{"allowed_cidrs": l.Allowed, "default_tls_container_ref": nil, "sni_container_refs": append([]string{}, l.Others...)}
	if l.Default != nil {
		o["default_tls_container_ref"] = *l.Default
	}
	return o
}

func (a *ALB) createListener(r *request) (int, any) {
	body := decode[struct{ Listener listenerRequest }](r).Listener
	if a.loadBalancers.get(body.LoadbalancerID) == nil {
		return a.missing("Load balancer", body.LoadbalancerID)
	}
	for _, l := range a.listeners.items {
		if l["loadbalancer_id"] == body.LoadbalancerID && l["protocol_port"] == body.ProtocolPort {
			return fail(http.StatusConflict, "The port %d is taken", body.ProtocolPort)
		}
	}
	l := object{
		"id": uuid.NewString(), "loadbalancer_id": body.LoadbalancerID, "name": body.Name, "protocol": body.Protocol, "protocol_port": body.ProtocolPort,
	}
	maps.Copy(l, body.changeable())
	if status, answer := a.certificatesOf(l); status != 0 {
		return status, answer
	}
	return http.StatusCreated, object{"listener": a.listeners.add(l)}
}

func (a *ALB) updateListener(r *request) (int, any) {
	l := a.listeners.get(r.PathValue("id"))
	if l == nil {
		return a.missing("Listener", r.PathValue("id"))
	}
	changed := maps.Clone(l)
	maps.Copy(changed, decode[struct{ Listener listenerRequest }](r).Listener.changeable())
	if status, answer := a.certificatesOf(changed); status != 0 {
		return status, answer
	}
	maps.Copy(l, changed)
	return http.StatusOK, object{"listener": l}
}

func (a *ALB) deleteListener(r *request) (int, any) {
	if a.listeners.get(r.PathValue("id")) == nil {
		return a.missing("Listener", r.PathValue("id"))
	}
	a.listeners.remove(r.PathValue("id"))
	return http.StatusNoContent, nil
}

func (a *ALB) createPool(r *request) (int, any) {
	pool := decode[struct{ Pool object }](r).Pool
	if a.loadBalancers.get(pool["loadbalancer_id"]) == nil {
		return a.missing("Load balancer", fmt.Sprint(pool["loadbalancer_id"]))
	}
	pool["id"] = uuid.NewString()
	return http.StatusCreated, object{"pool": a.pools.add(pool)}
}

func (a *ALB) deletePool(r *request) (int, any) {
	id := r.PathValue("id")
	pool := a.pools.get(id)
	if pool == nil {
		return a.missing("Pool", id)
	}
	if strings.Contains(string(a.routes[pool["loadbalancer_id"].(string)]), id) {
		return fail(http.StatusConflict, "A route leads to the pool %s", id)
	}
	a.pools.remove(id)
	delete(a.members, id)
	return http.StatusNoContent, nil
}

func (a *ALB) listMembers(r *request) (int, any) {
	if a.pools.get(r.PathValue("id")) == nil {
		return a.missing("Pool", r.PathValue("id"))
	}
	return http.StatusOK, object{"members": append([]object{}, a.members[r.PathValue("id")]...)}
}

func (a *ALB) replaceMembers(r *request) (int, any) {
	if a.pools.get(r.PathValue("id")) == nil {
		return a.missing("Pool", r.PathValue("id"))
	}
	members := decode[struct{ Members []object }](r).Members
	for _, m := range members {
		if m["monitor_port"] == nil {
			m["monitor_port"] = nil
		}
	}
	a.members[r.PathValue("id")] = members
	return http.StatusAccepted, nil
}

func (a *ALB) showRoutes(id string) (int, any) {
	return http.StatusOK, versioned{strconv.Quote(strconv.Itoa(a.versions[id])), object{"routes": a.routes[id]}}
}

func (a *ALB) getRoutes(r *request) (int, any) {
	id := r.PathValue("id")
	if a.loadBalancers.get(id) == nil {
		return a.missing("Load balancer", id)
	}
	return a.showRoutes(id)
}

func (a *ALB) putRoutes(r *request) (int, any) {
	id := r.PathValue("id")
	if a.loadBalancers.get(id) == nil {
		return a.missing("Load balancer", id)
	}
	if r.Header.Get("If-Match") != strconv.Quote(strconv.Itoa(a.versions[id])) {
		return fail(http.StatusPreconditionFailed, "The routes have changed")
	}
	routes := decode[struct{ Routes json.RawMessage }](r).Routes
	var list []struct {
		Name  string
		Pools []struct {
			PoolID string `json:"pool_id"`
		}
		Redirect any
		Respond  any
	}
	if err := json.Unmarshal(routes, &list); err != nil {
		return fail(http.StatusBadRequest, "%v", err)
	}
	for _, route := range list {
		actions := 0
		for _, given := range []bool{len(route.Pools) > 0, route.Redirect != nil, route.Respond != nil} {
			if given {
				actions++
			}
		}
		if actions != 1 {
			return fail(http.StatusBadRequest, "The route %s has %d actions", route.Name, actions)
		}
		for _, p := range route.Pools {
			if pool := a.pools.get(p.PoolID); pool == nil || pool["loadbalancer_id"] != id {
				return fail(http.StatusBadRequest, "The route %s leads to no pool", route.Name)
			}
		}
	}
	a.routes[id] = routes
	a.versions[id]++
	return a.showRoutes(id)
}

func (a *ALB) getStatus(r *request) (int, any) {
	id := r.PathValue("id")
	if a.loadBalancers.get(id) == nil {
		return a.missing("Load balancer", id)
	}
	pools := []object{}
	for _, p := range a.pools.items {
		if p["loadbalancer_id"] != id {
			continue
		}
		members := []object{}
		for _, m := range a.members[p["id"].(string)] {
			name := m["name"].(string)
			o := object{
				"member_id": uuid.NewSHA1(uuid.Nil, []byte(name)).String(), "name": name, "address": m["address"], "protocol_port": m["protocol_port"],
				"state": "healthy", "message": nil,
			}
			if a.sick[name] {
				o["state"], o["message"] = "unhealthy", "connection refused"
			}
			members = append(members, o)
		}
		pools = append(pools, object{"pool_id": p["id"], "members": members})
	}
	status := object{"ready": !a.late, "message": nil, "pools": pools}
	if a.late {
		status["message"] = "1 of 2 nodes has the last change"
	}
	return http.StatusOK, status
}

// seal replaces what a certificate was sent with by what the service tells about it.
func (a *ALB) seal(c object, chain string) bool {
	block, _ := pem.Decode([]byte(chain))
	if block == nil {
		return false
	}
	sum := sha256.Sum256(block.Bytes)
	maps.Copy(c, object{
		"fingerprint": hex.EncodeToString(sum[:]), "not_before": timestamp, "not_after": timestamp, "hostnames": []string{}, "listener_ids": []string{},
	})
	return true
}

func (a *ALB) createCertificate(r *request) (int, any) {
	body := decode[struct {
		Name     string
		Tags     []string
		Operator object
		Chain    string `json:"certificate_chain"`
	}](r)
	c := object{"id": uuid.NewString(), "name": body.Name, "tags": body.Tags, "operator": operator(body.Operator)}
	if !a.seal(c, body.Chain) {
		return fail(http.StatusBadRequest, "The certificate is no PEM")
	}
	return http.StatusCreated, a.certificates.add(c)
}

func (a *ALB) replaceCertificate(r *request) (int, any) {
	c := a.certificates.get(r.PathValue("id"))
	if c == nil {
		return a.missing("Certificate", r.PathValue("id"))
	}
	if !a.seal(c, decode[struct {
		Chain string `json:"certificate_chain"`
	}](r).Chain) {
		return fail(http.StatusBadRequest, "The certificate is no PEM")
	}
	return http.StatusOK, c
}

func (a *ALB) deleteCertificate(r *request) (int, any) {
	id := r.PathValue("id")
	for _, l := range a.listeners.items {
		if l["default_tls_container_ref"] == id || slices.Contains(l["sni_container_refs"].([]string), id) {
			return fail(http.StatusConflict, "The certificate %s is used by a listener", id)
		}
	}
	if a.certificates.get(id) == nil {
		return a.missing("Certificate", id)
	}
	a.certificates.remove(id)
	return http.StatusNoContent, nil
}
