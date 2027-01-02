package alb

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

// Protocols of a listener.
const (
	HTTP  = "HTTP"
	HTTPS = "TERMINATED_HTTPS"
)

// Operator is the service that manages an object: nobody else may change it. Its UI leads to URL, in WebAdmin at Place.
type Operator struct {
	Name  string `json:"name"`
	URL   string `json:"url,omitempty"`
	Place string `json:"webadmin_place,omitempty"`
}

// LoadBalancer is an address with listeners.
type LoadBalancer struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Tags            []string `json:"tags"`
	VIPAddress      string   `json:"vip_address"`
	VIPPortID       string   `json:"vip_port_id"`
	OperatingStatus string   `json:"operating_status"`
	// MemberGroupID is the security group its nodes reach the members from, "" in a network without port security
	MemberGroupID string `json:"member_security_group_id"`
	// Operator is nil when nobody manages it
	Operator *Operator `json:"operator"`
}

// LoadBalancerCreate is a new load balancer.
type LoadBalancerCreate struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Provider    string   `json:"provider"`
	VIPSubnetID string   `json:"vip_subnet_id"`
	Tags        []string `json:"tags,omitempty"`
	Operator    Operator `json:"operator"`
}

// Listener is a port of a load balancer.
type Listener struct {
	ID string
	// LoadBalancerID is for a new one
	LoadBalancerID string
	Name           string
	Protocol       string
	Port           int32
	// Allowed are the networks that may connect, in order; nil for everybody
	Allowed []string
	// Certificates are the ids; the first one is for clients that name no host
	Certificates []string
}

type listener struct {
	ID             string   `json:"id,omitempty"`
	LoadBalancerID string   `json:"loadbalancer_id,omitempty"`
	Name           string   `json:"name"`
	Protocol       string   `json:"protocol"`
	Port           int32    `json:"protocol_port"`
	Allowed        []string `json:"allowed_cidrs"`
	Default        *string  `json:"default_tls_container_ref"`
	Others         []string `json:"sni_container_refs"`
}

func split(certificates []string) (first *string, others []string) {
	if len(certificates) == 0 {
		return nil, []string{}
	}
	return &certificates[0], append([]string{}, certificates[1:]...)
}

// MarshalJSON writes it as Octavia has it.
func (l Listener) MarshalJSON() ([]byte, error) {
	first, others := split(l.Certificates)
	return json.Marshal(listener{l.ID, l.LoadBalancerID, l.Name, l.Protocol, l.Port, l.Allowed, first, others})
}

// UnmarshalJSON reads it as Octavia has it.
func (l *Listener) UnmarshalJSON(data []byte) error {
	var of listener
	if err := json.Unmarshal(data, &of); err != nil {
		return err
	}
	*l = Listener{ID: of.ID, LoadBalancerID: of.LoadBalancerID, Name: of.Name, Protocol: of.Protocol, Port: of.Port, Allowed: of.Allowed}
	slices.Sort(l.Allowed)
	if of.Default != nil {
		l.Certificates = append([]string{*of.Default}, of.Others...)
	}
	return nil
}

// Pool is a set of members.
type Pool struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// PoolCreate is a new pool.
type PoolCreate struct {
	LoadBalancerID string  `json:"loadbalancer_id"`
	Name           string  `json:"name"`
	Protocol       string  `json:"protocol"`
	Algorithm      string  `json:"lb_algorithm"`
	Monitor        Monitor `json:"healthmonitor"`
}

// Monitor is the health check of the members, times in seconds.
type Monitor struct {
	Type           string `json:"type"`
	Delay          int    `json:"delay"`
	Timeout        int    `json:"timeout"`
	MaxRetries     int    `json:"max_retries"`
	MaxRetriesDown int    `json:"max_retries_down"`
	// Path is for HTTP
	Path string `json:"url_path,omitempty"`
}

// Member is where requests go to.
type Member struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Port    int32  `json:"protocol_port"`
	// MonitorPort is another port for the health check
	MonitorPort int32 `json:"monitor_port,omitempty"`
}

// Route tells what becomes of the requests that match: one of Pools, Redirect and Respond.
type Route struct {
	Name           string         `json:"name"`
	Ports          []int32        `json:"ports"`
	Match          Match          `json:"match"`
	RequestHeaders *HeaderChange  `json:"request_headers,omitempty"`
	Pools          []WeightedPool `json:"pools,omitempty"`
	Redirect       *Redirect      `json:"redirect,omitempty"`
	Respond        *Respond       `json:"respond,omitempty"`
}

// Match has to be true as a whole.
type Match struct {
	// Hostnames: one of them; none: every name
	Hostnames []string `json:"hostnames,omitempty"`
	Path      *Path    `json:"path,omitempty"`
	Method    string   `json:"method,omitempty"`
	Headers   []Header `json:"headers,omitempty"`
}

// The ways to compare a path.
const (
	PathExact = "exact"
	// PathPrefix is of whole parts: /a is one of /a/b, not of /ab
	PathPrefix = "prefix"
)

// Path of a request.
type Path struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

// Header of a request.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// HeaderChange changes the headers of a request on its way to a member.
type HeaderChange struct {
	Set    map[string]string `json:"set,omitempty"`
	Add    map[string]string `json:"add,omitempty"`
	Remove []string          `json:"remove,omitempty"`
}

// WeightedPool gets its part of the requests.
type WeightedPool struct {
	PoolID string `json:"pool_id"`
	Weight int32  `json:"weight"`
}

// Redirect sends the client elsewhere. What is not set stays as in the request.
type Redirect struct {
	Scheme   string `json:"scheme,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	Port     int32  `json:"port,omitempty"`
	Path     string `json:"path,omitempty"`
	// PathPrefix takes the place of the prefix that matched
	PathPrefix string `json:"path_prefix,omitempty"`
	Status     int    `json:"status"`
}

// Respond answers without a member.
type Respond struct {
	Status int `json:"status"`
}

// Status of a load balancer.
type Status struct {
	// Ready: the last change works on all of its nodes
	Ready   bool         `json:"ready"`
	Message string       `json:"message"`
	Pools   []PoolStatus `json:"pools"`
}

// PoolStatus is how the members of a pool are.
type PoolStatus struct {
	PoolID  string         `json:"pool_id"`
	Members []MemberStatus `json:"members"`
}

// States of a member.
const (
	Healthy   = "healthy"
	Unhealthy = "unhealthy"
	// Draining: it gets no new requests
	Draining = "draining"
	// Unknown: no check has ended yet
	Unknown = "unknown"
)

// MemberStatus is how a member is.
type MemberStatus struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Message string `json:"message"`
}

// Certificate of a listener. Its key never comes back.
type Certificate struct {
	ID   string   `json:"id"`
	Name string   `json:"name"`
	Tags []string `json:"tags"`
	// Fingerprint is the SHA-256 of its own certificate in lower case hex
	Fingerprint string    `json:"fingerprint"`
	NotAfter    time.Time `json:"not_after"`
	Hostnames   []string  `json:"hostnames"`
	// Operator is nil when nobody manages it
	Operator *Operator `json:"operator"`
}

// Content is a certificate with its key, both in PEM.
type Content struct {
	Chain string
	Key   secret.Text
}
