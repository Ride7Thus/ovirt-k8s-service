package gateway

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	api "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/alb"
)

// entry is a route with what its place in the order depends on.
type entry struct {
	alb.Route
	host string
}

// precedence is the order of the Gateway API: the host that says most, then the path, the method and the headers.
func precedence(a, b entry) int {
	exactPath := func(e entry) int {
		if e.Match.Path != nil && e.Match.Path.Type == alb.PathExact {
			return 0
		}
		return 1
	}
	path := func(e entry) int {
		if e.Match.Path == nil {
			return 0
		}
		return len(e.Match.Path.Value)
	}
	method := func(e entry) int {
		if e.Match.Method != "" {
			return 0
		}
		return 1
	}
	return cmp.Or(
		cmp.Compare(vague(a.host), vague(b.host)), cmp.Compare(len(b.host), len(a.host)),
		// the routes of a name stay together
		cmp.Compare(a.host, b.host),
		cmp.Compare(exactPath(a), exactPath(b)), cmp.Compare(path(b), path(a)),
		cmp.Compare(method(a), method(b)), cmp.Compare(len(b.Match.Headers), len(a.Match.Headers)),
	)
}

// vague is 0 for a name, 1 for a wildcard and 2 for every name.
func vague(host string) int {
	switch {
	case host == "":
		return 2
	case strings.HasPrefix(host, "*"):
		return 1
	default:
		return 0
	}
}

// attach makes the routes of an HTTPRoute for each of its references to this Gateway.
func (b *Balancer) attach(r *api.HTTPRoute, objects Objects) []entry {
	var entries []entry
	for _, parent := range r.Spec.ParentRefs {
		namespace := r.Namespace
		if parent.Namespace != nil {
			namespace = string(*parent.Namespace)
		}
		if parent.Kind != nil && *parent.Kind != "Gateway" || parent.Group != nil && *parent.Group != api.GroupName ||
			string(parent.Name) != b.Name.Name || namespace != b.Name.Namespace {
			continue
		}
		attached := Attached{Name: nameOf(r), Generation: r.Generation, Parent: parent}
		for _, h := range r.Spec.Hostnames {
			attached.Hostnames = append(attached.Hostnames, string(h))
		}
		hosts, problem := b.hosts(r, parent, attached.Hostnames)
		if problem == nil {
			var made []entry
			if made, attached.Unresolved, problem = b.rules(r, hosts, objects); problem == nil {
				entries = append(entries, made...)
			}
		}
		attached.Refused = problem
		b.Attached = append(b.Attached, attached)
	}
	return entries
}

// hosts are the names a route is served under, with the ports of the listeners that have them.
func (b *Balancer) hosts(r *api.HTTPRoute, parent api.ParentReference, names []string) (map[string][]int32, *Problem) {
	if len(names) == 0 {
		names = []string{""}
	}
	problem := &Problem{string(api.RouteReasonNoMatchingParent), "The Gateway has no such listener"}
	hosts := map[string][]int32{}
	for i := range b.Listeners {
		l := &b.Listeners[i]
		if parent.SectionName != nil && string(*parent.SectionName) != l.Name || parent.Port != nil && *parent.Port != l.Port {
			continue
		}
		if !l.allows(r, b.Name.Namespace) {
			if len(hosts) == 0 {
				problem = &Problem{string(api.RouteReasonNotAllowedByListeners), "The Gateway does not let routes of this namespace in"}
			}
			continue
		}
		if !l.works() {
			if len(hosts) == 0 {
				problem = &Problem{string(api.RouteReasonNoMatchingParent), "The listener " + l.Name + " of the Gateway does not work"}
			}
			continue
		}
		serves := false
		for _, name := range names {
			if covers(name, l.Hostname) {
				name = l.Hostname
			} else if !covers(l.Hostname, name) {
				continue
			}
			serves = true
			if !slices.Contains(hosts[name], l.Port) {
				hosts[name] = append(hosts[name], l.Port)
			}
		}
		if serves {
			l.Routes++
		} else if len(hosts) == 0 {
			problem = &Problem{string(api.RouteReasonNoMatchingListenerHostname), "No listener of the Gateway has the names of the route"}
		}
	}
	if len(hosts) == 0 {
		return nil, problem
	}
	return hosts, nil
}

