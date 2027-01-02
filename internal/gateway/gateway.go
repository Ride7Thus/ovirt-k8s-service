// Package gateway turns the objects of the Gateway API of a cluster into application load balancers. It asks nobody and
// changes nothing: what it is given decides what comes out.
//
// Each Gateway is a load balancer. Its requests go to the nodes, to the node ports of the services: the addresses of the
// pods are not known outside the cluster.
package gateway

import (
	"cmp"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	api "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/alb"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

const (
	// Class is the GatewayClass every cluster has.
	Class = "ovirt-alb"
	// ControllerName is what the class names as its controller.
	ControllerName = "k8s-service.ovirt.org/alb"
	// Internal is the annotation of a Gateway that gets no floating IP: "true".
	Internal = "k8s-service.ovirt.org/internal"
	// AllowedCIDRs is the annotation with the networks that may connect, separated by commas. Without it everybody may.
	AllowedCIDRs = "k8s-service.ovirt.org/allowed-cidrs"
)

// Name of an object in a cluster.
type Name = types.NamespacedName

// Objects are those of a cluster. Services and Secrets has the ones the others name.
type Objects struct {
	Gateways []api.Gateway
	Routes   []api.HTTPRoute
	Services map[Name]*corev1.Service
	Secrets  map[Name]*corev1.Secret
}

// Balancer is the load balancer of a Gateway.
type Balancer struct {
	Name Name
	UID  types.UID
	// Generation is the one of the Gateway this was made from
	Generation int64
	// Internal: it has no floating IP
	Internal bool
	// Allowed are the networks that may connect, in order; nil for everybody
	Allowed []string
	// Closed: who may connect cannot be read. No port is opened then, and the open ones keep what they had
	Closed       string
	Ports        []Port
	Certificates map[Name]Certificate
	// Pools by their names
	Pools map[string]Pool
	// Routes have the names of the pools in the place of their ids
	Routes    []alb.Route
	Listeners []Listener
	// Attached are the HTTPRoutes that name this Gateway
	Attached []Attached
}

// Port is what the load balancer listens at: the listeners of a Gateway may share one.
type Port struct {
	Number   int32
	Protocol string
	// Certificates are the secrets, the first one is for clients that name no host
	Certificates []Name
}

// Certificate is what a secret has.
type Certificate struct {
	Content     alb.Content
	Fingerprint string
	NotAfter    time.Time
	Hostnames   []string
}

// Pool is a port of a service.
type Pool struct {
	Service Name
	// ServicePort is the one the route names
	ServicePort, NodePort int32
	// HealthPort tells the nodes with a pod of the service from the others; 0: every node passes requests on
	HealthPort int32
}

// Problem tells the user what is wrong with an object, in the words of the Gateway API.
type Problem struct{ Reason, Message string }

// Listener is one of a Gateway.
type Listener struct {
	Name     string
	Protocol api.ProtocolType
	Port     int32
	Hostname string
	// Routes is how many HTTPRoutes it has
	Routes int32
	// Certificates are the secrets
	Certificates []Name
	// Refused: it is not served. Unresolved: a certificate of it cannot be used
	Refused, Unresolved *Problem

	from *api.AllowedRoutes
}

func (l *Listener) works() bool { return l.Refused == nil && l.Unresolved == nil }

// Attached is an HTTPRoute at a Gateway.
type Attached struct {
	Name       Name
	Generation int64
	Parent     api.ParentReference
	Hostnames  []string
	// Refused: nothing of it is served. Unresolved: a part of it answers 500
	Refused, Unresolved *Problem
}

// Needs are the services and the secrets that decide what comes out: nothing else has to be read.
func Needs(gateways []api.Gateway, routes []api.HTTPRoute) (services, secrets []Name) {
	ours := map[Name]bool{}
	add := func(to *[]Name, name Name) {
		if !slices.Contains(*to, name) {
			*to = append(*to, name)
		}
	}
	for i := range gateways {
		g := &gateways[i]
		if g.Spec.GatewayClassName != Class {
			continue
		}
		ours[nameOf(g)] = true
		for _, l := range g.Spec.Listeners {
			if l.TLS == nil {
				continue
			}
			for _, ref := range l.TLS.CertificateRefs {
				if ref.Namespace == nil || string(*ref.Namespace) == g.Namespace {
					add(&secrets, Name{Namespace: g.Namespace, Name: string(ref.Name)})
				}
			}
		}
	}
	for i := range routes {
		r := &routes[i]
		if !slices.ContainsFunc(r.Spec.ParentRefs, func(p api.ParentReference) bool {
			name := Name{Namespace: r.Namespace, Name: string(p.Name)}
			if p.Namespace != nil {
				name.Namespace = string(*p.Namespace)
			}
			return ours[name]
		}) {
			continue
		}
		for _, rule := range r.Spec.Rules {
			for _, ref := range rule.BackendRefs {
				if ref.Namespace == nil || string(*ref.Namespace) == r.Namespace {
					add(&services, Name{Namespace: r.Namespace, Name: string(ref.Name)})
				}
			}
		}
	}
	return services, secrets
}

// Translate makes the load balancers of all Gateways of our class, in the order of their names.
func Translate(objects Objects) []Balancer {
	balancers := []Balancer{}
	for i := range objects.Gateways {
		g := &objects.Gateways[i]
		if g.Spec.GatewayClassName == Class && g.DeletionTimestamp == nil {
			balancers = append(balancers, translate(g, objects))
		}
	}
	slices.SortFunc(balancers, func(a, b Balancer) int { return cmp.Compare(a.Name.String(), b.Name.String()) })
	return balancers
}

func translate(g *api.Gateway, objects Objects) Balancer {
	b := Balancer{
		Name: nameOf(g), UID: g.UID, Generation: g.Generation, Internal: g.Annotations[Internal] == "true",
		Certificates: map[Name]Certificate{}, Pools: map[string]Pool{},
	}
	if list, given := g.Annotations[AllowedCIDRs]; given {
		var err error
		if b.Allowed, err = networks(list); err != nil {
			b.Closed = "The annotation " + AllowedCIDRs + ": " + err.Error() + ". No port is opened, and the open ones stay as they are"
		}
	}
	protocols := map[int32]string{}
	for i := range g.Spec.Listeners {
		b.listen(&g.Spec.Listeners[i], objects, protocols)
	}
	slices.SortFunc(b.Ports, func(a, b Port) int { return cmp.Compare(a.Number, b.Number) })

	// of two routes for the same requests the older one wins
	routes := slices.Clone(objects.Routes)
	slices.SortFunc(routes, func(a, b api.HTTPRoute) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(nameOf(&a).String(), nameOf(&b).String()))
	})
	var entries []entry
	for i := range routes {
		if routes[i].DeletionTimestamp == nil {
			entries = append(entries, b.attach(&routes[i], objects)...)
		}
	}
	slices.SortStableFunc(entries, precedence)
	for _, e := range entries {
		b.Routes = append(b.Routes, e.Route)
	}
	return b
}

