// Package alb is the client of ovirt-loadbalancing-provider: the application load balancers of the clusters. It
// follows contracts/olb-v1.yaml and, for the Octavia API, the draft contracts/application-load-balancer.draft.yaml.
package alb

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/clients/engine"
)

// Name of the service.
const Name = "loadbalancing"

// provider is the kind of load balancer that understands HTTP.
const provider = "envoy"

// Client calls the service with the account of the engine client.
type Client struct {
	address string
	api     clients.Transport
}

// New makes the client. address is what comes before /v1 and /v2.
func New(address string, token *clients.Token, web *http.Client) *Client {
	return &Client{address: strings.TrimRight(address, "/"), api: clients.Transport{
		Service: Name, HTTP: web, Message: message,
		Token: token, Refused: []int{http.StatusUnauthorized}, Authorize: engine.Authorize,
	}}
}

// Check tells whether the service answers and takes the account.
func (c *Client) Check(ctx context.Context) error {
	_, err := c.LoadBalancers(ctx, "ovks:check")
	return err
}

// LoadBalancers lists the ones with all of the tags.
func (c *Client) LoadBalancers(ctx context.Context, tags ...string) ([]LoadBalancer, error) {
	var answer struct {
		Items []LoadBalancer `json:"loadbalancers"`
	}
	err := c.call(ctx, http.MethodGet, "/v2/lbaas/loadbalancers", tagged(tags), nil, &answer)
	return answer.Items, err
}

// CreateLoadBalancer creates one without listeners.
func (c *Client) CreateLoadBalancer(ctx context.Context, body LoadBalancerCreate) (LoadBalancer, error) {
	body.Provider = provider
	var answer struct {
		Item LoadBalancer `json:"loadbalancer"`
	}
	err := c.call(ctx, http.MethodPost, "/v2/lbaas/loadbalancers", nil, map[string]any{"loadbalancer": body}, &answer)
	return answer.Item, err
}

// ManageLoadBalancer takes over a load balancer nobody else manages.
func (c *Client) ManageLoadBalancer(ctx context.Context, id string, operator Operator) error {
	return c.call(ctx, http.MethodPut, "/v2/lbaas/loadbalancers/"+url.PathEscape(id), nil, map[string]any{
		"loadbalancer": map[string]any{"operator": operator},
	}, nil)
}

// DeleteLoadBalancer deletes one with everything below it. Certificates and a floating IP stay.
func (c *Client) DeleteLoadBalancer(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, "/v2/lbaas/loadbalancers/"+url.PathEscape(id), url.Values{"cascade": {"true"}}, nil, nil)
}

// Listeners lists those of a load balancer.
func (c *Client) Listeners(ctx context.Context, balancer string) ([]Listener, error) {
	var answer struct {
		Items []Listener `json:"listeners"`
	}
	err := c.call(ctx, http.MethodGet, "/v2/lbaas/listeners", url.Values{"loadbalancer_id": {balancer}}, nil, &answer)
	return answer.Items, err
}

// CreateListener opens a port of a load balancer.
func (c *Client) CreateListener(ctx context.Context, body Listener) error {
	return c.call(ctx, http.MethodPost, "/v2/lbaas/listeners", nil, map[string]any{"listener": body}, nil)
}

// UpdateListener gives a listener its certificates and the networks that may connect.
func (c *Client) UpdateListener(ctx context.Context, listener string, certificates, allowed []string) error {
	first, others := split(certificates)
	return c.call(ctx, http.MethodPut, "/v2/lbaas/listeners/"+url.PathEscape(listener), nil, map[string]any{
		"listener": map[string]any{"default_tls_container_ref": first, "sni_container_refs": others, "allowed_cidrs": allowed},
	}, nil)
}

// DeleteListener closes a port.
func (c *Client) DeleteListener(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, "/v2/lbaas/listeners/"+url.PathEscape(id), nil, nil, nil)
}

// Pools lists those of a load balancer.
func (c *Client) Pools(ctx context.Context, balancer string) ([]Pool, error) {
	var answer struct {
		Items []Pool `json:"pools"`
	}
	err := c.call(ctx, http.MethodGet, "/v2/lbaas/pools", url.Values{"loadbalancer_id": {balancer}}, nil, &answer)
	return answer.Items, err
}

// CreatePool creates a pool without members.
func (c *Client) CreatePool(ctx context.Context, body PoolCreate) (Pool, error) {
	body.Protocol, body.Algorithm = "HTTP", "ROUND_ROBIN"
	var answer struct {
		Item Pool `json:"pool"`
	}
	err := c.call(ctx, http.MethodPost, "/v2/lbaas/pools", nil, map[string]any{"pool": body}, &answer)
	return answer.Item, err
}