func (l *Listener) allows(r *api.HTTPRoute, namespace string) bool {
	if l.from == nil {
		return r.Namespace == namespace
	}
	if len(l.from.Kinds) > 0 && !slices.ContainsFunc(l.from.Kinds, func(k api.RouteGroupKind) bool { return k.Kind == "HTTPRoute" }) {
		return false
	}
	if l.from.Namespaces == nil || l.from.Namespaces.From == nil {
		return r.Namespace == namespace
	}
	// a selector of namespaces is not supported yet, and lets nobody in
	return *l.from.Namespaces.From == api.NamespacesFromAll || *l.from.Namespaces.From == api.NamespacesFromSame && r.Namespace == namespace
}

// rules makes the routes of all rules of an HTTPRoute, or tells why it is not served at all.
func (b *Balancer) rules(r *api.HTTPRoute, hosts map[string][]int32, objects Objects) (entries []entry, unresolved, refused *Problem) {
	for n := range r.Spec.Rules {
		rule := &r.Spec.Rules[n]
		route, problem := action(rule)
		if problem != nil {
			return nil, nil, problem
		}
		if route.Redirect == nil {
			var missing *Problem
			if route.Pools, missing = b.backends(r, rule, objects); missing != nil && unresolved == nil {
				unresolved = missing
			}
			if !slices.ContainsFunc(route.Pools, func(p alb.WeightedPool) bool { return p.Weight > 0 }) {
				route.Pools, route.Respond = nil, &alb.Respond{Status: 500}
			}
		}
		matches := rule.Matches
		if len(matches) == 0 {
			matches = []api.HTTPRouteMatch{{}}
		}
		for m, match := range matches {
			route := route
			if route.Match, problem = matching(match); problem != nil {
				return nil, nil, problem
			}
			for host, ports := range hosts {
				e := entry{route, host}
				e.Name, e.Ports = fmt.Sprintf("%s/%s/%d/%d", r.Namespace, r.Name, n, m), slices.Sorted(slices.Values(ports))
				if host != "" {
					e.Match.Hostnames = []string{host}
				}
				entries = append(entries, e)
			}
		}
	}
	return entries, unresolved, nil
}

func unsupported(format string, values ...any) *Problem {
	return &Problem{string(api.RouteReasonUnsupportedValue), fmt.Sprintf(format, values...) + " is not supported"}
}

func matching(from api.HTTPRouteMatch) (alb.Match, *Problem) {
	to := alb.Match{Path: &alb.Path{Type: alb.PathPrefix, Value: "/"}}
	if from.Path != nil {
		if from.Path.Value != nil {
			to.Path.Value = *from.Path.Value
		}
		switch {
		case from.Path.Type == nil || *from.Path.Type == api.PathMatchPathPrefix:
			if to.Path.Value != "/" {
				to.Path.Value = strings.TrimRight(to.Path.Value, "/")
			}
		case *from.Path.Type == api.PathMatchExact:
			to.Path.Type = alb.PathExact
		default:
			return to, unsupported("A path of the type %s", *from.Path.Type)
		}
	}
	if from.Method != nil {
		to.Method = string(*from.Method)
	}
	if len(from.QueryParams) > 0 {
		return to, unsupported("A match of the parameters of a request")
	}
	for _, h := range from.Headers {
		if h.Type != nil && *h.Type != api.HeaderMatchExact {
			return to, unsupported("A header of the type %s", *h.Type)
		}
		to.Headers = append(to.Headers, alb.Header{Name: string(h.Name), Value: h.Value})
	}
	return to, nil
}

// action is what the filters of a rule ask for.
func action(rule *api.HTTPRouteRule) (alb.Route, *Problem) {
	var route alb.Route
	for _, f := range rule.Filters {
		switch {
		case f.Type == api.HTTPRouteFilterRequestHeaderModifier && f.RequestHeaderModifier != nil:
			if name := forwarded(f.RequestHeaderModifier); name != "" {
				return route, unsupported("A change of the header %s, which the load balancer sets,", name)
			}
			change := &alb.HeaderChange{Set: map[string]string{}, Add: map[string]string{}, Remove: f.RequestHeaderModifier.Remove}
			for _, h := range f.RequestHeaderModifier.Set {
				change.Set[string(h.Name)] = h.Value
			}
			for _, h := range f.RequestHeaderModifier.Add {
				change.Add[string(h.Name)] = h.Value
			}
			route.RequestHeaders = change
		case f.Type == api.HTTPRouteFilterRequestRedirect && f.RequestRedirect != nil:
			route.Redirect = redirect(f.RequestRedirect)
		default:
			return route, unsupported("The filter %s", f.Type)
		}
	}
	if rule.Timeouts != nil {
		return route, unsupported("A timeout of a rule")
	}
	return route, nil
}

