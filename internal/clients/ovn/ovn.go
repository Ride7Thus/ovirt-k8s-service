// Package ovn is the client of ovirt-provider-ovn: the load balancer (Octavia) and the floating IP
// (Neutron) of a cluster, and the networks its parameters are checked against.
package ovn

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
)

// Name of the service.
const Name = "provider-ovn"

const (
	networking    = "network"
	loadBalancing = "load-balancer"
)

// Client calls the provider with one account.
type Client struct {
	keystone string
	username string
	password secret.Text
	identity clients.Transport
	api      clients.Transport
	// catalog has the addresses of the services, by type; it comes with the token
	catalog atomic.Pointer[map[string]string]
}

// Filter selects the objects of a list by their attributes.
type Filter map[string]string

// New makes the client. keystone is the address of the identity service of the provider,
// https://<host>:35357/v2.0; it tells the others. The account is one of the engine.
func New(keystone, username string, password secret.Text, web *http.Client) *Client {
	c := &Client{keystone: versioned(keystone, "v2.0"), username: username, password: password}
	c.identity = clients.Transport{Service: Name, HTTP: web, Message: message}
	c.api = clients.Transport{
		Service: Name, HTTP: web, Message: message,
		Token: clients.NewToken(c.signIn),
		// the provider does not answer 401
		Refused: http.StatusForbidden,
		Authorize: func(r *http.Request, token secret.Text) {
			r.Header.Set("X-Auth-Token", token.Reveal())
		},
	}
	return c
}

func (c *Client) signIn(ctx context.Context) (secret.Text, error) {
	request := map[string]any{"auth": map[string]any{"passwordCredentials": map[string]string{
		"username": c.username, "password": c.password.Reveal(),
	}}}
	var answer struct {
		Access struct {
			Token struct {
				ID string `json:"id"`
			} `json:"token"`
			ServiceCatalog []struct {
				Type      string `json:"type"`
				Endpoints []struct {
					PublicURL string `json:"publicURL"`
				} `json:"endpoints"`
			} `json:"serviceCatalog"`
		} `json:"access"`
	}
	if err := c.identity.JSON(ctx, http.MethodPost, c.keystone+"/tokens", request, &answer); err != nil {
		return secret.Text{}, err
	}
	if answer.Access.Token.ID == "" {
		return secret.Text{}, &clients.UnansweredError{Service: Name, Err: errors.New("the answer has no token")}
	}
	catalog := map[string]string{}
	for _, service := range answer.Access.ServiceCatalog {
		if len(service.Endpoints) > 0 {
			catalog[service.Type] = service.Endpoints[0].PublicURL
		}
	}
	c.catalog.Store(&catalog)
	return secret.New(answer.Access.Token.ID), nil
}

// Check tells whether the provider accepts the account and has load balancers.
func (c *Client) Check(ctx context.Context) error {
	return c.call(ctx, http.MethodGet, loadBalancing, "/lbaas/providers", nil, nil, nil)
}

// LoadBalancers lists load balancers; the filter "tags" finds the ones with a tag.
func (c *Client) LoadBalancers(ctx context.Context, filter Filter) ([]LoadBalancer, error) {
	var answer struct {
		Items []LoadBalancer `json:"loadbalancers"`
	}
	err := c.call(ctx, http.MethodGet, loadBalancing, "/lbaas/loadbalancers", filter, nil, &answer)
	return answer.Items, err
}

// LoadBalancer reads a load balancer.
func (c *Client) LoadBalancer(ctx context.Context, id string) (LoadBalancer, error) {
	var answer struct {
		Item LoadBalancer `json:"loadbalancer"`
	}
	err := c.call(ctx, http.MethodGet, loadBalancing, "/lbaas/loadbalancers/"+url.PathEscape(id), nil, nil, &answer)
	return answer.Item, err
}

// CreateLoadBalancer creates a load balancer with its listeners and pools, all or nothing.
func (c *Client) CreateLoadBalancer(ctx context.Context, body LoadBalancerCreate) (LoadBalancer, error) {
	request := map[string]any{"loadbalancer": body}
	var answer struct {
		Item LoadBalancer `json:"loadbalancer"`
	}
	err := c.call(ctx, http.MethodPost, loadBalancing, "/lbaas/loadbalancers", nil, request, &answer)
	return answer.Item, err
}