// Members lists those of a pool.
func (c *Client) Members(ctx context.Context, pool string) ([]Member, error) {
	var answer struct {
		Items []Member `json:"members"`
	}
	err := c.call(ctx, http.MethodGet, "/v2/lbaas/pools/"+url.PathEscape(pool)+"/members", nil, nil, &answer)
	return answer.Items, err
}

// SetMembers replaces the members of a pool. The ones that stay keep their connections.
func (c *Client) SetMembers(ctx context.Context, pool string, members []Member) error {
	if members == nil {
		members = []Member{}
	}
	return c.call(ctx, http.MethodPut, "/v2/lbaas/pools/"+url.PathEscape(pool)+"/members", nil, map[string]any{"members": members}, nil)
}

// DeletePool deletes a pool no route leads to.
func (c *Client) DeletePool(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, "/v2/lbaas/pools/"+url.PathEscape(id), nil, nil, nil)
}

// Routes returns all routes of a load balancer and the version they have.
func (c *Client) Routes(ctx context.Context, balancer string) ([]Route, string, error) {
	return c.routes(ctx, http.MethodGet, balancer, "", nil)
}

// SetRoutes replaces all routes, when they still have the version.
func (c *Client) SetRoutes(ctx context.Context, balancer, version string, routes []Route) error {
	if routes == nil {
		routes = []Route{}
	}
	body, err := json.Marshal(map[string]any{"routes": routes})
	if err != nil {
		return err
	}
	_, _, err = c.routes(ctx, http.MethodPut, balancer, version, body)
	return err
}

func (c *Client) routes(ctx context.Context, method, balancer, version string, body []byte) ([]Route, string, error) {
	r, err := http.NewRequestWithContext(ctx, method, c.address+"/v1/load-balancers/"+url.PathEscape(balancer)+"/routes", bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	r.Header.Set("Accept", "application/json")
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("If-Match", version)
	}
	response, err := c.api.Do(r)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = response.Body.Close() }()
	var answer struct {
		Routes []Route `json:"routes"`
	}
	data, err := io.ReadAll(response.Body)
	if err == nil {
		err = json.Unmarshal(data, &answer)
	}
	if err != nil {
		return nil, "", &clients.UnansweredError{Service: Name, Err: fmt.Errorf("the routes: %w", err)}
	}
	return answer.Routes, response.Header.Get("ETag"), nil
}

// Status tells how a load balancer is.
func (c *Client) Status(ctx context.Context, balancer string) (Status, error) {
	var answer Status
	err := c.call(ctx, http.MethodGet, "/v1/load-balancers/"+url.PathEscape(balancer)+"/status", nil, nil, &answer)
	return answer, err
}

// Certificates lists the ones with all of the tags.
func (c *Client) Certificates(ctx context.Context, tags ...string) ([]Certificate, error) {
	var answer []Certificate
	err := c.call(ctx, http.MethodGet, "/v1/certificates", tagged(tags), nil, &answer)
	return answer, err
}

// CreateCertificate uploads a certificate with its key.
func (c *Client) CreateCertificate(ctx context.Context, name string, tags []string, operator Operator, content Content) (Certificate, error) {
	var answer Certificate
	err := c.call(ctx, http.MethodPost, "/v1/certificates", nil, map[string]any{
		"name": name, "tags": tags, "operator": operator, "certificate_chain": content.Chain, "private_key": content.Key.Reveal(),
	}, &answer)
	return answer, err
}

// ManageCertificate takes over a certificate nobody else manages.
func (c *Client) ManageCertificate(ctx context.Context, id string, operator Operator) error {
	return c.call(ctx, http.MethodPatch, "/v1/certificates/"+url.PathEscape(id), nil, map[string]any{"operator": operator}, nil)
}

// ReplaceCertificate renews a certificate under its id.
func (c *Client) ReplaceCertificate(ctx context.Context, id string, content Content) error {
	return c.call(ctx, http.MethodPut, "/v1/certificates/"+url.PathEscape(id), nil, map[string]any{
		"certificate_chain": content.Chain, "private_key": content.Key.Reveal(),
	}, nil)
}

// DeleteCertificate deletes a certificate no listener has.
func (c *Client) DeleteCertificate(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, "/v1/certificates/"+url.PathEscape(id), nil, nil, nil)
}

func (c *Client) call(ctx context.Context, method, path string, query url.Values, in, out any) error {
	address := c.address + path
	if len(query) > 0 {
		address += "?" + query.Encode()
	}
	return c.api.JSON(ctx, method, address, in, out)
}

func tagged(tags []string) url.Values {
	if len(tags) == 0 {
		return nil
	}
	return url.Values{"tags": {strings.Join(tags, ",")}}
}

// message is the one of an error: detail below /v1, the format of Octavia below /v2.
func message(body []byte) string {
	var fault struct {
		Detail string `json:"detail"`
		Fault  string `json:"faultstring"`
	}
	_ = json.Unmarshal(body, &fault)
	return cmp.Or(fault.Detail, fault.Fault)
}