// networks reads a list of IPv4 networks and addresses.
func networks(list string) ([]string, error) {
	var found []string
	for part := range strings.SplitSeq(list, ",") {
		part = strings.TrimSpace(part)
		if address, err := netip.ParseAddr(part); err == nil && address.Is4() {
			part += "/32"
		}
		network, err := netip.ParsePrefix(part)
		if err != nil || !network.Addr().Is4() {
			return nil, fmt.Errorf("%q is no IPv4 network, such as 203.0.113.0/24", part)
		}
		found = append(found, network.Masked().String())
	}
	slices.Sort(found)
	return slices.Compact(found), nil
}

// listen adds a listener of the Gateway.
func (b *Balancer) listen(from *api.Listener, objects Objects, protocols map[int32]string) {
	l := Listener{Name: string(from.Name), Protocol: from.Protocol, Port: from.Port, from: from.AllowedRoutes}
	if from.Hostname != nil {
		l.Hostname = string(*from.Hostname)
	}
	defer func() { b.Listeners = append(b.Listeners, l) }()

	protocol := map[api.ProtocolType]string{api.HTTPProtocolType: alb.HTTP, api.HTTPSProtocolType: alb.HTTPS}[from.Protocol]
	switch taken := protocols[l.Port]; {
	case protocol == "":
		l.Refused = &Problem{string(api.ListenerReasonUnsupportedProtocol), fmt.Sprintf("The protocol %s is not supported: HTTP and HTTPS are", from.Protocol)}
		return
	case taken != "" && taken != protocol:
		l.Refused = &Problem{string(api.ListenerReasonProtocolConflict), fmt.Sprintf("Another listener has the port %d with another protocol", l.Port)}
		return
	}
	var certificates []Name
	if protocol == alb.HTTPS {
		if from.TLS == nil || from.TLS.Mode != nil && *from.TLS.Mode != api.TLSModeTerminate || len(from.TLS.CertificateRefs) == 0 {
			l.Refused = &Problem{string(api.ListenerReasonInvalid), "A listener for HTTPS needs the mode Terminate and a certificate"}
			return
		}
		for _, ref := range from.TLS.CertificateRefs {
			name, problem := b.certificate(ref, objects)
			if problem != nil {
				l.Unresolved = problem
				return
			}
			certificates = append(certificates, name)
		}
	}
	l.Certificates = certificates
	protocols[l.Port] = protocol
	i := slices.IndexFunc(b.Ports, func(p Port) bool { return p.Number == l.Port })
	if i < 0 {
		b.Ports = append(b.Ports, Port{Number: l.Port, Protocol: protocol})
		i = len(b.Ports) - 1
	}
	for _, name := range certificates {
		if !slices.Contains(b.Ports[i].Certificates, name) {
			b.Ports[i].Certificates = append(b.Ports[i].Certificates, name)
		}
	}
}