// DeleteLoadBalancer deletes a load balancer with its listeners and pools. A floating IP of its
// address stays.
func (c *Client) DeleteLoadBalancer(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, loadBalancing, "/lbaas/loadbalancers/"+url.PathEscape(id),
		Filter{"cascade": "true"}, nil, nil)
}

// Networks lists networks.
func (c *Client) Networks(ctx context.Context, filter Filter) ([]Network, error) {
	var answer struct {
		Items []Network `json:"networks"`
	}
	err := c.call(ctx, http.MethodGet, networking, "/networks", filter, nil, &answer)
	return answer.Items, err
}

// Network reads a network.
func (c *Client) Network(ctx context.Context, id string) (Network, error) {
	var answer struct {
		Item Network `json:"network"`
	}
	err := c.call(ctx, http.MethodGet, networking, "/networks/"+url.PathEscape(id), nil, nil, &answer)
	return answer.Item, err
}

// Subnet reads a subnet.
func (c *Client) Subnet(ctx context.Context, id string) (Subnet, error) {
	var answer struct {
		Item Subnet `json:"subnet"`
	}
	err := c.call(ctx, http.MethodGet, networking, "/subnets/"+url.PathEscape(id), nil, nil, &answer)
	return answer.Item, err
}

// Ports lists ports.
func (c *Client) Ports(ctx context.Context, filter Filter) ([]Port, error) {
	var answer struct {
		Items []Port `json:"ports"`
	}
	err := c.call(ctx, http.MethodGet, networking, "/ports", filter, nil, &answer)
	return answer.Items, err
}

// Router reads a router.
func (c *Client) Router(ctx context.Context, id string) (Router, error) {
	var answer struct {
		Item Router `json:"router"`
	}
	err := c.call(ctx, http.MethodGet, networking, "/routers/"+url.PathEscape(id), nil, nil, &answer)
	return answer.Item, err
}

// FloatingIPs lists floating IPs.
func (c *Client) FloatingIPs(ctx context.Context, filter Filter) ([]FloatingIP, error) {
	var answer struct {
		Items []FloatingIP `json:"floatingips"`
	}
	err := c.call(ctx, http.MethodGet, networking, "/floatingips", filter, nil, &answer)
	return answer.Items, err
}

// CreateFloatingIP takes a free address of an external network.
func (c *Client) CreateFloatingIP(ctx context.Context, body FloatingIPCreate) (FloatingIP, error) {
	request := map[string]any{"floatingip": body}
	var answer struct {
		Item FloatingIP `json:"floatingip"`
	}
	err := c.call(ctx, http.MethodPost, networking, "/floatingips", nil, request, &answer)
	return answer.Item, err
}

// DeleteFloatingIP gives the address back.
func (c *Client) DeleteFloatingIP(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, networking, "/floatingips/"+url.PathEscape(id), nil, nil, nil)
}

func (c *Client) call(ctx context.Context, method, service, path string, query Filter, in, out any) error {
	// the first token brings the addresses
	if c.catalog.Load() == nil {
		if _, err := c.api.Token.Get(ctx, secret.Text{}); err != nil {
			return &clients.SignInError{Service: Name, Err: err}
		}
	}
	base := (*c.catalog.Load())[service]
	if base == "" {
		text := "the provider has no " + service + " service"
		if service == loadBalancing {
			text += ": [PROVIDER] octavia-port is 0 in its configuration"
		}
		return &clients.SignInError{Service: Name, Err: errors.New(text)}
	}
	version := "v2.0"
	if service == loadBalancing {
		version = "v2"
	}
	address := versioned(base, version) + path
	if len(query) > 0 {
		values := url.Values{}
		for name, value := range query {
			values.Set(name, value)
		}
		address += "?" + values.Encode()
	}
	return c.api.JSON(ctx, method, address, in, out)
}

var hasVersion = regexp.MustCompile(`/v\d+(\.\d+)?$`)

// versioned adds the version to an address that has none.
func versioned(address, version string) string {
	address = strings.TrimRight(address, "/")
	if hasVersion.MatchString(address) {
		return address
	}
	return address + "/" + version
}

func message(body []byte) string {
	var fault struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &fault) != nil {
		return ""
	}
	return fault.Error.Message
}