// forwarded is the first header of a filter that only the load balancer may set.
func forwarded(f *api.HTTPHeaderFilter) string {
	names := slices.Clone(f.Remove)
	for _, h := range slices.Concat(f.Set, f.Add) {
		names = append(names, string(h.Name))
	}
	for _, name := range names {
		switch strings.ToLower(name) {
		case "x-forwarded-for", "x-forwarded-proto", "x-forwarded-port":
			return name
		}
	}
	return ""
}

func redirect(from *api.HTTPRequestRedirectFilter) *alb.Redirect {
	to := &alb.Redirect{Status: 302}
	if from.StatusCode != nil {
		to.Status = *from.StatusCode
	}
	if from.Scheme != nil {
		to.Scheme = *from.Scheme
	}
	if from.Hostname != nil {
		to.Hostname = string(*from.Hostname)
	}
	if from.Port != nil {
		to.Port = *from.Port
	}
	if from.Path != nil && from.Path.ReplaceFullPath != nil {
		to.Path = *from.Path.ReplaceFullPath
	}
	if from.Path != nil && from.Path.ReplacePrefixMatch != nil {
		to.PathPrefix = cmp.Or(*from.Path.ReplacePrefixMatch, "/")
	}
	return to
}

// backends are the pools of a rule, and what is wrong with the first service that cannot be one.
func (b *Balancer) backends(r *api.HTTPRoute, rule *api.HTTPRouteRule, objects Objects) ([]alb.WeightedPool, *Problem) {
	var pools []alb.WeightedPool
	var first *Problem
	for _, ref := range rule.BackendRefs {
		weight := int32(1)
		if ref.Weight != nil {
			weight = *ref.Weight
		}
		name, pool, problem := backend(r.Namespace, ref, objects)
		if problem != nil {
			if first == nil {
				first = problem
			}
			continue
		}
		b.Pools[name] = pool
		if i := slices.IndexFunc(pools, func(p alb.WeightedPool) bool { return p.PoolID == name }); i >= 0 {
			pools[i].Weight += weight
			continue
		}
		pools = append(pools, alb.WeightedPool{PoolID: name, Weight: weight})
	}
	return pools, first
}

func backend(namespace string, ref api.HTTPBackendRef, objects Objects) (string, Pool, *Problem) {
	name := Name{Namespace: namespace, Name: string(ref.Name)}
	switch {
	case ref.Group != nil && *ref.Group != "" || ref.Kind != nil && *ref.Kind != "Service":
		return "", Pool{}, &Problem{string(api.RouteReasonInvalidKind), "Requests can only go to a Service"}
	case ref.Namespace != nil && string(*ref.Namespace) != namespace:
		return "", Pool{}, &Problem{string(api.RouteReasonRefNotPermitted), "The Service " + name.Name + " has to be in the namespace of the route"}
	case len(ref.Filters) > 0:
		return "", Pool{}, unsupported("A filter for one of the services")
	}
	service := objects.Services[name]
	if service == nil {
		return "", Pool{}, &Problem{string(api.RouteReasonBackendNotFound), "There is no Service " + name.Name}
	}
	i := slices.IndexFunc(service.Spec.Ports, func(p corev1.ServicePort) bool { return ref.Port != nil && p.Port == *ref.Port })
	if i < 0 {
		return "", Pool{}, &Problem{string(api.RouteReasonBackendNotFound), "The Service " + name.Name + " has no such port"}
	}
	port := service.Spec.Ports[i]
	if port.NodePort == 0 {
		return "", Pool{}, &Problem{string(api.RouteReasonUnsupportedValue), "The Service " + name.Name + " needs the type NodePort: the load balancer reaches the pods through the nodes"}
	}
	pool := Pool{Service: name, ServicePort: port.Port, NodePort: port.NodePort}
	if service.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal {
		pool.HealthPort = service.Spec.HealthCheckNodePort
	}
	return fmt.Sprintf("%s:%d", name, port.Port), pool, nil
}