func (b *Balancer) certificate(ref api.SecretObjectReference, objects Objects) (Name, *Problem) {
	name := Name{Namespace: b.Name.Namespace, Name: string(ref.Name)}
	if ref.Group != nil && *ref.Group != "" || ref.Kind != nil && *ref.Kind != "Secret" {
		return name, &Problem{string(api.ListenerReasonInvalidCertificateRef), "A certificate has to be in a Secret"}
	}
	if ref.Namespace != nil && string(*ref.Namespace) != b.Name.Namespace {
		return name, &Problem{string(api.ListenerReasonRefNotPermitted), "The Secret " + string(ref.Name) + " has to be in the namespace of the Gateway"}
	}
	if _, known := b.Certificates[name]; known {
		return name, nil
	}
	s := objects.Secrets[name]
	if s == nil {
		return name, &Problem{string(api.ListenerReasonInvalidCertificateRef), "There is no Secret " + name.Name}
	}
	c, err := certificate(s)
	if err != nil {
		return name, &Problem{string(api.ListenerReasonInvalidCertificateRef), "The Secret " + name.Name + ": " + err.Error()}
	}
	b.Certificates[name] = c
	return name, nil
}

// Refuse tells the listeners with a certificate that the load balancer does not take it. kept: it goes on with the one it
// had from this secret before. Without any certificate left a port is not served.
func (b *Balancer) Refuse(secret Name, why string, kept bool) {
	problem := &Problem{string(api.ListenerReasonInvalidCertificateRef), "The Secret " + secret.Name + " is refused: " + why}
	if kept {
		problem.Message += ". The certificate before it stays"
	}
	for i := range b.Listeners {
		if l := &b.Listeners[i]; l.works() && slices.Contains(l.Certificates, secret) {
			l.Unresolved = problem
		}
	}
	if kept {
		return
	}
	for i := range b.Ports {
		b.Ports[i].Certificates = slices.DeleteFunc(b.Ports[i].Certificates, func(n Name) bool { return n == secret })
	}
	b.Ports = slices.DeleteFunc(b.Ports, func(p Port) bool { return p.Protocol == alb.HTTPS && len(p.Certificates) == 0 })
}

func certificate(s *corev1.Secret) (Certificate, error) {
	chain, key := s.Data[corev1.TLSCertKey], s.Data[corev1.TLSPrivateKeyKey]
	if len(chain) == 0 || len(key) == 0 {
		return Certificate{}, errors.New("it has no " + corev1.TLSCertKey + " and " + corev1.TLSPrivateKeyKey)
	}
	pair, err := tls.X509KeyPair(chain, key)
	if err != nil {
		// what is in the secret is not for a message
		return Certificate{}, errors.New("the certificate and the key are not right, or do not belong together")
	}
	sum := sha256.Sum256(pair.Certificate[0])
	return Certificate{
		Content:     alb.Content{Chain: string(chain), Key: secret.New(string(key))},
		Fingerprint: hex.EncodeToString(sum[:]), NotAfter: pair.Leaf.NotAfter.UTC(), Hostnames: pair.Leaf.DNSNames,
	}, nil
}

// Members are the nodes as members of a pool.
func (p Pool) Members(nodes map[string]string) []alb.Member {
	members := []alb.Member{}
	for _, name := range slices.Sorted(maps.Keys(nodes)) {
		members = append(members, alb.Member{Name: name, Address: nodes[name], Port: p.NodePort, MonitorPort: p.HealthPort})
	}
	return members
}

// Monitor is the health check of a pool. A node without a pod of the service answers 503 when it does not pass requests on.
func (p Pool) Monitor() alb.Monitor {
	m := alb.Monitor{Type: "TCP", Delay: 5, Timeout: 3, MaxRetries: 2, MaxRetriesDown: 3}
	if p.HealthPort != 0 {
		m.Type, m.Path = "HTTP", "/healthz"
	}
	return m
}

func nameOf(o metav1.Object) Name { return Name{Namespace: o.GetNamespace(), Name: o.GetName()} }

// covers tells whether the names of b are all ones of a; "" is every name.
func covers(a, b string) bool {
	if a == "" || a == b {
		return true
	}
	suffix, wild := strings.CutPrefix(a, "*")
	return wild && b != "" && strings.HasSuffix(strings.TrimPrefix(b, "*"), suffix) && len(b) > len(suffix)
}
